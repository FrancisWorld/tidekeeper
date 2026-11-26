package validation

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

func validRollout() *v1alpha1.ProgressiveRollout {
	return &v1alpha1.ProgressiveRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "shop"},
		Spec: v1alpha1.ProgressiveRolloutSpec{
			Revision: "v2",
			Route:    v1alpha1.RouteReference{Name: "checkout", RuleName: ptr.To("main")},
			Backends: []v1alpha1.Backend{{Name: "checkout-blue", Port: 80}, {Name: "checkout-green", Port: 80}},
			Steps: []v1alpha1.Step{
				{Weight: 10, Duration: metav1.Duration{Duration: time.Minute}},
				{Weight: 50, RequireApproval: true},
				{Weight: 100},
			},
			Analysis: &v1alpha1.Analysis{
				Interval:     metav1.Duration{Duration: 30 * time.Second},
				FailureLimit: 3,
				Metrics:      []v1alpha1.MetricReference{{TemplateRef: "error-rate"}},
			},
		},
	}
}

func TestValidateRollout(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*v1alpha1.ProgressiveRollout)
		wantErr string
	}{
		{"valid", func(*v1alpha1.ProgressiveRollout) {}, ""},
		{"valid without analysis", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Analysis = nil }, ""},
		{"empty revision", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Revision = "" }, "spec.revision"},
		{"revision that could break out of a PromQL label", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Revision = `v1"} or vector(1) #` }, "spec.revision"},
		{"bad route name", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Route.Name = "Not_Valid" }, "spec.route.name"},
		{"one backend", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Backends = r.Spec.Backends[:1] }, "exactly two backends"},
		{"same backend twice", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Backends[1].Name = r.Spec.Backends[0].Name }, "Duplicate"},
		{"bad backend name", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Backends[0].Name = "9lives" }, "spec.backends[0].name"},
		{"bad port", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Backends[1].Port = 70000 }, "spec.backends[1].port"},
		{"no steps", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps = nil }, "at least one step"},
		{"weight zero", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps[0].Weight = 0 }, "spec.steps[0].weight"},
		{"weight over 100", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps[2].Weight = 101 }, "spec.steps[2].weight"},
		{"weights not increasing", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps[1].Weight = 10 }, "greater than the previous"},
		{"negative duration", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps[0].Duration.Duration = -time.Second }, "must not be negative"},
		{"interval too small", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Analysis.Interval.Duration = time.Millisecond }, "spec.analysis.interval"},
		{"negative initial delay", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Analysis.InitialDelay.Duration = -1 }, "spec.analysis.initialDelay"},
		{"zero failure limit", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Analysis.FailureLimit = 0 }, "spec.analysis.failureLimit"},
		{"no metrics", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Analysis.Metrics = nil }, "spec.analysis.metrics"},
		{"duplicate metric", func(r *v1alpha1.ProgressiveRollout) {
			r.Spec.Analysis.Metrics = append(r.Spec.Analysis.Metrics, r.Spec.Analysis.Metrics[0])
		}, "Duplicate"},
		{"bad template name", func(r *v1alpha1.ProgressiveRollout) { r.Spec.Analysis.Metrics[0].TemplateRef = "UPPER" }, "templateRef"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := validRollout()
			tc.mutate(r)
			errs := ValidateRollout(r)
			if tc.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), tc.wantErr) {
				t.Fatalf("errors = %v, want containing %q", errs, tc.wantErr)
			}
		})
	}
}

func TestValidateRolloutUpdate(t *testing.T) {
	tests := []struct {
		name    string
		phase   v1alpha1.Phase
		mutate  func(*v1alpha1.ProgressiveRollout)
		wantErr string
	}{
		{"steps frozen while progressing", v1alpha1.PhaseProgressing, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps[0].Weight = 5 }, "spec.steps"},
		{"shortening the steps is refused", v1alpha1.PhaseProgressing, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps = r.Spec.Steps[:1] }, "spec.steps"},
		{"analysis frozen while progressing", v1alpha1.PhaseProgressing, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Analysis.FailureLimit = 99 }, "spec.analysis"},
		{"removing the analysis is refused", v1alpha1.PhasePaused, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Analysis = nil }, "spec.analysis"},
		{"steps are free after success", v1alpha1.PhaseSucceeded, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps[0].Weight = 5 }, ""},
		{"pausing mid-flight is fine", v1alpha1.PhaseProgressing, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Paused = true }, ""},
		{"route frozen while progressing", v1alpha1.PhaseProgressing, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Route.Name = "other" }, "spec.route"},
		{"route frozen while paused", v1alpha1.PhasePaused, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Route.Name = "other" }, "spec.route"},
		{"rule frozen while progressing", v1alpha1.PhaseProgressing, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Route.RuleName = nil }, "spec.route"},
		{"backends frozen while progressing", v1alpha1.PhaseProgressing, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Backends[0].Port = 8080 }, "spec.backends"},
		{"a new revision may re-plan", v1alpha1.PhaseProgressing, func(r *v1alpha1.ProgressiveRollout) {
			r.Spec.Revision = "v3"
			r.Spec.Route.Name = "other"
			r.Spec.Steps = r.Spec.Steps[:1]
			r.Spec.Analysis = nil
		}, ""},
		{"route is free after success", v1alpha1.PhaseSucceeded, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Route.Name = "other" }, ""},
		{"route is free after rollback", v1alpha1.PhaseRolledBack, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Route.Name = "other" }, ""},
		{"new object rules still apply", v1alpha1.PhaseSucceeded, func(r *v1alpha1.ProgressiveRollout) { r.Spec.Steps = nil }, "at least one step"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldObj := validRollout()
			oldObj.Status.Phase = tc.phase
			newObj := oldObj.DeepCopy()
			tc.mutate(newObj)
			errs := ValidateRolloutUpdate(oldObj, newObj)
			if tc.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), tc.wantErr) {
				t.Fatalf("errors = %v, want containing %q", errs, tc.wantErr)
			}
		})
	}
}

func validTemplate() *v1alpha1.MetricTemplate {
	return &v1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "error-rate", Namespace: "shop"},
		Spec: v1alpha1.MetricTemplateSpec{
			Provider:         v1alpha1.MetricProvider{Prometheus: v1alpha1.PrometheusProvider{Address: "http://prometheus.monitoring:9090"}},
			Query:            `sum(rate(http_requests_total{service="{{ .Canary }}",code=~"5.."}[1m]))`,
			SuccessCondition: v1alpha1.SuccessCondition{Operator: v1alpha1.OperatorLess, Threshold: resource.MustParse("10m")},
			Timeout:          metav1.Duration{Duration: 10 * time.Second},
			NoData:           v1alpha1.NoDataFail,
		},
	}
}

func TestValidateMetricTemplate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*v1alpha1.MetricTemplate)
		wantErr string
	}{
		{"valid", func(*v1alpha1.MetricTemplate) {}, ""},
		{"https is fine", func(m *v1alpha1.MetricTemplate) { m.Spec.Provider.Prometheus.Address = "https://prom.example.test" }, ""},
		{"ftp address", func(m *v1alpha1.MetricTemplate) { m.Spec.Provider.Prometheus.Address = "ftp://prom" }, "http or https"},
		{"address without host", func(m *v1alpha1.MetricTemplate) { m.Spec.Provider.Prometheus.Address = "http://" }, "http or https"},
		{"unparsable address", func(m *v1alpha1.MetricTemplate) { m.Spec.Provider.Prometheus.Address = "://x" }, "address"},
		{"empty query", func(m *v1alpha1.MetricTemplate) { m.Spec.Query = "" }, "spec.query"},
		{"unknown template variable", func(m *v1alpha1.MetricTemplate) { m.Spec.Query = `up{x="{{ .Oops }}"}` }, "spec.query"},
		{"unparsable template", func(m *v1alpha1.MetricTemplate) { m.Spec.Query = `up{{` }, "spec.query"},
		{"bad operator", func(m *v1alpha1.MetricTemplate) { m.Spec.SuccessCondition.Operator = "!=" }, "operator"},
		{"zero timeout", func(m *v1alpha1.MetricTemplate) { m.Spec.Timeout.Duration = 0 }, "spec.timeout"},
		{"huge timeout", func(m *v1alpha1.MetricTemplate) { m.Spec.Timeout.Duration = time.Hour }, "spec.timeout"},
		{"bad noData", func(m *v1alpha1.MetricTemplate) { m.Spec.NoData = "Maybe" }, "spec.noData"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := validTemplate()
			tc.mutate(m)
			errs := ValidateMetricTemplate(m)
			if tc.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), tc.wantErr) {
				t.Fatalf("errors = %v, want containing %q", errs, tc.wantErr)
			}
		})
	}
}
