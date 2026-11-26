package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/rollout"
)

func wantWeights(t *testing.T, h *harness, blue, green int32) {
	t.Helper()
	w := h.weights("main")
	if w["checkout-blue"] != blue || w["checkout-green"] != green {
		t.Fatalf("weights blue=%d green=%d, want blue=%d green=%d", w["checkout-blue"], w["checkout-green"], blue, green)
	}
}

func hasEvent(events []string, substr string) bool {
	for _, e := range events {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

func TestHappyPathPromotesAndSwapsRoles(t *testing.T) {
	h := newHarness(t, newRollout(), harnessOpts{})

	h.step() // enters step 0
	ro := h.rollout()
	if ro.Status.Phase != v1alpha1.PhaseProgressing || ro.Status.CanaryWeight != 10 {
		t.Fatalf("status = %+v", ro.Status)
	}
	if !containsString(ro.Finalizers, v1alpha1.FinalizerName) {
		t.Fatal("finalizer not added")
	}
	wantWeights(t, h, 90, 10)

	h.step() // hold elapsed: step 1
	wantWeights(t, h, 50, 50)
	h.step() // last hold elapsed: promoted
	ro = h.rollout()
	if ro.Status.Phase != v1alpha1.PhaseSucceeded {
		t.Fatalf("phase = %s", ro.Status.Phase)
	}
	if ro.Status.StableService != "checkout-green" || ro.Status.CanaryService != "checkout-blue" {
		t.Fatalf("roles after promotion: stable=%s canary=%s", ro.Status.StableService, ro.Status.CanaryService)
	}
	wantWeights(t, h, 0, 100)
	if ro.Status.CanaryWeight != 0 || ro.Status.CompletedAt == nil {
		t.Fatalf("status = %+v", ro.Status)
	}

	evs := h.drainEvents()
	for _, want := range []string{"RolloutStarted", "StepEntered", "Promoted"} {
		if !hasEvent(evs, want) {
			t.Errorf("missing %s event in %v", want, evs)
		}
	}
	if got := h.counter("tidekeeper_rollouts_completed_total"); got != 1 {
		t.Errorf("completed counter = %v", got)
	}

	// A terminal rollout is stable: reconciling again changes nothing.
	before := h.rollout().ResourceVersion
	if res := h.mustReconcile(); res.RequeueAfter != 0 {
		t.Errorf("requeue = %s", res.RequeueAfter)
	}
	if h.rollout().ResourceVersion != before {
		t.Error("an idle reconcile wrote to the object")
	}
	wantWeights(t, h, 0, 100)

	// The next revision flows the other way: green is stable, blue the candidate.
	h.update(func(r *v1alpha1.ProgressiveRollout) { r.Spec.Revision = "v3" })
	h.mustReconcile()
	ro = h.rollout()
	if ro.Status.Revision != "v3" || ro.Status.CanaryService != "checkout-blue" || ro.Status.Phase != v1alpha1.PhaseProgressing {
		t.Fatalf("second rollout status = %+v", ro.Status)
	}
	wantWeights(t, h, 10, 90)
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestOtherBackendRefsAndRulesAreLeftAlone(t *testing.T) {
	h := newHarness(t, newRollout(), harnessOpts{})
	h.step()
	if w := h.weights("main"); w["mirror-target"] != 1 {
		t.Errorf("unrelated backendRef changed: %v", w)
	}
	if w := h.weights("static"); len(w) != 1 || w["static-assets"] != 1 {
		t.Errorf("other rule changed: %v", w)
	}
}

func TestRuleSelectionWithoutRuleName(t *testing.T) {
	ro := newRollout()
	ro.Spec.Route.RuleName = nil
	h := newHarness(t, ro, harnessOpts{})
	h.step()
	wantWeights(t, h, 90, 10)
	if w := h.weights("static"); len(w) != 1 {
		t.Errorf("rule without the backends was modified: %v", w)
	}
}

func TestAnalysisFailureRollsBack(t *testing.T) {
	ro := newRollout()
	withAnalysis(ro)
	h := newHarness(t, ro, harnessOpts{})
	if err := h.c.Create(context.Background(), newTemplate()); err != nil {
		t.Fatal(err)
	}
	h.eval.script = []rollout.SampleResult{rollout.SamplePass, rollout.SampleFail}

	for i := 0; i < 12 && h.rollout().Status.Phase != v1alpha1.PhaseRolledBack; i++ {
		h.step()
	}
	st := h.rollout().Status
	if st.Phase != v1alpha1.PhaseRolledBack {
		t.Fatalf("phase = %s (message %q)", st.Phase, st.Message)
	}
	wantWeights(t, h, 100, 0)
	if st.StableService != "checkout-blue" {
		t.Errorf("rollback changed the stable backend to %s", st.StableService)
	}
	if !strings.Contains(st.Message, "error-rate") {
		t.Errorf("message %q does not name the failing metric", st.Message)
	}
	if h.eval.lastVar.Canary != "checkout-green" || h.eval.lastVar.Stable != "checkout-blue" || h.eval.lastVar.Revision != "v2" {
		t.Errorf("template variables = %+v", h.eval.lastVar)
	}
	evs := h.drainEvents()
	if !hasEvent(evs, "Warning RolledBack") {
		t.Errorf("events = %v", evs)
	}
	if h.counter("tidekeeper_analysis_runs_total") < 3 {
		t.Error("analysis runs not counted")
	}

	// Rolled back stays rolled back until the revision changes.
	h.clk.Step(time.Hour)
	h.mustReconcile()
	wantWeights(t, h, 100, 0)
	if h.rollout().Status.Phase != v1alpha1.PhaseRolledBack {
		t.Fatal("rollback was undone without a new revision")
	}
	h.update(func(r *v1alpha1.ProgressiveRollout) { r.Spec.Revision = "v3" })
	h.mustReconcile()
	if h.rollout().Status.Phase != v1alpha1.PhaseProgressing {
		t.Fatal("new revision did not start a new rollout")
	}
}

func TestAnalysisPassingPromotes(t *testing.T) {
	ro := newRollout()
	withAnalysis(ro)
	h := newHarness(t, ro, harnessOpts{})
	if err := h.c.Create(context.Background(), newTemplate()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30 && h.rollout().Status.Phase != v1alpha1.PhaseSucceeded; i++ {
		h.step()
	}
	st := h.rollout().Status
	if st.Phase != v1alpha1.PhaseSucceeded {
		t.Fatalf("phase = %s", st.Phase)
	}
	if h.eval.calls < 2 {
		t.Errorf("analysis ran %d times", h.eval.calls)
	}
	if st.Analysis == nil || len(st.Analysis.Results) != 1 || st.Analysis.Results[0].Name != "error-rate" {
		t.Errorf("analysis status = %+v", st.Analysis)
	}
}

func TestMissingTemplateHoldsAndRecovers(t *testing.T) {
	ro := newRollout()
	withAnalysis(ro)
	h := newHarness(t, ro, harnessOpts{})
	h.step()                 // step 0 entered
	res := h.mustReconcile() // analysis due, template missing
	if res.RequeueAfter != configRetryDelay {
		t.Fatalf("requeue = %s", res.RequeueAfter)
	}
	c := h.condition(v1alpha1.ConditionReady)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "TemplateNotFound" {
		t.Fatalf("Ready = %+v", c)
	}
	if h.eval.calls != 0 {
		t.Fatal("analysis ran without a template")
	}
	wantWeights(t, h, 90, 10) // frozen, not rolled back, not advanced

	h.mustReconcile() // same problem again: the event must not repeat
	if n := strings.Count(strings.Join(h.drainEvents(), "|"), "TemplateNotFound"); n != 1 {
		t.Errorf("TemplateNotFound event emitted %d times", n)
	}

	if err := h.c.Create(context.Background(), newTemplate()); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile()
	if c := h.condition(v1alpha1.ConditionReady); c.Status != metav1.ConditionTrue {
		t.Fatalf("Ready after recovery = %+v", c)
	}
	if h.eval.calls != 1 {
		t.Fatalf("analysis calls = %d", h.eval.calls)
	}
}

func TestInvalidTemplateIsNotRunAndNotAPass(t *testing.T) {
	ro := newRollout()
	withAnalysis(ro)
	tm := newTemplate()
	tm.Spec.Query = `up{x="{{ .Nope }}"}`
	h := newHarness(t, ro, harnessOpts{objects: []client.Object{tm}})
	h.step()
	res := h.mustReconcile()
	if h.eval.calls != 0 || res.RequeueAfter != configRetryDelay {
		t.Fatalf("an invalid template was evaluated (calls=%d) or not retried (%s)", h.eval.calls, res.RequeueAfter)
	}
	if c := h.condition(v1alpha1.ConditionReady); c.Reason != "TemplateInvalid" || c.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %+v", c)
	}
}

func TestMissingRouteIsReportedNotRetriedInAHotLoop(t *testing.T) {
	ro := newRollout()
	h := newHarness(t, ro, harnessOpts{})
	if err := h.c.Delete(context.Background(), newRoute()); err != nil {
		t.Fatal(err)
	}
	res, err := h.reconcile()
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	c := h.condition(v1alpha1.ConditionReady)
	if c == nil || c.Reason != "RouteNotFound" || c.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %+v", c)
	}
	if h.rollout().Status.Phase != "" {
		t.Fatal("rollout started without a route")
	}
	if err := h.c.Create(context.Background(), newRoute()); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile()
	if h.rollout().Status.Phase != v1alpha1.PhaseProgressing {
		t.Fatal("did not start once the route appeared")
	}
}

func TestRuleNotFoundIsReported(t *testing.T) {
	ro := newRollout()
	ro.Spec.Route.RuleName = ptrTo("nope")
	h := newHarness(t, ro, harnessOpts{})
	h.mustReconcile()
	c := h.condition(v1alpha1.ConditionReady)
	if c == nil || c.Reason != "NoMatchingRule" {
		t.Fatalf("Ready = %+v", c)
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestInvalidSpecIsRejectedWithoutTouchingTheRoute(t *testing.T) {
	ro := newRollout()
	ro.Spec.Steps = []v1alpha1.Step{{Weight: 50}, {Weight: 20}}
	h := newHarness(t, ro, harnessOpts{})
	h.mustReconcile()
	c := h.condition(v1alpha1.ConditionReady)
	if c == nil || c.Reason != "InvalidSpec" || !strings.Contains(c.Message, "spec.steps[1].weight") {
		t.Fatalf("Ready = %+v", c)
	}
	wantWeights(t, h, 100, 0)
	if !hasEvent(h.drainEvents(), "Warning InvalidSpec") {
		t.Error("no warning event")
	}
}

func TestDriftIsReverted(t *testing.T) {
	h := newHarness(t, newRollout(), harnessOpts{})
	h.mustReconcile()
	wantWeights(t, h, 90, 10)

	route := h.route()
	for i := range route.Spec.Rules[0].BackendRefs {
		route.Spec.Rules[0].BackendRefs[i].Weight = ptrTo(int32(0))
	}
	route.Spec.Rules[0].BackendRefs[1].Weight = ptrTo(int32(100)) // all traffic to the canary
	if err := h.c.Update(context.Background(), route); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile()
	wantWeights(t, h, 90, 10)
}

func TestWeightsStayPutWhilePaused(t *testing.T) {
	h := newHarness(t, newRollout(), harnessOpts{})
	h.mustReconcile()
	h.update(func(r *v1alpha1.ProgressiveRollout) { r.Spec.Paused = true })
	h.mustReconcile()
	st := h.rollout().Status
	if st.Phase != v1alpha1.PhasePaused || st.PauseReason != v1alpha1.PauseManual {
		t.Fatalf("status = %+v", st)
	}
	if c := h.condition(v1alpha1.ConditionPaused); c.Status != metav1.ConditionTrue {
		t.Fatalf("Paused = %+v", c)
	}
	h.clk.Step(time.Hour)
	if res := h.mustReconcile(); res.RequeueAfter != 0 {
		t.Fatalf("a paused rollout asked to be requeued: %s", res.RequeueAfter)
	}
	wantWeights(t, h, 90, 10)

	h.update(func(r *v1alpha1.ProgressiveRollout) { r.Spec.Paused = false })
	res := h.mustReconcile()
	if h.rollout().Status.Phase != v1alpha1.PhaseProgressing {
		t.Fatal("did not resume")
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > time.Minute {
		t.Fatalf("requeue after resume = %s", res.RequeueAfter)
	}
	wantWeights(t, h, 90, 10)
}

func TestApprovalGate(t *testing.T) {
	ro := newRollout()
	ro.Spec.Steps[0].RequireApproval = true
	h := newHarness(t, ro, harnessOpts{})
	h.step() // enter step 0
	h.step() // hold elapsed: gate closes
	st := h.rollout().Status
	if st.Phase != v1alpha1.PhasePaused || st.PauseReason != v1alpha1.PauseAwaitingApproval || st.CurrentStep != 0 {
		t.Fatalf("status = %+v", st)
	}
	wantWeights(t, h, 90, 10)

	h.clk.Step(time.Hour)
	h.mustReconcile()
	if h.rollout().Status.Phase != v1alpha1.PhasePaused {
		t.Fatal("gate opened without approval")
	}

	h.update(func(r *v1alpha1.ProgressiveRollout) {
		r.Annotations = map[string]string{v1alpha1.ApprovalAnnotation: "not-a-number"}
	})
	h.mustReconcile()
	if h.rollout().Status.Phase != v1alpha1.PhasePaused {
		t.Fatal("a garbage annotation approved the gate")
	}

	h.update(func(r *v1alpha1.ProgressiveRollout) { r.Annotations[v1alpha1.ApprovalAnnotation] = "0" })
	h.mustReconcile()
	st = h.rollout().Status
	if st.Phase != v1alpha1.PhaseProgressing || st.CurrentStep != 1 || st.PausedAt != nil {
		t.Fatalf("status after approval = %+v", st)
	}
	wantWeights(t, h, 50, 50)
	evs := h.drainEvents()
	if !hasEvent(evs, "AwaitingApproval") || !hasEvent(evs, "StepApproved") {
		t.Errorf("events = %v", evs)
	}
}

func TestIdleReconcileDoesNotWrite(t *testing.T) {
	var statusPatches, updates atomic.Int32
	h := newHarness(t, newRollout(), harnessOpts{interceptors: interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			statusPatches.Add(1)
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates.Add(1)
			return c.Update(ctx, obj, opts...)
		},
	}})
	h.mustReconcile()
	sp, up := statusPatches.Load(), updates.Load()
	h.mustReconcile() // same instant: nothing to do
	if statusPatches.Load() != sp || updates.Load() != up {
		t.Fatalf("idle reconcile wrote: status patches %d->%d, route updates %d->%d", sp, statusPatches.Load(), up, updates.Load())
	}
}

func conflictErr() error {
	return apierrors.NewConflict(schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "httproutes"}, "web", errors.New("the object has been modified"))
}

func TestRouteConflictIsRetriedOnFreshData(t *testing.T) {
	var failures atomic.Int32
	h := newHarness(t, newRollout(), harnessOpts{interceptors: interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*gwv1.HTTPRoute); ok && failures.Add(1) <= 2 {
				return conflictErr()
			}
			return c.Update(ctx, obj, opts...)
		},
	}})
	if _, err := h.reconcile(); err != nil {
		t.Fatalf("a transient conflict surfaced as an error: %v", err)
	}
	wantWeights(t, h, 90, 10)
	if got := h.counter("tidekeeper_route_update_conflicts_total"); got != 2 {
		t.Errorf("conflicts counted = %v, want 2", got)
	}
	if h.rollout().Status.Phase != v1alpha1.PhaseProgressing {
		t.Error("status not persisted after a retried update")
	}
}

func TestPersistentRouteFailureDoesNotAdvanceStatus(t *testing.T) {
	for name, failure := range map[string]error{
		"conflict":  conflictErr(),
		"forbidden": apierrors.NewForbidden(schema.GroupResource{Resource: "httproutes"}, "web", errors.New("rbac")),
	} {
		t.Run(name, func(t *testing.T) {
			var failing atomic.Bool
			failing.Store(true)
			h := newHarness(t, newRollout(), harnessOpts{interceptors: interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*gwv1.HTTPRoute); ok && failing.Load() {
						return failure
					}
					return c.Update(ctx, obj, opts...)
				},
			}})
			if _, err := h.reconcile(); err == nil {
				t.Fatal("expected an error so the work queue retries with backoff")
			}
			st := h.rollout().Status
			if st.Phase != "" || st.StableService != "" {
				t.Fatalf("progress was persisted although the route was not updated: %+v", st)
			}
			if c := h.condition(v1alpha1.ConditionRouteSynced); c == nil || c.Status != metav1.ConditionFalse || c.Reason != "UpdateFailed" {
				t.Fatalf("RouteSynced = %+v", c)
			}
			wantWeights(t, h, 100, 0)

			failing.Store(false)
			h.mustReconcile()
			wantWeights(t, h, 90, 10)
			if h.rollout().Status.Phase != v1alpha1.PhaseProgressing {
				t.Fatal("did not recover")
			}
			if c := h.condition(v1alpha1.ConditionRouteSynced); c.Status != metav1.ConditionTrue {
				t.Fatalf("RouteSynced after recovery = %+v", c)
			}
		})
	}
}

func TestFailedStatusWriteReplaysTheDecisionWithoutDuplicates(t *testing.T) {
	var failOnce atomic.Bool
	failOnce.Store(true)
	h := newHarness(t, newRollout(), harnessOpts{interceptors: interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if failOnce.CompareAndSwap(true, false) {
				return errors.New("apiserver unavailable")
			}
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
	}})
	if _, err := h.reconcile(); err == nil {
		t.Fatal("expected the status failure to be returned")
	}
	if got := len(h.drainEvents()); got != 0 {
		t.Fatalf("%d events were emitted for a transition that was not persisted", got)
	}
	h.mustReconcile()
	evs := h.drainEvents()
	if n := strings.Count(strings.Join(evs, "|"), "RolloutStarted"); n != 1 {
		t.Fatalf("RolloutStarted emitted %d times: %v", n, evs)
	}
	wantWeights(t, h, 90, 10)
	if h.rollout().Status.Phase != v1alpha1.PhaseProgressing {
		t.Fatal("status not persisted on replay")
	}
}

func TestDeletionRestoresTheRoute(t *testing.T) {
	h := newHarness(t, newRollout(), harnessOpts{})
	h.step()
	h.step()
	wantWeights(t, h, 50, 50)

	if err := h.c.Delete(context.Background(), h.rollout()); err != nil {
		t.Fatal(err)
	}
	if h.rollout().DeletionTimestamp == nil {
		t.Fatal("object disappeared despite the finalizer")
	}
	h.mustReconcile()
	wantWeights(t, h, 100, 0)
	err := h.c.Get(context.Background(), h.key, &v1alpha1.ProgressiveRollout{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("object still exists after finalization: %v", err)
	}
	if h.mustReconcile().RequeueAfter != 0 {
		t.Fatal("reconciling a deleted object requeued")
	}
}

func TestDeletionAfterPromotionRestoresTowardsTheNewStable(t *testing.T) {
	h := newHarness(t, newRollout(), harnessOpts{})
	for i := 0; i < 3; i++ {
		h.step()
	}
	if err := h.c.Delete(context.Background(), h.rollout()); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile()
	wantWeights(t, h, 0, 100)
}

func TestDeletionToleratesAMissingRouteAndUnstartedRollouts(t *testing.T) {
	t.Run("route already gone", func(t *testing.T) {
		h := newHarness(t, newRollout(), harnessOpts{})
		h.step()
		if err := h.c.Delete(context.Background(), newRoute()); err != nil {
			t.Fatal(err)
		}
		if err := h.c.Delete(context.Background(), h.rollout()); err != nil {
			t.Fatal(err)
		}
		h.mustReconcile()
		if err := h.c.Get(context.Background(), h.key, &v1alpha1.ProgressiveRollout{}); !apierrors.IsNotFound(err) {
			t.Fatalf("finalizer stuck: %v", err)
		}
	})
	t.Run("never started leaves the route alone", func(t *testing.T) {
		ro := newRollout()
		ro.Finalizers = []string{v1alpha1.FinalizerName}
		h := newHarness(t, ro, harnessOpts{})
		if err := h.c.Delete(context.Background(), h.rollout()); err != nil {
			t.Fatal(err)
		}
		h.mustReconcile()
		wantWeights(t, h, 100, 0)
		if w := h.weights("main"); len(w) != 2 {
			t.Errorf("route was modified: %v", w)
		}
	})
}

func TestStaleRolloutNameFromDeletedObjectIsIgnored(t *testing.T) {
	h := newHarness(t, newRollout(), harnessOpts{})
	h.key = types.NamespacedName{Namespace: ns, Name: "ghost"}
	if res, err := h.reconcile(); err != nil || res.RequeueAfter != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// TestTwoRolloutsShareOneRoute drives two reconcilers concurrently against
// the same HTTPRoute, each owning a different rule. The conflict-retrying
// writes must leave both rules correct whatever the interleaving.
func TestTwoRolloutsShareOneRoute(t *testing.T) {
	a := newRollout()
	a.Name = "checkout"
	b := newRollout()
	b.Name = "assets"
	b.Spec.Route.RuleName = ptrTo("static")
	b.Spec.Backends = []v1alpha1.Backend{{Name: "static-assets", Port: 80}, {Name: "static-canary", Port: 80}}

	h := newHarness(t, a, harnessOpts{objects: []client.Object{b}})
	other := *h.r
	reqA := types.NamespacedName{Namespace: ns, Name: "checkout"}
	reqB := types.NamespacedName{Namespace: ns, Name: "assets"}

	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := h.r.Reconcile(context.Background(), reqRequest(reqA))
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := other.Reconcile(context.Background(), reqRequest(reqB))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !apierrors.IsConflict(errors.Unwrap(err)) && !strings.Contains(err.Error(), "the object has been modified") {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	h.mustReconcile()
	other.Reconcile(context.Background(), reqRequest(reqB)) //nolint:errcheck // converge
	wantWeights(t, h, 90, 10)
	if w := h.weights("static"); w["static-assets"] != 90 || w["static-canary"] != 10 {
		t.Fatalf("static rule weights = %v", w)
	}
}
