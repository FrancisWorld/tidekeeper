// Package controller reconciles ProgressiveRollout objects: it feeds the
// rollout state machine with the world and applies its decisions to an
// HTTPRoute, the object status and the event stream.
package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/analysis"
	"github.com/FrancisWorld/tidekeeper/internal/metrics"
	"github.com/FrancisWorld/tidekeeper/internal/rollout"
	"github.com/FrancisWorld/tidekeeper/internal/validation"
)

// configRetryDelay is how soon to look again when a referenced object is missing.
const configRetryDelay = 15 * time.Second

// errTemplateInvalid marks a MetricTemplate that exists but cannot be evaluated.
var errTemplateInvalid = errors.New("invalid metric template")

// +kubebuilder:rbac:groups=delivery.tidekeeper.dev,resources=progressiverollouts,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=delivery.tidekeeper.dev,resources=progressiverollouts/status,verbs=get;patch
// +kubebuilder:rbac:groups=delivery.tidekeeper.dev,resources=metrictemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// ProgressiveRolloutReconciler reconciles ProgressiveRollout objects.
type ProgressiveRolloutReconciler struct {
	client.Client
	// APIReader reads without the informer cache. It is used where staleness
	// would turn into avoidable conflicts.
	APIReader client.Reader
	Recorder  events.EventRecorder
	Clock     clock.PassiveClock
	Evaluator analysis.Evaluator
	Metrics   *metrics.Metrics
}

type pendingEvent struct {
	eventType, reason, note string
}

// decision is what one reconcile pass wants to do. Nothing in it has been
// written yet.
type decision struct {
	// ro carries the proposed status.
	ro *v1alpha1.ProgressiveRollout
	// target is the route state to enforce, nil when the rollout cannot act.
	target *routeTarget
	// statusFirst orders the writes for terminal transitions: the outcome (and
	// with it the swapped roles) is recorded before the route is switched.
	statusFirst bool
	result      ctrl.Result
	events      []pendingEvent
	// completed is "succeeded" or "rolled_back" when this pass finished a rollout.
	completed string
}

// Reconcile implements reconcile.Reconciler.
//
// Write ordering is what makes a crash between two writes harmless:
//   - Steps and weight changes write the route first and the status second. A
//     failure in between replays the same decision from the old status.
//   - A terminal transition (promotion or rollback) writes the status first
//     and the route second. The status then already names the new stable
//     backend, and every later reconcile enforces the matching weights until
//     the route agrees, so no state exists where status and route disagree
//     about which backend is live.
//   - A new revision never starts on top of a finished rollout whose route
//     has not been confirmed (see finishPending).
func (r *ProgressiveRolloutReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var ro v1alpha1.ProgressiveRollout
	if err := r.Get(ctx, req.NamespacedName, &ro); err != nil {
		if apierrors.IsNotFound(err) {
			r.Metrics.ForgetRollout(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !ro.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, &ro)
	}

	if !controllerutil.ContainsFinalizer(&ro, v1alpha1.FinalizerName) {
		base := ro.DeepCopy()
		controllerutil.AddFinalizer(&ro, v1alpha1.FinalizerName)
		if err := r.Patch(ctx, &ro, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, err
		}
	}

	d, err := r.decide(ctx, ro.DeepCopy())
	if err != nil {
		return ctrl.Result{}, err
	}
	d.ro.Status.ObservedGeneration = ro.Generation

	if d.target == nil { // cannot act: record why, touch nothing else
		if err := r.patchStatus(ctx, &ro, d.ro); err != nil {
			return ctrl.Result{}, err
		}
		r.publish(&ro, d)
		return d.result, nil
	}

	if d.statusFirst {
		pending := d.ro.DeepCopy()
		setRouteSynced(pending, metav1.ConditionFalse, "Applying", "outcome recorded, applying the final weights to the HTTPRoute")
		if err := r.patchStatus(ctx, &ro, pending); err != nil {
			return ctrl.Result{}, err
		}
		r.publish(&ro, d)
		if err := r.applyRoute(ctx, *d.target); err != nil {
			return ctrl.Result{}, fmt.Errorf("apply weights to HTTPRoute %s: %w", d.target.Key.Name, err)
		}
		return d.result, r.patchStatus(ctx, pending, d.ro)
	}

	if err := r.applyRoute(ctx, *d.target); err != nil {
		failed := ro.DeepCopy()
		setRouteSynced(failed, metav1.ConditionFalse, "UpdateFailed", err.Error())
		return ctrl.Result{}, errors.Join(
			fmt.Errorf("apply weights to HTTPRoute %s: %w", d.target.Key.Name, err),
			r.patchStatus(ctx, &ro, failed))
	}
	if err := r.patchStatus(ctx, &ro, d.ro); err != nil {
		return ctrl.Result{}, err
	}
	r.publish(&ro, d)
	return d.result, nil
}

// patchStatus writes the difference between the statuses of two versions of
// an object, if any, leaving metadata alone. On success from is advanced to
// the stored version.
func (r *ProgressiveRolloutReconciler) patchStatus(ctx context.Context, from, to *v1alpha1.ProgressiveRollout) error {
	if equality.Semantic.DeepEqual(from.Status, to.Status) {
		return nil
	}
	next := from.DeepCopy()
	next.Status = *to.Status.DeepCopy()
	if err := r.Status().Patch(ctx, next, client.MergeFrom(from.DeepCopy())); err != nil {
		return fmt.Errorf("patch status: %w", err)
	}
	*from = *next
	return nil
}

// publish emits events and counters. It runs only after the status that
// justifies them has been stored, so a replayed pass cannot duplicate them.
func (r *ProgressiveRolloutReconciler) publish(subject *v1alpha1.ProgressiveRollout, d *decision) {
	for _, e := range d.events {
		r.Recorder.Eventf(subject, nil, e.eventType, e.reason, "Reconcile", "%s", e.note)
	}
	if d.completed != "" {
		r.Metrics.RolloutCompleted(d.completed)
	}
}

func setRouteSynced(ro *v1alpha1.ProgressiveRollout, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&ro.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionRouteSynced, Status: status, Reason: reason, Message: msg,
		ObservedGeneration: ro.Generation,
	})
}

func isInFlight(st *v1alpha1.ProgressiveRolloutStatus) bool {
	return st.Phase == v1alpha1.PhaseProgressing || st.Phase == v1alpha1.PhasePaused
}

// decide works out what to do without writing anything except, through
// finishPending, the confirmation of an earlier terminal outcome.
func (r *ProgressiveRolloutReconciler) decide(ctx context.Context, ro *v1alpha1.ProgressiveRollout) (*decision, error) {
	logger := log.FromContext(ctx)
	now := r.Clock.Now().Truncate(time.Microsecond)
	spec := &ro.Spec

	notReady := func(reason, msg string, requeue time.Duration) *decision {
		return &decision{ro: ro, result: ctrl.Result{RequeueAfter: requeue}, events: r.notReady(ro, reason, msg)}
	}

	if errs := validation.ValidateRollout(ro); len(errs) > 0 {
		return notReady("InvalidSpec", errs.ToAggregate().Error(), 0), nil
	}

	// A rollout runs from the snapshot taken when its revision started; the
	// spec is only consulted again for a new revision.
	newRevision := ro.Status.Phase == "" || ro.Status.Revision != spec.Revision
	plan := ro.Status.Plan
	if newRevision || plan == nil {
		if newRevision && ro.Status.Plan != nil && rollout.Phase(ro.Status.Phase).Terminal() {
			if err := r.finishPending(ctx, ro); err != nil {
				return nil, err
			}
		}
		plan = snapshot(spec)
	}
	specEvents := r.trackSpecDrift(ro, plan, newRevision)

	stable, canary := roles(plan.Backends, ro.Status.StableService)

	var route gwv1.HTTPRoute
	key := types.NamespacedName{Namespace: ro.Namespace, Name: plan.Route.Name}
	if err := r.Get(ctx, key, &route); err != nil {
		if apierrors.IsNotFound(err) {
			d := notReady("RouteNotFound", fmt.Sprintf("HTTPRoute %q not found", key.Name), 0)
			d.events = append(specEvents, d.events...)
			return d, nil
		}
		return nil, err
	}
	target := routeTarget{Key: key, RuleName: plan.Route.RuleName, Stable: stable, Canary: canary}
	if _, _, err := desiredRoute(&route, target); err != nil {
		d := notReady("NoMatchingRule", err.Error(), 0)
		d.events = append(specEvents, d.events...)
		return d, nil
	}

	in := rollout.Input{
		Now:          now,
		Revision:     spec.Revision,
		Steps:        stepsFromSpec(plan.Steps),
		Analysis:     analysisFromSpec(plan.Analysis),
		Paused:       spec.Paused,
		ApprovedStep: approvedStep(ro),
		State:        stateFromStatus(&ro.Status),
	}

	var results []v1alpha1.MetricResult
	if rollout.AnalysisDue(in) {
		templates, err := r.loadTemplates(ctx, ro.Namespace, plan.Analysis)
		switch {
		case apierrors.IsNotFound(err):
			return notReady("TemplateNotFound", err.Error(), configRetryDelay), nil
		case errors.Is(err, errTemplateInvalid):
			return notReady("TemplateInvalid", err.Error(), configRetryDelay), nil
		case err != nil:
			return nil, err
		}
		res := r.Evaluator.Evaluate(ctx, templates, analysis.Vars{
			Namespace: ro.Namespace, Rollout: ro.Name,
			Stable: stable.Name, Canary: canary.Name, Revision: spec.Revision,
		})
		in.Sample, results = &res.Sample, res.Metrics
		r.Metrics.AnalysisRun(string(res.Sample.Result))
	}

	tr := rollout.Next(in)

	if tr.Promoted {
		stable, canary = swap(stable, canary)
		target.Stable, target.Canary = stable, canary
		target.CanaryWeight = 0
	} else {
		target.CanaryWeight = tr.CanaryWeight
	}

	evts := append([]pendingEvent(nil), specEvents...)
	for _, e := range tr.Events {
		evts = append(evts, pendingEvent{string(e.Type), e.Reason, e.Message})
	}
	prev := ro.Status.Phase
	writeState(&ro.Status, tr.State)
	ro.Status.Plan = plan
	ro.Status.StableService, ro.Status.CanaryService = stable.Name, canary.Name
	ro.Status.CanaryWeight = target.CanaryWeight
	ro.Status.Analysis = analysisStatus(in.Analysis, tr.State, results, ro.Status.Analysis)
	setConditions(ro, metav1.ConditionTrue, metav1.ConditionTrue, "Reconciled", "spec is valid and references resolve",
		"WeightsApplied", fmt.Sprintf("%s=%d%% %s=%d%%", stable.Name, 100-target.CanaryWeight, canary.Name, target.CanaryWeight))

	r.Metrics.SetRollout(ro.Namespace, ro.Name, string(tr.State.Phase), target.CanaryWeight)
	d := &decision{
		ro: ro, target: &target, result: ctrl.Result{RequeueAfter: tr.RequeueAfter}, events: evts,
		statusFirst: tr.State.Phase.Terminal() && !rollout.Phase(prev).Terminal(),
	}
	if d.statusFirst {
		d.completed = "rolled_back"
		if tr.Promoted {
			d.completed = "succeeded"
		}
	}
	logger.V(1).Info("decided", "phase", tr.State.Phase, "step", tr.State.StepIndex, "weight", target.CanaryWeight)
	return d, nil
}

// trackSpecDrift reports, through the SpecCurrent condition, that the spec no
// longer matches the plan an in-flight rollout runs from. The plan wins.
func (r *ProgressiveRolloutReconciler) trackSpecDrift(ro *v1alpha1.ProgressiveRollout, plan *v1alpha1.RolloutPlan, newRevision bool) []pendingEvent {
	drifted := !newRevision && isInFlight(&ro.Status) && !equality.Semantic.DeepEqual(snapshot(&ro.Spec), plan)
	cond := metav1.Condition{
		Type: v1alpha1.ConditionSpecCurrent, Status: metav1.ConditionTrue, Reason: "InSync",
		Message: "spec matches the running plan", ObservedGeneration: ro.Generation,
	}
	if drifted {
		cond.Status, cond.Reason = metav1.ConditionFalse, "ChangeIgnored"
		cond.Message = fmt.Sprintf("route, backends, steps or analysis changed while revision %q is in flight; "+
			"the running plan is unchanged, change spec.revision to apply the new one", ro.Status.Revision)
	}
	prev := meta.FindStatusCondition(ro.Status.Conditions, v1alpha1.ConditionSpecCurrent)
	changed := prev == nil || prev.Status != cond.Status
	meta.SetStatusCondition(&ro.Status.Conditions, cond)
	if drifted && changed {
		return []pendingEvent{{string(rollout.EventWarning), "SpecChangeIgnored", cond.Message}}
	}
	return nil
}

// finishPending makes sure the route reflects the outcome of the finished
// rollout before a new revision starts. After a status-first promotion the
// route may still be lagging; starting the next rollout from the wrong live
// weights would shift traffic toward the wrong backend.
func (r *ProgressiveRolloutReconciler) finishPending(ctx context.Context, ro *v1alpha1.ProgressiveRollout) error {
	old := ro.Status.Plan
	if len(old.Backends) != 2 {
		return nil
	}
	stable, canary := roles(old.Backends, ro.Status.StableService)
	err := r.applyRoute(ctx, routeTarget{
		Key:      types.NamespacedName{Namespace: ro.Namespace, Name: old.Route.Name},
		RuleName: old.Route.RuleName,
		Stable:   stable, Canary: canary, CanaryWeight: 0,
	})
	if err != nil && !apierrors.IsNotFound(err) && !errors.Is(err, errNoTargetRule) {
		return fmt.Errorf("confirm the outcome of revision %q on HTTPRoute %s before starting a new one: %w",
			ro.Status.Revision, old.Route.Name, err)
	}
	return nil
}

// notReady records that the rollout cannot act, leaving phase and weights untouched.
func (r *ProgressiveRolloutReconciler) notReady(ro *v1alpha1.ProgressiveRollout, reason, msg string) []pendingEvent {
	wasReason := ""
	for _, c := range ro.Status.Conditions {
		if c.Type == v1alpha1.ConditionReady && c.Status == metav1.ConditionFalse {
			wasReason = c.Reason + c.Message
		}
	}
	setConditions(ro, metav1.ConditionFalse, metav1.ConditionUnknown, reason, msg, "Unknown", "route state unknown")
	if wasReason == reason+msg {
		return nil // already reported; do not repeat the event on every reconcile
	}
	return []pendingEvent{{string(rollout.EventWarning), reason, msg}}
}

func (r *ProgressiveRolloutReconciler) loadTemplates(ctx context.Context, namespace string, cfg *v1alpha1.Analysis) ([]v1alpha1.MetricTemplate, error) {
	refs := cfg.Metrics
	out := make([]v1alpha1.MetricTemplate, 0, len(refs))
	for _, ref := range refs {
		var t v1alpha1.MetricTemplate
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.TemplateRef}, &t); err != nil {
			return nil, fmt.Errorf("metric template %q: %w", ref.TemplateRef, err)
		}
		if errs := validation.ValidateMetricTemplate(&t); len(errs) > 0 {
			return nil, fmt.Errorf("%w: %q: %w", errTemplateInvalid, ref.TemplateRef, errs.ToAggregate())
		}
		out = append(out, t)
	}
	return out, nil
}

// analysisStatus builds the status.analysis block, keeping the previous
// per-metric details until a newer run replaces them.
func analysisStatus(cfg *rollout.AnalysisConfig, st rollout.State, fresh []v1alpha1.MetricResult, prev *v1alpha1.AnalysisStatus) *v1alpha1.AnalysisStatus {
	if cfg == nil || st.Phase == "" || st.StepIndex == rollout.NotStarted {
		return nil
	}
	out := &v1alpha1.AnalysisStatus{
		ConsecutiveFailures: st.ConsecutiveFailures,
		SuccessfulRuns:      st.SuccessfulRuns,
		LastRunTime:         micro(st.LastAnalysisAt),
	}
	switch {
	case fresh != nil:
		out.Results = fresh
	case prev != nil && st.LastAnalysisAt != nil:
		out.Results = prev.Results
	}
	return out
}

// finalize restores the route to the stable backend before letting the
// object go. The finalizer is removed only once the route is confirmed
// restored, or restoring is impossible: the route (or its rule) is gone, or
// nothing was ever written to it.
func (r *ProgressiveRolloutReconciler) finalize(ctx context.Context, ro *v1alpha1.ProgressiveRollout) error {
	if !controllerutil.ContainsFinalizer(ro, v1alpha1.FinalizerName) {
		return nil
	}
	if err := r.restoreRoute(ctx, ro); err != nil {
		return err
	}
	r.Metrics.ForgetRollout(ro.Namespace, ro.Name)
	base := ro.DeepCopy()
	controllerutil.RemoveFinalizer(ro, v1alpha1.FinalizerName)
	if err := r.Patch(ctx, ro, client.MergeFrom(base)); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *ProgressiveRolloutReconciler) restoreRoute(ctx context.Context, ro *v1alpha1.ProgressiveRollout) error {
	routeRef, backends := ro.Spec.Route, ro.Spec.Backends
	if plan := ro.Status.Plan; plan != nil {
		routeRef, backends = plan.Route, plan.Backends
	}
	if len(backends) != 2 {
		return nil // invalid spec and no plan: the controller never acted
	}
	stable, canary := roles(backends, ro.Status.StableService)
	target := routeTarget{
		Key:      types.NamespacedName{Namespace: ro.Namespace, Name: routeRef.Name},
		RuleName: routeRef.RuleName,
		Stable:   stable, Canary: canary, CanaryWeight: 0,
	}

	if ro.Status.StableService == "" {
		// No status was ever stored, but a pass may have written the route
		// before its status write failed. Roles then default to the first
		// backend as stable. Restore only if the route shows that footprint,
		// so a rollout that never acted does not modify the route.
		var live gwv1.HTTPRoute
		if err := r.APIReader.Get(ctx, target.Key, &live); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if !carriesCanaryTraffic(&live, target) {
			return nil
		}
	}

	err := r.applyRoute(ctx, target)
	if err != nil && !apierrors.IsNotFound(err) && !errors.Is(err, errNoTargetRule) {
		return fmt.Errorf("restore HTTPRoute %s: %w", target.Key.Name, err)
	}
	return nil
}
