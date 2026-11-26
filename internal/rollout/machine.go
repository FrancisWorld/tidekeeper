package rollout

import (
	"fmt"
	"strings"
	"time"
)

// NotStarted is the StepIndex of a rollout that has been accepted but has not
// entered its first step yet, which happens when it is created paused.
const NotStarted int32 = -1

// immediately is the shortest requeue delay; controller-runtime treats a zero
// delay as "do not requeue".
const immediately = time.Millisecond

// AnalysisDue reports whether the caller must run the analysis before calling
// Next. It is false when no analysis is configured, the rollout is not
// actively holding a step, or the step no longer needs more evidence.
func AnalysisDue(in Input) bool {
	st := in.State
	if in.Analysis == nil || in.Paused {
		return false
	}
	if st.Phase != PhaseProgressing || st.Revision != in.Revision {
		return false
	}
	if st.StepIndex < 0 || int(st.StepIndex) >= len(in.Steps) {
		return false
	}
	step := in.Steps[st.StepIndex]
	if st.SuccessfulRuns > 0 && !in.Now.Before(st.StepStartedAt.Add(step.Duration)) {
		return false
	}
	return !in.Now.Before(analysisDueAt(st, in.Analysis))
}

func analysisDueAt(st State, cfg *AnalysisConfig) time.Time {
	if st.LastAnalysisAt == nil {
		return st.StepStartedAt.Add(cfg.InitialDelay)
	}
	return st.LastAnalysisAt.Add(cfg.Interval)
}

// Next computes the transition for one reconcile. It never mutates its input.
func Next(in Input) Transition {
	st := in.State
	var events []Event

	if st.Phase == "" || st.Revision != in.Revision {
		st = State{Phase: PhaseProgressing, Revision: in.Revision, StepIndex: NotStarted}
		events = append(events, Event{EventNormal, "RolloutStarted",
			fmt.Sprintf("started rollout of revision %q with %d steps", in.Revision, len(in.Steps))})
	}

	if st.Phase.Terminal() {
		return Transition{State: st, CanaryWeight: 0}
	}

	tr := step(in, st)
	tr.Events = append(events, tr.Events...)
	return tr
}

// step handles the non-terminal phases.
func step(in Input, st State) Transition {
	now := in.Now

	if in.Paused {
		if st.Phase != PhasePaused {
			st.Phase = PhasePaused
			st.PauseReason = PauseManual
			st.PausedAt = ptr(now)
			st.Message = "paused by the user"
			return hold(in, st, Event{EventNormal, "Paused", "rollout paused by the user"})
		}
		return hold(in, st)
	}

	var events []Event
	if st.Phase == PhasePaused && st.PauseReason == PauseManual {
		st = resume(st, now)
		events = append(events, Event{EventNormal, "Resumed", "rollout resumed"})
	}

	if st.Phase == PhasePaused { // approval gate
		if in.ApprovedStep < st.StepIndex {
			return hold(in, st)
		}
		events = append(events, Event{EventNormal, "StepApproved",
			fmt.Sprintf("step %d approved", st.StepIndex)})
		st.Phase, st.PauseReason, st.PausedAt = PhaseProgressing, PauseNone, nil
		tr := advance(in, st)
		tr.Events = append(events, tr.Events...)
		return tr
	}

	if st.StepIndex == NotStarted {
		tr := advance(in, st)
		tr.Events = append(events, tr.Events...)
		return tr
	}

	if int(st.StepIndex) >= len(in.Steps) {
		tr := outOfRange(in, st)
		tr.Events = append(events, tr.Events...)
		return tr
	}

	tr := hold1(in, st)
	tr.Events = append(events, tr.Events...)
	return tr
}

// hold1 evaluates a Progressing step: record analysis, decide to wait, gate or advance.
func hold1(in Input, st State) Transition {
	now := in.Now
	stepCfg := in.Steps[st.StepIndex]

	if in.Sample != nil && in.Analysis != nil {
		st.LastAnalysisAt = ptr(now)
		switch in.Sample.Result {
		case SampleFail:
			st.ConsecutiveFailures++
			if st.ConsecutiveFailures >= in.Analysis.FailureLimit {
				return rollback(in, st, in.Sample.Summary)
			}
			st.Message = fmt.Sprintf("analysis failed (%d/%d): %s",
				st.ConsecutiveFailures, in.Analysis.FailureLimit, in.Sample.Summary)
		case SamplePass:
			st.ConsecutiveFailures = 0
			st.SuccessfulRuns++
			st.Message = ""
		case SampleInconclusive:
			st.Message = "analysis inconclusive: " + in.Sample.Summary
		}
	}

	remaining := stepCfg.Duration - now.Sub(st.StepStartedAt)
	needsEvidence := in.Analysis != nil && st.SuccessfulRuns == 0

	if remaining > 0 || needsEvidence {
		wake := time.Duration(0)
		if remaining > 0 {
			wake = remaining
		}
		if in.Analysis != nil && (st.SuccessfulRuns == 0 || remaining > 0) {
			wake = earliest(wake, until(analysisDueAt(st, in.Analysis), now, in.Analysis.Interval))
		}
		if st.Message == "" {
			st.Message = holdMessage(in, st)
		}
		return Transition{State: st, CanaryWeight: stepCfg.Weight, RequeueAfter: wake}
	}

	if stepCfg.RequireApproval && in.ApprovedStep < st.StepIndex {
		st.Phase = PhasePaused
		st.PauseReason = PauseAwaitingApproval
		st.PausedAt = ptr(now)
		st.Message = fmt.Sprintf("step %d finished, waiting for approval", st.StepIndex)
		return Transition{State: st, CanaryWeight: stepCfg.Weight, Events: []Event{
			{EventNormal, "AwaitingApproval", st.Message}}}
	}
	return advance(in, st)
}

// advance enters the next step, or promotes when none is left.
func advance(in Input, st State) Transition {
	now := in.Now
	if int(st.StepIndex) >= len(in.Steps) {
		return outOfRange(in, st)
	}
	next := st.StepIndex + 1
	previous := int32(0)
	if st.StepIndex >= 0 {
		previous = in.Steps[st.StepIndex].Weight
	}

	if int(next) >= len(in.Steps) {
		st.Phase = PhaseSucceeded
		st.PauseReason = PauseNone
		st.PausedAt = nil
		st.CompletedAt = ptr(now)
		st.Message = fmt.Sprintf("revision %q promoted to 100%%", in.Revision)
		return Transition{State: st, CanaryWeight: 100, Promoted: true, Events: []Event{
			{EventNormal, "Promoted", st.Message}}}
	}

	st.StepIndex = next
	st.StepStartedAt = now
	st.SuccessfulRuns = 0
	st.ConsecutiveFailures = 0
	st.LastAnalysisAt = nil
	st.Message = ""
	cfg := in.Steps[next]
	st.Message = holdMessage(in, st)

	wake := cfg.Duration
	if in.Analysis != nil {
		wake = earliest(wake, in.Analysis.InitialDelay)
	}
	if wake <= 0 {
		wake = immediately
	}
	return Transition{State: st, CanaryWeight: cfg.Weight, RequeueAfter: wake, Events: []Event{
		{EventNormal, "StepEntered", fmt.Sprintf("step %d/%d: shifting %d%% -> %d%% of traffic to the candidate",
			next+1, len(in.Steps), previous, cfg.Weight)}}}
}

// outOfRange handles a step index the plan does not contain. That can only
// mean corrupted state or a plan that changed under the rollout; either way
// the safe answer is to freeze at the last known weight and say so, never to
// conclude that the rollout is finished and promote.
func outOfRange(in Input, st State) Transition {
	msg := fmt.Sprintf("step index %d is outside the plan (%d steps): holding, change spec.revision to start over",
		st.StepIndex, len(in.Steps))
	var events []Event
	if st.Message != msg {
		st.Message = msg
		events = append(events, Event{EventWarning, "InvalidStepIndex", msg})
	}
	return Transition{State: st, CanaryWeight: weightAt(in.Steps, st.StepIndex), Events: events}
}

func rollback(in Input, st State, summary string) Transition {
	st.Phase = PhaseRolledBack
	st.PauseReason = PauseNone
	st.PausedAt = nil
	st.CompletedAt = ptr(in.Now)
	st.Message = fmt.Sprintf("rolled back after %d consecutive failed analysis runs: %s",
		st.ConsecutiveFailures, summary)
	return Transition{State: st, CanaryWeight: 0, Events: []Event{
		{EventWarning, "RolledBack", st.Message}}}
}

func resume(st State, now time.Time) State {
	if st.PausedAt != nil {
		shift := now.Sub(*st.PausedAt)
		if shift > 0 {
			st.StepStartedAt = st.StepStartedAt.Add(shift)
			if st.LastAnalysisAt != nil {
				st.LastAnalysisAt = ptr(st.LastAnalysisAt.Add(shift))
			}
		}
	}
	st.Phase, st.PauseReason, st.PausedAt = PhaseProgressing, PauseNone, nil
	st.Message = ""
	return st
}

// hold freezes the rollout at the weight of the current step.
func hold(in Input, st State, events ...Event) Transition {
	return Transition{State: st, CanaryWeight: weightAt(in.Steps, st.StepIndex), Events: events}
}

func weightAt(steps []Step, idx int32) int32 {
	if idx < 0 || len(steps) == 0 {
		return 0
	}
	if int(idx) >= len(steps) {
		idx = int32(len(steps) - 1)
	}
	return steps[idx].Weight
}

func holdMessage(in Input, st State) string {
	cfg := in.Steps[st.StepIndex]
	var parts []string
	parts = append(parts, fmt.Sprintf("holding step %d/%d at %d%%", st.StepIndex+1, len(in.Steps), cfg.Weight))
	if in.Analysis != nil && st.SuccessfulRuns == 0 {
		parts = append(parts, "waiting for a passing analysis run")
	}
	return strings.Join(parts, ", ")
}

// until returns the delay from now to t, falling back to fallback when t is
// not in the future (the caller owes an analysis run that has not happened).
func until(t, now time.Time, fallback time.Duration) time.Duration {
	if d := t.Sub(now); d > 0 {
		return d
	}
	return fallback
}

// earliest returns the smaller positive duration; zero means "no deadline".
func earliest(a, b time.Duration) time.Duration {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	case a < b:
		return a
	default:
		return b
	}
}

func ptr[T any](v T) *T { return &v }
