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

// outcome is what a reconcile pass reports for after the status is persisted.
type outcome struct {
	events []pendingEvent
	// completed is "succeeded" or "rolled_back" when this pass finished a rollout.
	completed string
}

// Reconcile implements reconcile.Reconciler.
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

	before := ro.Status.DeepCopy()
	status := ro.DeepCopy()
	res, out, reconcileErr := r.reconcile(ctx, status)
	status.Status.ObservedGeneration = ro.Generation

	if !equality.Semantic.DeepEqual(before, &status.Status) {
		if err := r.Status().Patch(ctx, status, client.MergeFrom(&ro)); err != nil {
			return ctrl.Result{}, errors.Join(reconcileErr, fmt.Errorf("patch status: %w", err))
		}
	}
	for _, e := range out.events {
		r.Recorder.Eventf(&ro, nil, e.eventType, e.reason, "Reconcile", "%s", e.note)
	}
	if out.completed != "" {
		r.Metrics.RolloutCompleted(out.completed)
	}
	return res, reconcileErr
}

// reconcile mutates only ro.Status. Nothing it returns is persisted until the
// route has been brought in line with the decision, so a failed route update
// leaves the persisted state where it was and the next attempt replays the
// same decision.
func (r *ProgressiveRolloutReconciler) reconcile(ctx context.Context, ro *v1alpha1.ProgressiveRollout) (ctrl.Result, outcome, error) {
	logger := log.FromContext(ctx)
	now := r.Clock.Now().Truncate(time.Microsecond)
	spec := &ro.Spec

	if errs := validation.ValidateRollout(ro); len(errs) > 0 {
		msg := errs.ToAggregate().Error()
		return ctrl.Result{}, outcome{events: r.notReady(ro, "InvalidSpec", msg)}, nil
	}

	stable, canary := roles(spec, &ro.Status)

	var route gwv1.HTTPRoute
	key := types.NamespacedName{Namespace: ro.Namespace, Name: spec.Route.Name}
	if err := r.Get(ctx, key, &route); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, outcome{events: r.notReady(ro, "RouteNotFound", fmt.Sprintf("HTTPRoute %q not found", key.Name))}, nil
		}
		return ctrl.Result{}, outcome{}, err
	}
	target := routeTarget{Key: key, RuleName: spec.Route.RuleName, Stable: stable, Canary: canary}
	if _, _, err := desiredRoute(&route, target); err != nil {
		return ctrl.Result{}, outcome{events: r.notReady(ro, "NoMatchingRule", err.Error())}, nil
	}

	in := rollout.Input{
		Now:          now,
		Revision:     spec.Revision,
		Steps:        stepsFromSpec(spec.Steps),
		Analysis:     analysisFromSpec(spec.Analysis),
		Paused:       spec.Paused,
		ApprovedStep: approvedStep(ro),
		State:        stateFromStatus(&ro.Status),
	}

	var results []v1alpha1.MetricResult
	if rollout.AnalysisDue(in) {
		templates, err := r.loadTemplates(ctx, ro)
		switch {
		case apierrors.IsNotFound(err):
			return ctrl.Result{RequeueAfter: configRetryDelay}, outcome{events: r.notReady(ro, "TemplateNotFound", err.Error())}, nil
		case errors.Is(err, errTemplateInvalid):
			return ctrl.Result{RequeueAfter: configRetryDelay}, outcome{events: r.notReady(ro, "TemplateInvalid", err.Error())}, nil
		case err != nil:
			return ctrl.Result{}, outcome{}, err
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

	if err := r.applyRoute(ctx, target); err != nil {
		setConditions(ro, metav1.ConditionTrue, metav1.ConditionFalse, "Reconciled", "",
			"UpdateFailed", err.Error())
		return ctrl.Result{}, outcome{}, fmt.Errorf("apply weights to HTTPRoute %s: %w", key.Name, err)
	}

	evts := make([]pendingEvent, 0, len(tr.Events))
	for _, e := range tr.Events {
		evts = append(evts, pendingEvent{string(e.Type), e.Reason, e.Message})
	}
	prev := ro.Status.Phase
	writeState(&ro.Status, tr.State)
	ro.Status.StableService, ro.Status.CanaryService = stable.Name, canary.Name
	ro.Status.CanaryWeight = target.CanaryWeight
	ro.Status.Analysis = analysisStatus(in.Analysis, tr.State, results, ro.Status.Analysis)
	setConditions(ro, metav1.ConditionTrue, metav1.ConditionTrue, "Reconciled", "spec is valid and references resolve",
		"WeightsApplied", fmt.Sprintf("%s=%d%% %s=%d%%", stable.Name, 100-target.CanaryWeight, canary.Name, target.CanaryWeight))

	r.Metrics.SetRollout(ro.Namespace, ro.Name, string(tr.State.Phase), target.CanaryWeight)
	out := outcome{events: evts}
	if tr.State.Phase.Terminal() && !rollout.Phase(prev).Terminal() {
		out.completed = "rolled_back"
		if tr.Promoted {
			out.completed = "succeeded"
		}
	}

	logger.V(1).Info("reconciled", "phase", tr.State.Phase, "step", tr.State.StepIndex, "weight", target.CanaryWeight)
	return ctrl.Result{RequeueAfter: tr.RequeueAfter}, out, nil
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

func (r *ProgressiveRolloutReconciler) loadTemplates(ctx context.Context, ro *v1alpha1.ProgressiveRollout) ([]v1alpha1.MetricTemplate, error) {
	refs := ro.Spec.Analysis.Metrics
	out := make([]v1alpha1.MetricTemplate, 0, len(refs))
	for _, ref := range refs {
		var t v1alpha1.MetricTemplate
		if err := r.Get(ctx, types.NamespacedName{Namespace: ro.Namespace, Name: ref.TemplateRef}, &t); err != nil {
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
// object go, so deleting a rollout never leaves traffic split.
func (r *ProgressiveRolloutReconciler) finalize(ctx context.Context, ro *v1alpha1.ProgressiveRollout) error {
	if !controllerutil.ContainsFinalizer(ro, v1alpha1.FinalizerName) {
		return nil
	}
	if ro.Status.StableService != "" && len(ro.Spec.Backends) == 2 {
		stable, canary := roles(&ro.Spec, &ro.Status)
		err := r.applyRoute(ctx, routeTarget{
			Key:      types.NamespacedName{Namespace: ro.Namespace, Name: ro.Spec.Route.Name},
			RuleName: ro.Spec.Route.RuleName,
			Stable:   stable, Canary: canary, CanaryWeight: 0,
		})
		if err != nil && !apierrors.IsNotFound(err) && !errors.Is(err, errNoTargetRule) {
			return fmt.Errorf("restore HTTPRoute %s: %w", ro.Spec.Route.Name, err)
		}
	}
	r.Metrics.ForgetRollout(ro.Namespace, ro.Name)
	base := ro.DeepCopy()
	controllerutil.RemoveFinalizer(ro, v1alpha1.FinalizerName)
	if err := r.Patch(ctx, ro, client.MergeFrom(base)); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
