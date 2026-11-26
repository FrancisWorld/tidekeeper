package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Phase is the coarse lifecycle state of a rollout.
// +kubebuilder:validation:Enum=Progressing;Paused;Succeeded;RolledBack
type Phase string

const (
	// PhaseProgressing means traffic is being shifted step by step.
	PhaseProgressing Phase = "Progressing"
	// PhasePaused means the rollout is frozen, either by the user or by an
	// approval gate.
	PhasePaused Phase = "Paused"
	// PhaseSucceeded means the new revision was promoted to 100% of traffic.
	PhaseSucceeded Phase = "Succeeded"
	// PhaseRolledBack means the revision was rejected and all traffic is back
	// on the previous stable backend.
	PhaseRolledBack Phase = "RolledBack"
)

// PauseReason explains why a rollout is paused.
// +kubebuilder:validation:Enum=Manual;AwaitingApproval
type PauseReason string

const (
	// PauseManual is set when spec.paused is true.
	PauseManual PauseReason = "Manual"
	// PauseAwaitingApproval is set while an approval gate is closed.
	PauseAwaitingApproval PauseReason = "AwaitingApproval"
)

// Condition types reported in status.conditions.
const (
	// ConditionReady is true when the spec is valid and every object it
	// references (HTTPRoute, MetricTemplates) could be resolved.
	ConditionReady = "Ready"
	// ConditionProgressing is true while traffic is being shifted.
	ConditionProgressing = "Progressing"
	// ConditionPaused is true while the rollout is frozen.
	ConditionPaused = "Paused"
	// ConditionRouteSynced is true when the HTTPRoute carries the desired weights.
	ConditionRouteSynced = "RouteSynced"
	// ConditionSpecCurrent is false while the spec differs from the plan the
	// in-flight rollout is executing (the plan wins; bump spec.revision to apply).
	ConditionSpecCurrent = "SpecCurrent"
)

// ApprovalAnnotation approves approval gates up to and including the step
// index it holds. It is compared numerically, so it never needs resetting.
const ApprovalAnnotation = "delivery.tidekeeper.dev/approved-step"

// FinalizerName guards the cleanup of the HTTPRoute on deletion.
const FinalizerName = "delivery.tidekeeper.dev/route-cleanup"

// RouteReference names the HTTPRoute whose backend weights are managed.
type RouteReference struct {
	// name of an HTTPRoute in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// ruleName selects a single rule of the route. When empty, every rule that
	// already references one of the two backends is managed.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	RuleName *string `json:"ruleName,omitempty"`
}

// Backend is a Service that can receive traffic.
type Backend struct {
	// name of a Service in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// port of the Service that receives traffic.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// Step is one traffic weight to reach and hold.
type Step struct {
	// weight is the percentage of traffic sent to the candidate, 1 to 100.
	// Weights must strictly increase from one step to the next.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	Weight int32 `json:"weight"`

	// duration is how long to hold this weight before moving on. Analysis
	// runs while holding. Zero advances as soon as analysis (if any) passed
	// once.
	// +optional
	Duration metav1.Duration `json:"duration,omitempty"`

	// requireApproval closes a gate after the hold: the rollout pauses until
	// the annotation delivery.tidekeeper.dev/approved-step is set to this
	// step's index or higher.
	// +optional
	RequireApproval bool `json:"requireApproval,omitempty"`
}

// MetricReference selects a MetricTemplate in the same namespace.
type MetricReference struct {
	// templateRef is the name of a MetricTemplate.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	TemplateRef string `json:"templateRef"`
}

// Analysis configures automated health checks of the candidate.
type Analysis struct {
	// interval between analysis runs while a step is held.
	// +kubebuilder:default="30s"
	Interval metav1.Duration `json:"interval,omitempty"`

	// initialDelay postpones the first run of every step, giving the new
	// weight time to produce traffic.
	// +optional
	InitialDelay metav1.Duration `json:"initialDelay,omitempty"`

	// failureLimit is the number of consecutive failed runs that triggers a
	// rollback. A passing run resets the counter.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	FailureLimit int32 `json:"failureLimit,omitempty"`

	// metrics are evaluated on every run; all of them must pass.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Metrics []MetricReference `json:"metrics"`
}

// ProgressiveRolloutSpec is the desired delivery of one revision.
// +kubebuilder:validation:XValidation:rule="self.backends[0].name != self.backends[1].name",message="the two backends must be different Services"
type ProgressiveRolloutSpec struct {
	// revision identifies the candidate release, for example an image tag.
	// Changing it starts a new rollout; an in-flight rollout is superseded.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	Revision string `json:"revision"`

	// route is the HTTPRoute whose weights are shifted.
	Route RouteReference `json:"route"`

	// backends are the two Services that alternate between the stable and the
	// candidate role. The first one is stable until the first promotion; after
	// a promotion the roles swap. Deploy each new revision to the idle one.
	// +kubebuilder:validation:MinItems=2
	// +kubebuilder:validation:MaxItems=2
	Backends []Backend `json:"backends"`

	// steps are the traffic weights to walk through, in order.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=20
	Steps []Step `json:"steps"`

	// analysis enables automated promotion and rollback. Without it, steps
	// advance on their duration and approval gates only.
	// +optional
	Analysis *Analysis `json:"analysis,omitempty"`

	// paused freezes the rollout at its current weight.
	// +optional
	Paused bool `json:"paused,omitempty"`
}

// MetricResultStatus is the outcome of evaluating a single metric.
// +kubebuilder:validation:Enum=Pass;Fail;Skipped;Error
type MetricResultStatus string

// Metric outcomes.
const (
	MetricPass    MetricResultStatus = "Pass"
	MetricFail    MetricResultStatus = "Fail"
	MetricSkipped MetricResultStatus = "Skipped"
	MetricError   MetricResultStatus = "Error"
)

// MetricResult is the latest measurement of one metric.
type MetricResult struct {
	// name of the MetricTemplate.
	Name string `json:"name"`
	// value is the measured value, empty when nothing was measured.
	// +optional
	Value string `json:"value,omitempty"`
	// result of the comparison.
	Result MetricResultStatus `json:"result"`
	// message carries the error or the comparison that was evaluated.
	// +optional
	Message string `json:"message,omitempty"`
}

// AnalysisStatus summarises the analysis of the current step.
type AnalysisStatus struct {
	// consecutiveFailures counts failed runs since the last passing run.
	ConsecutiveFailures int32 `json:"consecutiveFailures"`
	// successfulRuns counts passing runs in the current step.
	SuccessfulRuns int32 `json:"successfulRuns"`
	// lastRunTime is when the analysis last ran.
	// +optional
	LastRunTime *metav1.MicroTime `json:"lastRunTime,omitempty"`
	// results are the metric outcomes of the last run.
	// +optional
	// +listType=map
	// +listMapKey=name
	Results []MetricResult `json:"results,omitempty"`
}

// RolloutPlan is the snapshot of everything that defines how an in-flight
// rollout runs. It is taken when the rollout starts and is the only source the
// controller reads while the rollout is in flight, so editing the spec at the
// same revision (for example with the webhook down) cannot redirect or
// shorten a running rollout.
type RolloutPlan struct {
	// route is the HTTPRoute being driven.
	Route RouteReference `json:"route"`
	// backends are the two Services taking part.
	Backends []Backend `json:"backends"`
	// steps are the traffic weights being walked through.
	Steps []Step `json:"steps"`
	// analysis is the health-check configuration, if any.
	// +optional
	Analysis *Analysis `json:"analysis,omitempty"`
}

// ProgressiveRolloutStatus is the observed state of a rollout.
type ProgressiveRolloutStatus struct {
	// observedGeneration is the generation the controller last acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// phase is the lifecycle state.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// revision is the revision this status describes.
	// +optional
	Revision string `json:"revision,omitempty"`

	// plan is the snapshot of the spec this revision is running with.
	// +optional
	Plan *RolloutPlan `json:"plan,omitempty"`

	// stableService receives the remaining traffic.
	// +optional
	StableService string `json:"stableService,omitempty"`

	// canaryService is the Service that gets the candidate revision.
	// +optional
	CanaryService string `json:"canaryService,omitempty"`

	// currentStep is the index into spec.steps being held.
	// +optional
	CurrentStep int32 `json:"currentStep"`

	// canaryWeight is the percentage of traffic the candidate should receive.
	// +optional
	CanaryWeight int32 `json:"canaryWeight"`

	// stepStartedAt is when the current step was entered, shifted forward by
	// time spent paused.
	// +optional
	StepStartedAt *metav1.MicroTime `json:"stepStartedAt,omitempty"`

	// pausedAt is set while the rollout is paused.
	// +optional
	PausedAt *metav1.MicroTime `json:"pausedAt,omitempty"`

	// pauseReason explains a paused phase.
	// +optional
	PauseReason PauseReason `json:"pauseReason,omitempty"`

	// completedAt is when the rollout reached a terminal phase.
	// +optional
	CompletedAt *metav1.MicroTime `json:"completedAt,omitempty"`

	// message is a human readable summary of the latest transition.
	// +optional
	Message string `json:"message,omitempty"`

	// analysis summarises the health checks of the current step.
	// +optional
	Analysis *AnalysisStatus `json:"analysis,omitempty"`

	// conditions follow the Kubernetes API conventions.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=tkpr,categories=tidekeeper
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Weight",type=integer,JSONPath=`.status.canaryWeight`
// +kubebuilder:printcolumn:name="Step",type=integer,JSONPath=`.status.currentStep`
// +kubebuilder:printcolumn:name="Revision",type=string,JSONPath=`.status.revision`
// +kubebuilder:printcolumn:name="Canary",type=string,JSONPath=`.status.canaryService`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ProgressiveRollout shifts traffic of a Gateway API HTTPRoute between two
// Services in weighted steps, gated by metric analysis.
type ProgressiveRollout struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ProgressiveRolloutSpec   `json:"spec"`
	Status ProgressiveRolloutStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ProgressiveRolloutList is a list of ProgressiveRollout.
type ProgressiveRolloutList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ProgressiveRollout `json:"items"`
}
