// Package rollout is the pure state machine behind ProgressiveRollout.
//
// It has no Kubernetes dependency: it receives the current state, the spec
// reduced to plain values, the time and an optional analysis sample, and
// returns the next state, the weight to apply and when to look again. All
// side effects (HTTPRoute updates, status writes, events) belong to the
// controller, which keeps every transition testable with a table.
package rollout

import "time"

// Phase is the lifecycle state of a rollout.
type Phase string

// Phases of a rollout.
const (
	PhaseProgressing Phase = "Progressing"
	PhasePaused      Phase = "Paused"
	PhaseSucceeded   Phase = "Succeeded"
	PhaseRolledBack  Phase = "RolledBack"
)

// Terminal reports whether the phase can no longer change without a new revision.
func (p Phase) Terminal() bool { return p == PhaseSucceeded || p == PhaseRolledBack }

// PauseReason explains a paused phase.
type PauseReason string

// Pause reasons.
const (
	PauseNone             PauseReason = ""
	PauseManual           PauseReason = "Manual"
	PauseAwaitingApproval PauseReason = "AwaitingApproval"
)

// Step is one traffic weight to hold.
type Step struct {
	Weight          int32
	Duration        time.Duration
	RequireApproval bool
}

// AnalysisConfig is the analysis section of the spec. A nil config means the
// rollout is not gated by metrics.
type AnalysisConfig struct {
	Interval     time.Duration
	InitialDelay time.Duration
	FailureLimit int32
}

// SampleResult is the aggregated outcome of one analysis run.
type SampleResult string

// Aggregated analysis outcomes.
const (
	// SamplePass means no metric failed and at least one passed.
	SamplePass SampleResult = "Pass"
	// SampleFail means at least one metric failed or errored.
	SampleFail SampleResult = "Fail"
	// SampleInconclusive means every metric was skipped; the run neither
	// counts as success nor as failure.
	SampleInconclusive SampleResult = "Inconclusive"
)

// Sample is the result of one analysis run executed by the caller.
type Sample struct {
	Result SampleResult
	// Summary names what failed, used in events and status messages.
	Summary string
}

// State is everything the machine remembers between calls. The controller
// persists it in the object status.
type State struct {
	Phase    Phase
	Revision string

	StepIndex     int32
	StepStartedAt time.Time

	PausedAt    *time.Time
	PauseReason PauseReason

	ConsecutiveFailures int32
	SuccessfulRuns      int32
	LastAnalysisAt      *time.Time

	CompletedAt *time.Time
	Message     string
}

// Input is a read-only description of the world for one decision.
type Input struct {
	Now      time.Time
	Revision string
	Steps    []Step
	Analysis *AnalysisConfig
	// Paused mirrors spec.paused.
	Paused bool
	// ApprovedStep is the highest step index whose gate is approved, or -1.
	ApprovedStep int32
	State        State
	// Sample is non-nil when the caller ran the analysis because AnalysisDue
	// returned true for this state.
	Sample *Sample
}

// EventType mirrors the Kubernetes event types.
type EventType string

// Event types.
const (
	EventNormal  EventType = "Normal"
	EventWarning EventType = "Warning"
)

// Event is something worth telling the user about.
type Event struct {
	Type    EventType
	Reason  string
	Message string
}

// Transition is the machine's answer.
type Transition struct {
	State State
	// CanaryWeight is the percentage the candidate must receive now, relative
	// to the roles in force before Promoted is applied.
	CanaryWeight int32
	// Promoted is true on the call that completes the rollout: the caller
	// swaps the stable and canary roles when persisting State.
	Promoted bool
	// RequeueAfter is zero when nothing time-based is pending.
	RequeueAfter time.Duration
	Events       []Event
}
