package controller

import (
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/rollout"
)

func micro(t *time.Time) *metav1.MicroTime {
	if t == nil {
		return nil
	}
	mt := metav1.NewMicroTime(*t)
	return &mt
}

func timeOf(mt *metav1.MicroTime) *time.Time {
	if mt == nil {
		return nil
	}
	t := mt.Time
	return &t
}

// stateFromStatus rebuilds the machine state from the persisted status.
func stateFromStatus(s *v1alpha1.ProgressiveRolloutStatus) rollout.State {
	st := rollout.State{
		Phase:       rollout.Phase(s.Phase),
		Revision:    s.Revision,
		StepIndex:   s.CurrentStep,
		PausedAt:    timeOf(s.PausedAt),
		PauseReason: rollout.PauseReason(s.PauseReason),
		CompletedAt: timeOf(s.CompletedAt),
		Message:     s.Message,
	}
	if s.StepStartedAt != nil {
		st.StepStartedAt = s.StepStartedAt.Time
	}
	if s.Analysis != nil {
		st.ConsecutiveFailures = s.Analysis.ConsecutiveFailures
		st.SuccessfulRuns = s.Analysis.SuccessfulRuns
		st.LastAnalysisAt = timeOf(s.Analysis.LastRunTime)
	}
	return st
}

// writeState stores the machine state in the status, leaving roles, weight,
// conditions and analysis details to the caller.
func writeState(s *v1alpha1.ProgressiveRolloutStatus, st rollout.State) {
	s.Phase = v1alpha1.Phase(st.Phase)
	s.Revision = st.Revision
	s.CurrentStep = st.StepIndex
	s.PausedAt = micro(st.PausedAt)
	s.PauseReason = v1alpha1.PauseReason(st.PauseReason)
	s.CompletedAt = micro(st.CompletedAt)
	s.Message = st.Message
	if st.StepIndex == rollout.NotStarted {
		s.StepStartedAt = nil
	} else {
		s.StepStartedAt = micro(&st.StepStartedAt)
	}
}

func stepsFromSpec(steps []v1alpha1.Step) []rollout.Step {
	out := make([]rollout.Step, len(steps))
	for i, s := range steps {
		out[i] = rollout.Step{Weight: s.Weight, Duration: s.Duration.Duration, RequireApproval: s.RequireApproval}
	}
	return out
}

func analysisFromSpec(a *v1alpha1.Analysis) *rollout.AnalysisConfig {
	if a == nil {
		return nil
	}
	return &rollout.AnalysisConfig{
		Interval:     a.Interval.Duration,
		InitialDelay: a.InitialDelay.Duration,
		FailureLimit: a.FailureLimit,
	}
}

// approvedStep reads the approval annotation; anything unparsable means "no approval".
func approvedStep(ro *v1alpha1.ProgressiveRollout) int32 {
	v, ok := ro.Annotations[v1alpha1.ApprovalAnnotation]
	if !ok {
		return -1
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 0 {
		return -1
	}
	return int32(n)
}

// roles resolves which backend is stable and which is the candidate. The
// persisted stable name wins; an empty or unknown name (a first rollout, or a
// spec that no longer lists it once the previous rollout was finished) starts
// over with the first backend as stable.
func roles(backends []v1alpha1.Backend, stableName string) (stable, canary v1alpha1.Backend) {
	a, b := backends[0], backends[1]
	if stableName == b.Name {
		return b, a
	}
	return a, b
}

// snapshot copies the fields that define how a rollout runs.
func snapshot(spec *v1alpha1.ProgressiveRolloutSpec) *v1alpha1.RolloutPlan {
	return &v1alpha1.RolloutPlan{
		Route:    *spec.Route.DeepCopy(),
		Backends: append([]v1alpha1.Backend(nil), spec.Backends...),
		Steps:    append([]v1alpha1.Step(nil), spec.Steps...),
		Analysis: spec.Analysis.DeepCopy(),
	}
}

func swap(a, b v1alpha1.Backend) (v1alpha1.Backend, v1alpha1.Backend) { return b, a }

// setConditions derives the four conditions from the observed facts.
func setConditions(ro *v1alpha1.ProgressiveRollout, ready, routeSynced metav1.ConditionStatus, readyReason, readyMsg, routeReason, routeMsg string) {
	st := &ro.Status
	gen := ro.Generation
	set := func(t string, s metav1.ConditionStatus, reason, msg string) {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: t, Status: s, Reason: reason, Message: msg, ObservedGeneration: gen,
		})
	}
	set(v1alpha1.ConditionReady, ready, readyReason, readyMsg)
	set(v1alpha1.ConditionRouteSynced, routeSynced, routeReason, routeMsg)
	if meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionSpecCurrent) == nil {
		set(v1alpha1.ConditionSpecCurrent, metav1.ConditionTrue, "InSync", "spec matches the running plan")
	}

	progressing, paused := metav1.ConditionFalse, metav1.ConditionFalse
	progReason, pauseReason := string(st.Phase), "NotPaused"
	switch st.Phase {
	case v1alpha1.PhaseProgressing:
		progressing, progReason = metav1.ConditionTrue, "StepInProgress"
	case v1alpha1.PhasePaused:
		paused, pauseReason = metav1.ConditionTrue, string(st.PauseReason)
		progReason = "Paused"
	case "":
		progReason = "NotStarted"
	}
	set(v1alpha1.ConditionProgressing, progressing, progReason, st.Message)
	set(v1alpha1.ConditionPaused, paused, pauseReason, st.Message)
}
