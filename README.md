# tidekeeper

[English](README.md) | [Português (Brasil)](README.pt-BR.md)

[![ci](https://github.com/FrancisWorld/tidekeeper/actions/workflows/ci.yml/badge.svg)](https://github.com/FrancisWorld/tidekeeper/actions/workflows/ci.yml)
[![license: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

A Kubernetes operator that rolls a new revision out by shifting Gateway API `HTTPRoute` weights in analysed steps, and promotes or rolls back on its own.

## Why it exists, and what is hard about it

Progressive delivery looks simple ("send 5%, check, send 25%...") until the controller has to survive the real world:

- **The route is shared state.** Humans, gateways and other controllers edit the same `HTTPRoute`. Every write has to be conditional on the version that was read, retried on fresh data, and must never clobber a neighbour's change. Weights edited behind the operator's back are reverted.
- **A crash between "route changed" and "status saved" must not leave status and route disagreeing about which backend is live.** Tidekeeper derives the desired weight from persisted state and orders its writes: steps write the route first, terminal outcomes (promotion, rollback) write the status first, and a new revision does not start until the previous outcome is confirmed on the route. Events are emitted after the status is stored, so a replayed pass does not duplicate them. This is covered by failure-injection tests, but it is at-least-once behaviour, not a transactional guarantee (see Limitations).
- **Not being able to measure is not the same as being healthy.** Empty results, provider errors and timeouts are first-class outcomes with an explicit policy instead of silently counting as success.
- **Cleanup.** Deleting a rollout mid-flight should not leave traffic split, which is what the finalizer is for: it restores the route to the stable backend and is only removed once that is confirmed, or impossible because the route or rule no longer exists.

The decision logic lives in a pure state machine with no Kubernetes imports (`internal/rollout`), so every transition, including pauses, approval gates and supersession by a newer revision, is covered by tables and a randomised simulation, and the controller is a thin, replayable shell around it.

## Architecture

```mermaid
flowchart LR
  user([kubectl / GitOps]) -->|ProgressiveRollout, MetricTemplate| api[(kube-apiserver)]
  api -->|admission| wh[validating webhook]
  api <-->|watch + status patch| ctrl
  subgraph tidekeeper manager - leader elected
    ctrl[reconciler] -->|Input| sm[[state machine<br/>internal/rollout]]
    sm -->|Transition: weight, state, events| ctrl
    ctrl -->|due?| an[analysis runner]
    an -->|instant query, parallel| prom[(Prometheus API)]
  end
  ctrl -->|"conditional update (resourceVersion)"| route[HTTPRoute]
  route --> gw[Gateway implementation]
  gw -->|90% / 10%| blue[Service blue] & green[Service green]
```

```mermaid
stateDiagram-v2
  [*] --> Progressing: new revision
  Progressing --> Progressing: hold elapsed and a run passed, next step
  Progressing --> Paused: spec.paused or approval gate
  Paused --> Progressing: resumed or approved
  Progressing --> Succeeded: last step done, roles swap
  Progressing --> RolledBack: N consecutive failed runs
  Succeeded --> Progressing: new revision
  RolledBack --> Progressing: new revision
```

Two Services alternate roles. `spec.backends[0]` is stable at first; after a promotion the roles swap (recorded in `status.stableService` / `status.canaryService`), so the next revision is always deployed to the idle Service and the same operator flow repeats. Tidekeeper moves traffic only; it does not create workloads.

## What you get

| Piece | Where |
|---|---|
| `ProgressiveRollout` and `MetricTemplate` CRDs (v1alpha1, status subresource, printer columns, CEL rule) | `api/v1alpha1`, generated into `config/crd/bases` |
| Weighted steps, hold durations, approval gates, manual pause | `internal/rollout` |
| Prometheus-style analysis behind an injectable `Provider` interface | `internal/analysis` |
| Reconciler: route weights, drift revert, finalizer, conditions, events | `internal/controller` |
| Validating webhook with immutability while in flight | `internal/webhook`, `internal/validation` |
| Leader election, probes, graceful shutdown | `internal/operator`, `cmd/tidekeeper` |
| Operator metrics and Grafana dashboard | `internal/metrics`, `charts/tidekeeper/dashboards` |
| Least-privilege RBAC generated from code markers | `config/rbac`, chart `clusterrole.yaml` |
| Helm chart (own CA or cert-manager for the webhook) | `charts/tidekeeper` |

## Quickstart

Everything below runs without a cluster: the tests start a real `kube-apiserver` and `etcd` through [envtest](https://book.kubebuilder.io/reference/envtest).

```sh
make tools      # setup-envtest and helm into ./bin (git-ignored)
make envtest    # kube-apiserver/etcd/kubectl into ./testbin (git-ignored)
make test       # unit + envtest suites, race detector
make lint       # golangci-lint
make helm       # helm lint + helm template in every certificate mode
make build      # ./bin/tidekeeper
```

To try it on a cluster (not something I have done; see Limitations) you need the Gateway API CRDs and a Gateway implementation, then:

```sh
make docker-build IMG=registry.example.test/tidekeeper:0.1.0   # push it where your cluster can pull
helm install tidekeeper charts/tidekeeper -n tidekeeper --create-namespace \
  --set image.repository=registry.example.test/tidekeeper --set image.tag=0.1.0
kubectl apply -f config/samples/checkout.yaml
kubectl get progressiverollouts -w
kubectl annotate progressiverollout checkout delivery.tidekeeper.dev/approved-step=1   # open the gate after step 1
```

### Sample

```yaml
apiVersion: delivery.tidekeeper.dev/v1alpha1
kind: ProgressiveRollout
metadata:
  name: checkout
spec:
  revision: v2                      # change it to start the next rollout
  route: {name: checkout, ruleName: main}
  backends:
    - {name: checkout-blue,  port: 8080}
    - {name: checkout-green, port: 8080}
  steps:
    - {weight: 5,  duration: 2m}
    - {weight: 25, duration: 5m, requireApproval: true}
    - {weight: 60, duration: 5m}
  analysis:
    interval: 30s
    failureLimit: 3
    metrics: [{templateRef: error-rate}]
```

Metric queries are allowed only towards hosts in `manager.allowedProviderHosts` (chart default: `*.monitoring.svc` and `*.monitoring.svc.cluster.local`), so the sample points at `prometheus-operated.monitoring.svc`; adjust the value for your Prometheus. Details under Design decisions.

The full example (route, `MetricTemplate` with a templated PromQL query) is `config/samples/checkout.yaml`; the integration suite applies it through the real webhook so it cannot rot.

### Real output

This timeline was printed by a throwaway test against envtest (real apiserver, the shipped CRDs, webhook and controller; the metric provider is a scripted stub, so there is no Prometheus in the loop). Steps were 10% and 50% with 1 s holds and a 100 ms analysis interval, on an Apple Silicon laptop with 8 GB. Revision `v2` is healthy; `v3` reports an error rate of 0.5 against a 0.1 threshold:

```text
+  0.1s phase=Progressing rev=v2 step=0 canary=green-demo/10% route[blue=90 green=10] holding step 1/2 at 10%, waiting for a passing analysis run
+  1.1s phase=Progressing rev=v2 step=1 canary=green-demo/50% route[blue=50 green=50] holding step 2/2 at 50%
+  2.1s phase=Succeeded   rev=v2 step=1 canary=blue-demo/0%   route[blue=0 green=100]  revision "v2" promoted to 100%
--- revision v3 is unhealthy (error rate 0.5, threshold 0.1) ---
+  2.1s phase=Progressing rev=v3 step=0 canary=blue-demo/10%  route[blue=10 green=90]  analysis failed (1/2): error-rate: 0.5 < 0.1 is false
+  2.3s phase=RolledBack  rev=v3 step=0 canary=blue-demo/0%   route[blue=0 green=100]  rolled back after 2 consecutive failed analysis runs: error-rate: 0.5 < 0.1 is false
events: Promoted RolledBack RolloutStarted RolloutStarted StepEntered StepEntered StepEntered
```

Note the role swap: after `v2` was promoted, `green` is stable and `blue` is the candidate for `v3`.

## Design decisions and trade-offs

- **Pure state machine, imperative shell.** `rollout.Next(Input) Transition` has no clock, client or randomness of its own. The price is a conversion layer between status and state; the gain is that pause/resume timer arithmetic, gate ordering and supersession are table-testable.
- **Level-triggered reconcile with ordered writes.** The desired weight is a function of persisted status. For ordinary steps the route is written first and the status second, so a failed route write leaves the status where it was (and sets `RouteSynced=False`) and a failed status write replays the same step. For a promotion or rollback the order is reversed: the outcome, including the swapped roles, is stored first, and the route is brought in line afterwards (and re-enforced on every later pass). While that happens `RouteSynced` is `False`. A new revision first re-applies the previous outcome to its route and does not start if that fails, so it can never start from the wrong idea of which backend is live.
- **A rollout runs from a snapshot of its spec.** When a revision starts, route, backends, steps and analysis are copied into `status.plan`; the controller reads only that while the rollout is in flight. Editing those fields at the same revision is refused by the webhook, and if the webhook is disabled or `failurePolicy: Ignore` let the edit through, the controller keeps running the original plan and reports `SpecCurrent=False` plus a warning event. Bump `spec.revision` to apply a new plan. A step index outside the plan makes the machine hold and warn; it never concludes "done" and promotes. Cost: a status field that duplicates part of the spec, and in-flight tuning of steps is not possible.
- **Optimistic locking on the route, fresh reads on conflict.** The write carries the `resourceVersion`; on conflict the route is re-read from the API server (not the informer cache) and the edit recomputed. Only `backendRef`s of the two managed Services are touched, so mirrors and unrelated backends survive. Cost: one uncached GET per change.
- **Two alternating Services instead of cloning workloads.** Keeps the operator out of Deployment management and its RBAC. Cost: your pipeline must deploy to the idle Service (`status.canaryService`).
- **No data fails by default.** `MetricTemplate.spec.noData: Fail` treats an empty result as unhealthy; `Ignore` makes it inconclusive, and the step then waits for a passing run instead of advancing blind. A query returning several series is an error, not an average.
- **Provider errors count as failed runs**, protected by `failureLimit` (consecutive failures, default 3), so one Prometheus blip does not roll a release back, but a dead metrics backend eventually does.
- **Injection and SSRF hardening.** `spec.revision` must be a label-value-safe string (it can appear in PromQL); query templates only see five known variables and error on typos. Where a MetricTemplate may point is **deny by default**: `--allowed-provider-hosts` takes glob patterns over `host[:port]` (for example `*.monitoring.svc:9090`; an entry without a port matches any port), an empty list allows nothing and the analysis fails with an error that names the flag, and `*` is the explicit opt-in for any host. The chart defaults to `*.monitoring.svc` and `*.monitoring.svc.cluster.local` and can render an optional `NetworkPolicy` that limits the pod's egress to DNS, the API server and Prometheus. The HTTP client never follows redirects and caps response size. This is an allow-list on the URL's host string: it does not resolve names, so pair it with the NetworkPolicy if you need the network to enforce it too.
- **Webhook failure modes.** `failurePolicy: Fail` (default) means nothing invalid is admitted but rollouts cannot be edited or deleted while the operator is down. `Ignore`, or `webhook.enabled=false`, keeps the API writable but drops the admission rules (semantic validation, freezing an in-flight plan). The controller does not depend on admission: it re-validates the spec on every pass, runs from the plan snapshot, and the CRD schema (types, ranges, the distinct-backends CEL rule) applies in every mode.
- **Approvals are an annotation compared numerically** (`approved-step >= step index`), so there is nothing to reset and no race between approving and the controller.
- **Defaults live in the CRD schema**, semantic rules in `internal/validation`, used by both the webhook and the controller (so an object admitted while the webhook was down is reported as `InvalidSpec` instead of acted on).
- **Webhook TLS** is either chart-generated (self-signed CA, kept across upgrades by looking up the existing Secret) or issued by cert-manager.

## Testing strategy

| Layer | What it proves | Where |
|---|---|---|
| State machine tables + 300 seeded random simulations | transitions, timer credit after pause, gates, supersession, invariants (weights never fall while progressing, termination, rollback leaves 0%) | `internal/rollout` |
| Prometheus client against `httptest` | vector/scalar/NaN/empty/multi-series, errors, size cap, cancellation, redirects, default-deny host allow-list and pattern matching | `internal/analysis` |
| Evaluator | parallelism with per-metric timeouts, `noData` policies, aggregation | `internal/analysis` |
| Reconciler on the fake client | promotion with role swap, rollback, missing route/template/rule, invalid spec, drift, pause, approval, injected conflicts (transient and persistent), failed status write replay, promotion recorded before the route switch, a new revision arriving before a pending promotion reached the route, spec edits and a corrupted step index not changing a running plan, finalizer on delete (including a route touched before the first status write), two reconcilers racing on one route | `internal/controller` |
| envtest (real apiserver + etcd, real webhook over TLS) | end-to-end promote and rollback, drift revert, an external writer hammering the route without losing updates, approval gate, create-paused, finalizer, route created late, CRD defaults and CEL, webhook rejections and immutability, edits that bypass admission (shortened steps, retargeted route) not changing a running rollout, samples accepted, two replicas competing for the Lease with failover | `test/integration` |
| Chart rendered with real `helm` | rendered RBAC equals generated RBAC, chart CRDs equal generated CRDs, webhook paths and CA bundle match, serving certificate verifies for the service DNS name, hardened pod, provider-host defaults, NetworkPolicy, cert-manager mode, optional objects | `test/chart` |

Measured on the machine described above, `make test` (race detector on) passes; coverage of `internal/...` and `cmd/...` is about 91% as a merged profile, with the envtest suite counted (the `main` function and a few error branches in manager wiring are not exercised).

## Limitations

- **Never run on a live cluster or against a real Gateway implementation.** The tests prove the operator writes correct weights to a real apiserver; how a given gateway honours them is outside what I verified.
- Prometheus instant queries only; one series per query.
- Integer percentage weights; no header/cookie routing, no traffic mirroring step, no automatic scaling of the workloads.
- Creating the object starts a rollout of its `revision` immediately.
- Write ordering is at-least-once, not transactional. After a promotion or rollback there is a window, until the next successful pass, in which the status already names the outcome while the HTTPRoute still lags (`RouteSynced=False`). Events and counters are emitted after the status write, so a crash right after it can lose them; a retry after a failed status write can, in rare cases, repeat an event.
- Deleting a rollout restores the route only if the route and its rule still exist; if they were removed there is nothing to restore and the finalizer is released. A rollout whose status was never stored restores the route only when the route gives the second backend a positive weight, so it never modifies a route it did not touch.
- The approval annotation is not separately authorised: whoever can edit the object can approve.
- The metrics endpoint is plain HTTP on `:8080` (scrape it in-cluster; the `NetworkPolicy` is yours to add).
- Chart-generated webhook certificates are valid for 10 years by default and are not rotated automatically; use cert-manager if you need rotation. Helm does not upgrade `crds/`; apply them yourself when upgrading.
- `v1alpha1`: no conversion webhook, breaking changes are possible.
- The CI workflow was checked with `actionlint` but has not run on GitHub yet. The image was built with the legacy Docker builder because `buildx` is not installed on my machine.

## License

[MIT](LICENSE)

---

Built by [Chico Oliveira](https://github.com/FrancisWorld)
