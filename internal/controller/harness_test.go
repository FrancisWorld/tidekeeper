package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/analysis"
	"github.com/FrancisWorld/tidekeeper/internal/metrics"
	"github.com/FrancisWorld/tidekeeper/internal/rollout"
)

const ns = "shop"

var epoch = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func testScheme(t testing.TB) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme, gwv1.Install} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// scriptedEvaluator returns the next scripted sample on every call and
// records how often it ran.
type scriptedEvaluator struct {
	mu      sync.Mutex
	script  []rollout.SampleResult
	calls   int
	lastVar analysis.Vars
}

func (s *scriptedEvaluator) Evaluate(_ context.Context, templates []v1alpha1.MetricTemplate, vars analysis.Vars) analysis.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := rollout.SamplePass
	if s.calls < len(s.script) {
		res = s.script[s.calls]
	} else if n := len(s.script); n > 0 {
		res = s.script[n-1]
	}
	s.calls++
	s.lastVar = vars
	metricStatus := v1alpha1.MetricPass
	if res == rollout.SampleFail {
		metricStatus = v1alpha1.MetricFail
	}
	out := analysis.Result{Sample: rollout.Sample{Result: res, Summary: "error-rate: 0.2 < 0.01 is false"}}
	for _, tm := range templates {
		out.Metrics = append(out.Metrics, v1alpha1.MetricResult{Name: tm.Name, Result: metricStatus, Value: "0.2"})
	}
	return out
}

type harness struct {
	t       *testing.T
	c       client.Client
	clk     *clocktesting.FakeClock
	eval    *scriptedEvaluator
	rec     *events.FakeRecorder
	reg     *prometheus.Registry
	metrics *metrics.Metrics
	r       *ProgressiveRolloutReconciler
	key     types.NamespacedName
}

type harnessOpts struct {
	interceptors interceptor.Funcs
	objects      []client.Object
}

func newRollout() *v1alpha1.ProgressiveRollout {
	return &v1alpha1.ProgressiveRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: ns, Generation: 1},
		Spec: v1alpha1.ProgressiveRolloutSpec{
			Revision: "v2",
			Route:    v1alpha1.RouteReference{Name: "web", RuleName: ptr.To("main")},
			Backends: []v1alpha1.Backend{{Name: "checkout-blue", Port: 80}, {Name: "checkout-green", Port: 80}},
			Steps: []v1alpha1.Step{
				{Weight: 10, Duration: metav1.Duration{Duration: time.Minute}},
				{Weight: 50, Duration: metav1.Duration{Duration: time.Minute}},
			},
		},
	}
}

func withAnalysis(ro *v1alpha1.ProgressiveRollout) {
	ro.Spec.Analysis = &v1alpha1.Analysis{
		Interval:     metav1.Duration{Duration: 10 * time.Second},
		FailureLimit: 3,
		Metrics:      []v1alpha1.MetricReference{{TemplateRef: "error-rate"}},
	}
}

func newTemplate() *v1alpha1.MetricTemplate {
	return &v1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "error-rate", Namespace: ns},
		Spec: v1alpha1.MetricTemplateSpec{
			Provider:         v1alpha1.MetricProvider{Prometheus: v1alpha1.PrometheusProvider{Address: "http://prometheus:9090"}},
			Query:            `sum(rate(errors{svc="{{ .Canary }}"}[1m]))`,
			SuccessCondition: v1alpha1.SuccessCondition{Operator: v1alpha1.OperatorLess, Threshold: resource.MustParse("10m")},
			Timeout:          metav1.Duration{Duration: time.Second},
			NoData:           v1alpha1.NoDataFail,
		},
	}
}

func backendRef(name string, weight int32) gwv1.HTTPBackendRef {
	return gwv1.HTTPBackendRef{BackendRef: gwv1.BackendRef{
		BackendObjectReference: gwv1.BackendObjectReference{Name: gwv1.ObjectName(name), Port: ptr.To(gwv1.PortNumber(80))},
		Weight:                 ptr.To(weight),
	}}
}

func newRoute() *gwv1.HTTPRoute {
	return &gwv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns},
		Spec: gwv1.HTTPRouteSpec{Rules: []gwv1.HTTPRouteRule{
			{Name: ptr.To(gwv1.SectionName("main")), BackendRefs: []gwv1.HTTPBackendRef{backendRef("checkout-blue", 100), backendRef("mirror-target", 1)}},
			{Name: ptr.To(gwv1.SectionName("static")), BackendRefs: []gwv1.HTTPBackendRef{backendRef("static-assets", 1)}},
		}},
	}
}

func newHarness(t *testing.T, ro *v1alpha1.ProgressiveRollout, o harnessOpts) *harness {
	t.Helper()
	objs := append([]client.Object{ro, newRoute()}, o.objects...)
	c := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.ProgressiveRollout{}).
		WithInterceptorFuncs(o.interceptors).
		Build()

	reg := prometheus.NewRegistry()
	h := &harness{
		t: t, c: c, clk: clocktesting.NewFakeClock(epoch),
		eval: &scriptedEvaluator{}, rec: events.NewFakeRecorder(100),
		reg: reg, metrics: metrics.New(reg),
		key: client.ObjectKeyFromObject(ro),
	}
	h.r = &ProgressiveRolloutReconciler{
		Client: c, APIReader: c, Recorder: h.rec, Clock: h.clk, Evaluator: h.eval, Metrics: h.metrics,
	}
	return h
}

func (h *harness) reconcile() (ctrl.Result, error) {
	h.t.Helper()
	return h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: h.key})
}

func (h *harness) mustReconcile() ctrl.Result {
	h.t.Helper()
	res, err := h.reconcile()
	if err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
	return res
}

// step reconciles, then moves the clock forward by the requested delay the
// way the controller-runtime work queue would.
func (h *harness) step() ctrl.Result {
	h.t.Helper()
	res := h.mustReconcile()
	h.clk.Step(res.RequeueAfter)
	return res
}

func (h *harness) rollout() *v1alpha1.ProgressiveRollout {
	h.t.Helper()
	var ro v1alpha1.ProgressiveRollout
	if err := h.c.Get(context.Background(), h.key, &ro); err != nil {
		h.t.Fatal(err)
	}
	return &ro
}

func (h *harness) update(mutate func(*v1alpha1.ProgressiveRollout)) {
	h.t.Helper()
	ro := h.rollout()
	mutate(ro)
	if err := h.c.Update(context.Background(), ro); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) route() *gwv1.HTTPRoute {
	h.t.Helper()
	var r gwv1.HTTPRoute
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "web"}, &r); err != nil {
		h.t.Fatal(err)
	}
	return &r
}

// weights returns the weights of the named rule's backendRefs by service name.
func (h *harness) weights(rule string) map[string]int32 {
	h.t.Helper()
	out := map[string]int32{}
	for _, rl := range h.route().Spec.Rules {
		if rl.Name != nil && string(*rl.Name) == rule {
			for _, b := range rl.BackendRefs {
				out[string(b.Name)] = ptr.Deref(b.Weight, -1)
			}
		}
	}
	return out
}

func (h *harness) drainEvents() []string {
	var out []string
	for {
		select {
		case e := <-h.rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func (h *harness) condition(t string) *metav1.Condition {
	for _, c := range h.rollout().Status.Conditions {
		if c.Type == t {
			c := c
			return &c
		}
	}
	return nil
}

func (h *harness) counter(name string) float64 {
	h.t.Helper()
	fams, err := h.reg.Gather()
	if err != nil {
		h.t.Fatal(err)
	}
	var sum float64
	for _, f := range fams {
		if f.GetName() == name {
			for _, m := range f.GetMetric() {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

func reqRequest(k types.NamespacedName) ctrl.Request { return ctrl.Request{NamespacedName: k} }

func keyOf(o client.Object) types.NamespacedName { return client.ObjectKeyFromObject(o) }
