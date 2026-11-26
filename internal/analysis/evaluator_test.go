package analysis

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/rollout"
)

type providerFunc func(ctx context.Context, address, query string) (float64, error)

func (f providerFunc) Query(ctx context.Context, address, query string) (float64, error) {
	return f(ctx, address, query)
}

func tmpl(name, query string, op v1alpha1.Operator, threshold string) v1alpha1.MetricTemplate {
	return v1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.MetricTemplateSpec{
			Provider:         v1alpha1.MetricProvider{Prometheus: v1alpha1.PrometheusProvider{Address: "http://prom:9090"}},
			Query:            query,
			SuccessCondition: v1alpha1.SuccessCondition{Operator: op, Threshold: resource.MustParse(threshold)},
			Timeout:          metav1.Duration{Duration: time.Second},
			NoData:           v1alpha1.NoDataFail,
		},
	}
}

var vars = Vars{Namespace: "shop", Rollout: "checkout", Stable: "checkout-blue", Canary: "checkout-green", Revision: "v7"}

func TestRenderQuery(t *testing.T) {
	got, err := RenderQuery(`rate(errors{ns="{{ .Namespace }}",svc="{{ .Canary }}",rev="{{ .Revision }}"}[1m])`, vars)
	if err != nil {
		t.Fatal(err)
	}
	want := `rate(errors{ns="shop",svc="checkout-green",rev="v7"}[1m])`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	for _, bad := range []string{`up{svc="{{ .Typo }}"}`, `up{{`, `{{ .Canary.Nope }}`} {
		if _, err := RenderQuery(bad, vars); err == nil {
			t.Errorf("RenderQuery(%q) succeeded, want error", bad)
		}
		if err := ValidateQuery(bad); err == nil {
			t.Errorf("ValidateQuery(%q) succeeded, want error", bad)
		}
	}
	if err := ValidateQuery(`up{svc="{{ .Stable }}"}`); err != nil {
		t.Errorf("ValidateQuery rejected a valid template: %v", err)
	}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		op   v1alpha1.Operator
		v, t float64
		want bool
	}{
		{v1alpha1.OperatorLess, 1, 2, true}, {v1alpha1.OperatorLess, 2, 2, false},
		{v1alpha1.OperatorLessEqual, 2, 2, true}, {v1alpha1.OperatorLessEqual, 3, 2, false},
		{v1alpha1.OperatorGreater, 3, 2, true}, {v1alpha1.OperatorGreater, 2, 2, false},
		{v1alpha1.OperatorGreaterEqual, 2, 2, true}, {v1alpha1.OperatorGreaterEqual, 1, 2, false},
		{v1alpha1.OperatorEqual, 2, 2, true}, {v1alpha1.OperatorEqual, 2, 3, false},
		{"!=", 1, 2, false},
	}
	for _, tc := range tests {
		if got := Compare(tc.op, tc.v, tc.t); got != tc.want {
			t.Errorf("%v %s %v = %v, want %v", tc.v, tc.op, tc.t, got, tc.want)
		}
	}
}

func TestEvaluate(t *testing.T) {
	ignore := tmpl("latency", `q-latency`, v1alpha1.OperatorLess, "0.5")
	ignore.Spec.NoData = v1alpha1.NoDataIgnore

	tests := []struct {
		name       string
		templates  []v1alpha1.MetricTemplate
		values     map[string]float64
		errs       map[string]error
		wantResult rollout.SampleResult
		wantStatus []v1alpha1.MetricResultStatus
		wantInSumm string
	}{
		{
			name:       "all metrics healthy",
			templates:  []v1alpha1.MetricTemplate{tmpl("errors", "q-errors", v1alpha1.OperatorLess, "0.01"), tmpl("latency", "q-latency", v1alpha1.OperatorLess, "0.5")},
			values:     map[string]float64{"q-errors": 0.001, "q-latency": 0.2},
			wantResult: rollout.SamplePass,
			wantStatus: []v1alpha1.MetricResultStatus{v1alpha1.MetricPass, v1alpha1.MetricPass},
		},
		{
			name:       "one unhealthy metric fails the run and is named",
			templates:  []v1alpha1.MetricTemplate{tmpl("errors", "q-errors", v1alpha1.OperatorLess, "0.01"), tmpl("latency", "q-latency", v1alpha1.OperatorLess, "0.5")},
			values:     map[string]float64{"q-errors": 0.2, "q-latency": 0.2},
			wantResult: rollout.SampleFail,
			wantStatus: []v1alpha1.MetricResultStatus{v1alpha1.MetricFail, v1alpha1.MetricPass},
			wantInSumm: "errors: 0.2 < 0.01 is false",
		},
		{
			name:       "no data fails by default",
			templates:  []v1alpha1.MetricTemplate{tmpl("errors", "q-errors", v1alpha1.OperatorLess, "0.01")},
			errs:       map[string]error{"q-errors": ErrNoData},
			wantResult: rollout.SampleFail,
			wantStatus: []v1alpha1.MetricResultStatus{v1alpha1.MetricFail},
			wantInSumm: "no data",
		},
		{
			name:       "ignored no data alone is inconclusive",
			templates:  []v1alpha1.MetricTemplate{ignore},
			errs:       map[string]error{"q-latency": ErrNoData},
			wantResult: rollout.SampleInconclusive,
			wantStatus: []v1alpha1.MetricResultStatus{v1alpha1.MetricSkipped},
			wantInSumm: "latency",
		},
		{
			name:       "ignored no data next to a pass still passes",
			templates:  []v1alpha1.MetricTemplate{ignore, tmpl("errors", "q-errors", v1alpha1.OperatorLess, "0.01")},
			values:     map[string]float64{"q-errors": 0},
			errs:       map[string]error{"q-latency": ErrNoData},
			wantResult: rollout.SamplePass,
			wantStatus: []v1alpha1.MetricResultStatus{v1alpha1.MetricSkipped, v1alpha1.MetricPass},
		},
		{
			name:       "provider errors count as failures",
			templates:  []v1alpha1.MetricTemplate{tmpl("errors", "q-errors", v1alpha1.OperatorLess, "0.01")},
			errs:       map[string]error{"q-errors": errors.New("connection refused")},
			wantResult: rollout.SampleFail,
			wantStatus: []v1alpha1.MetricResultStatus{v1alpha1.MetricError},
			wantInSumm: "connection refused",
		},
		{
			name:       "a broken template is an error, not a pass",
			templates:  []v1alpha1.MetricTemplate{tmpl("errors", `up{x="{{ .Nope }}"}`, v1alpha1.OperatorLess, "1")},
			wantResult: rollout.SampleFail,
			wantStatus: []v1alpha1.MetricResultStatus{v1alpha1.MetricError},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{Provider: providerFunc(func(_ context.Context, _, q string) (float64, error) {
				if err := tc.errs[q]; err != nil {
					return 0, err
				}
				return tc.values[q], nil
			})}
			res := r.Evaluate(context.Background(), tc.templates, vars)
			if res.Sample.Result != tc.wantResult {
				t.Fatalf("result = %s, want %s (%+v)", res.Sample.Result, tc.wantResult, res.Metrics)
			}
			for i, want := range tc.wantStatus {
				if res.Metrics[i].Result != want || res.Metrics[i].Name != tc.templates[i].Name {
					t.Errorf("metric %d = %+v, want %s/%s", i, res.Metrics[i], tc.templates[i].Name, want)
				}
			}
			if !strings.Contains(res.Sample.Summary, tc.wantInSumm) {
				t.Errorf("summary %q does not contain %q", res.Sample.Summary, tc.wantInSumm)
			}
		})
	}
}

func TestEvaluateRendersVariablesIntoTheQuery(t *testing.T) {
	var got string
	r := &Runner{Provider: providerFunc(func(_ context.Context, address, q string) (float64, error) {
		if address != "http://prom:9090" {
			t.Errorf("address = %q", address)
		}
		got = q
		return 0, nil
	})}
	r.Evaluate(context.Background(), []v1alpha1.MetricTemplate{
		tmpl("errors", `rate(x{svc="{{ .Canary }}"}[1m])`, v1alpha1.OperatorLess, "1"),
	}, vars)
	if got != `rate(x{svc="checkout-green"}[1m])` {
		t.Fatalf("query = %q", got)
	}
}

func TestEvaluateRunsMetricsConcurrentlyWithPerMetricTimeouts(t *testing.T) {
	var inFlight, peak atomic.Int32
	var mu sync.Mutex
	started := make(chan struct{}, 3)
	gate := make(chan struct{})

	r := &Runner{Provider: providerFunc(func(ctx context.Context, _, q string) (float64, error) {
		n := inFlight.Add(1)
		mu.Lock()
		if n > peak.Load() {
			peak.Store(n)
		}
		mu.Unlock()
		defer inFlight.Add(-1)
		started <- struct{}{}
		if q == "q-hang" {
			<-ctx.Done() // only the timeout releases it
			return 0, ctx.Err()
		}
		<-gate
		return 0, nil
	})}

	hang := tmpl("hang", "q-hang", v1alpha1.OperatorLess, "1")
	hang.Spec.Timeout = metav1.Duration{Duration: 100 * time.Millisecond}
	templates := []v1alpha1.MetricTemplate{
		tmpl("a", "q-a", v1alpha1.OperatorLess, "1"),
		tmpl("b", "q-b", v1alpha1.OperatorLess, "1"),
		hang,
	}

	done := make(chan Result)
	go func() { done <- r.Evaluate(context.Background(), templates, vars) }()
	for range templates {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("metrics are not evaluated in parallel")
		}
	}
	close(gate)
	res := <-done

	if peak.Load() != 3 {
		t.Errorf("peak concurrency = %d, want 3", peak.Load())
	}
	want := []v1alpha1.MetricResultStatus{v1alpha1.MetricPass, v1alpha1.MetricPass, v1alpha1.MetricError}
	for i, m := range res.Metrics {
		if m.Result != want[i] {
			t.Errorf("metric %s = %s, want %s", m.Name, m.Result, want[i])
		}
	}
	if !strings.Contains(res.Metrics[2].Message, "deadline exceeded") {
		t.Errorf("timeout message = %q", res.Metrics[2].Message)
	}
}

func TestEvaluateReportsDurations(t *testing.T) {
	var seen []v1alpha1.MetricResultStatus
	var mu sync.Mutex
	r := &Runner{
		Provider: providerFunc(func(context.Context, string, string) (float64, error) { return 5, nil }),
		Observe: func(res v1alpha1.MetricResultStatus, took time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			if took < 0 {
				t.Error("negative duration")
			}
			seen = append(seen, res)
		},
	}
	r.Evaluate(context.Background(), []v1alpha1.MetricTemplate{tmpl("a", "q", v1alpha1.OperatorLess, "1")}, vars)
	if len(seen) != 1 || seen[0] != v1alpha1.MetricFail {
		t.Fatalf("observed %v", seen)
	}
}

func TestEvaluateSurfacesADeniedProviderHost(t *testing.T) {
	r := &Runner{Provider: &Prometheus{}} // default: nothing allowed
	res := r.Evaluate(context.Background(), []v1alpha1.MetricTemplate{
		tmpl("errors", "up", v1alpha1.OperatorLess, "1"),
	}, vars)
	if res.Sample.Result != rollout.SampleFail || !strings.Contains(res.Metrics[0].Message, "--allowed-provider-hosts") {
		t.Fatalf("result = %+v", res)
	}
}
