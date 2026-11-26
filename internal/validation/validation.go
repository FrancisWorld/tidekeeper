// Package validation holds the semantic rules of the API that OpenAPI schema
// validation cannot express. The admission webhook enforces them on write and
// the controller re-checks them on read, so an object that slipped in while
// the webhook was down is reported instead of acted on.
package validation

import (
	"fmt"
	"net/url"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/analysis"
)

const (
	// MinAnalysisInterval keeps a mistyped interval from hammering the metrics backend.
	MinAnalysisInterval = 100 * time.Millisecond
	// MaxQueryTimeout bounds how long a single query may hold a worker.
	MaxQueryTimeout = 5 * time.Minute
)

// ValidateRollout checks a ProgressiveRollout spec.
func ValidateRollout(r *v1alpha1.ProgressiveRollout) field.ErrorList {
	var errs field.ErrorList
	spec := field.NewPath("spec")
	s := &r.Spec

	for _, msg := range validation.IsValidLabelValue(s.Revision) {
		errs = append(errs, field.Invalid(spec.Child("revision"), s.Revision, msg))
	}
	if s.Revision == "" {
		errs = append(errs, field.Required(spec.Child("revision"), "a revision is required"))
	}

	for _, msg := range apivalidation.NameIsDNSSubdomain(s.Route.Name, false) {
		errs = append(errs, field.Invalid(spec.Child("route", "name"), s.Route.Name, msg))
	}

	errs = append(errs, validateBackends(spec.Child("backends"), s.Backends)...)
	errs = append(errs, validateSteps(spec.Child("steps"), s.Steps)...)
	if s.Analysis != nil {
		errs = append(errs, validateAnalysis(spec.Child("analysis"), s.Analysis)...)
	}
	return errs
}

func validateBackends(p *field.Path, backends []v1alpha1.Backend) field.ErrorList {
	var errs field.ErrorList
	if len(backends) != 2 {
		return append(errs, field.Invalid(p, len(backends), "exactly two backends are required"))
	}
	for i, b := range backends {
		for _, msg := range validation.IsDNS1035Label(b.Name) {
			errs = append(errs, field.Invalid(p.Index(i).Child("name"), b.Name, msg))
		}
		for _, msg := range validation.IsValidPortNum(int(b.Port)) {
			errs = append(errs, field.Invalid(p.Index(i).Child("port"), b.Port, msg))
		}
	}
	if backends[0].Name == backends[1].Name {
		errs = append(errs, field.Duplicate(p.Index(1).Child("name"), backends[1].Name))
	}
	return errs
}

func validateSteps(p *field.Path, steps []v1alpha1.Step) field.ErrorList {
	var errs field.ErrorList
	if len(steps) == 0 {
		return append(errs, field.Required(p, "at least one step is required"))
	}
	var prev int32
	for i, st := range steps {
		w := p.Index(i).Child("weight")
		if st.Weight < 1 || st.Weight > 100 {
			errs = append(errs, field.Invalid(w, st.Weight, "must be between 1 and 100"))
		} else if st.Weight <= prev {
			errs = append(errs, field.Invalid(w, st.Weight, fmt.Sprintf("must be greater than the previous step's weight (%d)", prev)))
		}
		prev = max(prev, st.Weight)
		if st.Duration.Duration < 0 {
			errs = append(errs, field.Invalid(p.Index(i).Child("duration"), st.Duration.Duration.String(), "must not be negative"))
		}
	}
	return errs
}

func validateAnalysis(p *field.Path, a *v1alpha1.Analysis) field.ErrorList {
	var errs field.ErrorList
	if a.Interval.Duration < MinAnalysisInterval {
		errs = append(errs, field.Invalid(p.Child("interval"), a.Interval.Duration.String(),
			fmt.Sprintf("must be at least %s", MinAnalysisInterval)))
	}
	if a.InitialDelay.Duration < 0 {
		errs = append(errs, field.Invalid(p.Child("initialDelay"), a.InitialDelay.Duration.String(), "must not be negative"))
	}
	if a.FailureLimit < 1 {
		errs = append(errs, field.Invalid(p.Child("failureLimit"), a.FailureLimit, "must be at least 1"))
	}
	if len(a.Metrics) == 0 {
		errs = append(errs, field.Required(p.Child("metrics"), "at least one metric is required"))
	}
	seen := map[string]bool{}
	for i, m := range a.Metrics {
		mp := p.Child("metrics").Index(i).Child("templateRef")
		for _, msg := range apivalidation.NameIsDNSSubdomain(m.TemplateRef, false) {
			errs = append(errs, field.Invalid(mp, m.TemplateRef, msg))
		}
		if seen[m.TemplateRef] {
			errs = append(errs, field.Duplicate(mp, m.TemplateRef))
		}
		seen[m.TemplateRef] = true
	}
	return errs
}

// inFlight reports whether the rollout is actively moving traffic.
func inFlight(r *v1alpha1.ProgressiveRollout) bool {
	return r.Status.Phase == v1alpha1.PhaseProgressing || r.Status.Phase == v1alpha1.PhasePaused
}

// ValidateRolloutUpdate adds the rules that compare the old and new object.
// Everything that defines how a rollout runs (route, backends, steps,
// analysis) is frozen while traffic is split: changing it mid-flight could
// strand weight on a Service the controller no longer tracks, or shorten the
// plan into an unanalysed promotion. spec.paused stays editable. The
// controller does not depend on this check: it runs from the plan snapshot in
// status, so the rule only gives users an early, readable error.
func ValidateRolloutUpdate(oldObj, newObj *v1alpha1.ProgressiveRollout) field.ErrorList {
	errs := ValidateRollout(newObj)
	if !inFlight(oldObj) || oldObj.Spec.Revision != newObj.Spec.Revision {
		// A new revision supersedes the running rollout and may re-plan it.
		return errs
	}
	spec := field.NewPath("spec")
	const msg = "cannot change while a rollout is in flight; change spec.revision to supersede it"
	frozen := []struct {
		name     string
		old, new any
	}{
		{"route", oldObj.Spec.Route, newObj.Spec.Route},
		{"backends", oldObj.Spec.Backends, newObj.Spec.Backends},
		{"steps", oldObj.Spec.Steps, newObj.Spec.Steps},
		{"analysis", oldObj.Spec.Analysis, newObj.Spec.Analysis},
	}
	for _, f := range frozen {
		if !equality.Semantic.DeepEqual(f.old, f.new) {
			errs = append(errs, field.Forbidden(spec.Child(f.name), msg))
		}
	}
	return errs
}

// ValidateMetricTemplate checks a MetricTemplate spec.
func ValidateMetricTemplate(t *v1alpha1.MetricTemplate) field.ErrorList {
	var errs field.ErrorList
	spec := field.NewPath("spec")
	s := &t.Spec

	addr := spec.Child("provider", "prometheus", "address")
	if u, err := url.Parse(s.Provider.Prometheus.Address); err != nil {
		errs = append(errs, field.Invalid(addr, s.Provider.Prometheus.Address, err.Error()))
	} else if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, field.Invalid(addr, s.Provider.Prometheus.Address, "must be an http or https URL with a host"))
	}

	if s.Query == "" {
		errs = append(errs, field.Required(spec.Child("query"), "a query is required"))
	} else if err := analysis.ValidateQuery(s.Query); err != nil {
		errs = append(errs, field.Invalid(spec.Child("query"), s.Query, err.Error()))
	}

	switch s.SuccessCondition.Operator {
	case v1alpha1.OperatorLess, v1alpha1.OperatorLessEqual, v1alpha1.OperatorGreater,
		v1alpha1.OperatorGreaterEqual, v1alpha1.OperatorEqual:
	default:
		errs = append(errs, field.NotSupported(spec.Child("successCondition", "operator"),
			s.SuccessCondition.Operator, []string{"<", "<=", ">", ">=", "=="}))
	}

	if s.Timeout.Duration <= 0 || s.Timeout.Duration > MaxQueryTimeout {
		errs = append(errs, field.Invalid(spec.Child("timeout"), s.Timeout.Duration.String(),
			fmt.Sprintf("must be positive and at most %s", MaxQueryTimeout)))
	}

	switch s.NoData {
	case v1alpha1.NoDataFail, v1alpha1.NoDataIgnore:
	default:
		errs = append(errs, field.NotSupported(spec.Child("noData"), s.NoData,
			[]string{string(v1alpha1.NoDataFail), string(v1alpha1.NoDataIgnore)}))
	}
	return errs
}
