package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Operator is a comparison operator used by a success condition.
// +kubebuilder:validation:Enum="<";"<=";">";">=";"=="
type Operator string

// Supported comparison operators.
const (
	OperatorLess         Operator = "<"
	OperatorLessEqual    Operator = "<="
	OperatorGreater      Operator = ">"
	OperatorGreaterEqual Operator = ">="
	OperatorEqual        Operator = "=="
)

// NoDataPolicy decides how an empty query result is interpreted.
// +kubebuilder:validation:Enum=Fail;Ignore
type NoDataPolicy string

const (
	// NoDataFail counts an empty result as a failed measurement. A canary
	// that cannot be measured is not proven healthy.
	NoDataFail NoDataPolicy = "Fail"
	// NoDataIgnore treats an empty result as inconclusive: it neither counts
	// as a success nor as a failure.
	NoDataIgnore NoDataPolicy = "Ignore"
)

// PrometheusProvider points at a Prometheus-compatible HTTP API.
type PrometheusProvider struct {
	// address is the base URL of the query API, for example
	// http://prometheus.monitoring:9090.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Address string `json:"address"`
}

// MetricProvider selects where a metric is read from.
type MetricProvider struct {
	// prometheus queries a Prometheus-compatible instant-query API.
	Prometheus PrometheusProvider `json:"prometheus"`
}

// SuccessCondition is the comparison that makes a measurement pass.
type SuccessCondition struct {
	// operator compares the measured value (left) with the threshold (right).
	Operator Operator `json:"operator"`
	// threshold is the value the measurement is compared with.
	Threshold resource.Quantity `json:"threshold"`
}

// MetricTemplateSpec defines one reusable health signal.
type MetricTemplateSpec struct {
	// provider selects the metrics backend.
	Provider MetricProvider `json:"provider"`

	// query is an instant query. It is a Go text/template and may use
	// {{ .Namespace }}, {{ .Rollout }}, {{ .Stable }}, {{ .Canary }} and
	// {{ .Revision }}. The query must return exactly one sample.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Query string `json:"query"`

	// successCondition decides whether the measured value is healthy.
	SuccessCondition SuccessCondition `json:"successCondition"`

	// timeout bounds a single query.
	// +kubebuilder:default="10s"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitempty"`

	// noData decides how an empty result is treated. Defaults to Fail.
	// +kubebuilder:default=Fail
	// +optional
	NoData NoDataPolicy `json:"noData,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=tkmt,categories=tidekeeper
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.spec.provider.prometheus.address`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// MetricTemplate is a reusable, parameterised health query that rollouts
// reference from their analysis section.
type MetricTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec MetricTemplateSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// MetricTemplateList is a list of MetricTemplate.
type MetricTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MetricTemplate `json:"items"`
}
