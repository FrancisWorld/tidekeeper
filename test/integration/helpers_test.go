package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

const waitTimeout = 30 * time.Second

// fixture is an isolated namespace holding a route and the two backends' names.
type fixture struct {
	ns, blue, green string
}

func newFixture(t *testing.T, name string) *fixture {
	t.Helper()
	return newFixtureWith(t, name, false)
}

// newBypassedFixture is a fixture whose namespace skips admission, as if the
// webhook were disabled or failurePolicy were Ignore during an outage.
func newBypassedFixture(t *testing.T, name string) *fixture {
	t.Helper()
	return newFixtureWith(t, name, true)
}

func newFixtureWith(t *testing.T, name string, bypassAdmission bool) *fixture {
	t.Helper()
	ns := "it-" + strings.ToLower(name)
	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	if bypassAdmission {
		nsObj.Labels = map[string]string{skipWebhookLabel: "true"}
	}
	if err := k8s.Create(context.Background(), nsObj); err != nil {
		t.Fatal(err)
	}
	f := &fixture{ns: ns, blue: "blue-" + name, green: "green-" + name}
	route := &gwv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns},
		Spec: gwv1.HTTPRouteSpec{Rules: []gwv1.HTTPRouteRule{{
			Name: ptr.To(gwv1.SectionName("main")),
			BackendRefs: []gwv1.HTTPBackendRef{{BackendRef: gwv1.BackendRef{
				BackendObjectReference: gwv1.BackendObjectReference{Name: gwv1.ObjectName(f.blue), Port: ptr.To(gwv1.PortNumber(80))},
				Weight:                 ptr.To(int32(100)),
			}}},
		}}},
	}
	if err := k8s.Create(context.Background(), route); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) template(t *testing.T, noData v1alpha1.NoDataPolicy) {
	t.Helper()
	tm := &v1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "error-rate", Namespace: f.ns},
		Spec: v1alpha1.MetricTemplateSpec{
			Provider:         v1alpha1.MetricProvider{Prometheus: v1alpha1.PrometheusProvider{Address: "http://prometheus.invalid:9090"}},
			Query:            `error_rate{service="{{ .Canary }}"}`,
			SuccessCondition: v1alpha1.SuccessCondition{Operator: v1alpha1.OperatorLess, Threshold: resource.MustParse("100m")},
			Timeout:          metav1.Duration{Duration: 2 * time.Second},
			NoData:           noData,
		},
	}
	if err := k8s.Create(context.Background(), tm); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) rollout(name string, steps []v1alpha1.Step, withAnalysis bool) *v1alpha1.ProgressiveRollout {
	ro := &v1alpha1.ProgressiveRollout{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns},
		Spec: v1alpha1.ProgressiveRolloutSpec{
			Revision: "v2",
			Route:    v1alpha1.RouteReference{Name: "web", RuleName: ptr.To("main")},
			Backends: []v1alpha1.Backend{{Name: f.blue, Port: 80}, {Name: f.green, Port: 80}},
			Steps:    steps,
		},
	}
	if withAnalysis {
		ro.Spec.Analysis = &v1alpha1.Analysis{
			Interval:     metav1.Duration{Duration: 100 * time.Millisecond},
			FailureLimit: 2,
			Metrics:      []v1alpha1.MetricReference{{TemplateRef: "error-rate"}},
		}
	}
	return ro
}

func step(weight int32, d time.Duration) v1alpha1.Step {
	return v1alpha1.Step{Weight: weight, Duration: metav1.Duration{Duration: d}}
}

func (f *fixture) get(t *testing.T, name string) *v1alpha1.ProgressiveRollout {
	t.Helper()
	var ro v1alpha1.ProgressiveRollout
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: f.ns, Name: name}, &ro); err != nil {
		t.Fatal(err)
	}
	return &ro
}

func (f *fixture) weights(t *testing.T) map[string]int32 {
	t.Helper()
	var route gwv1.HTTPRoute
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: f.ns, Name: "web"}, &route); err != nil {
		t.Fatal(err)
	}
	out := map[string]int32{}
	for _, b := range route.Spec.Rules[0].BackendRefs {
		out[string(b.Name)] = ptr.Deref(b.Weight, -1)
	}
	return out
}

func eventually(t *testing.T, what string, cond func() (bool, string)) {
	t.Helper()
	var last string
	err := wait.PollUntilContextTimeout(context.Background(), 50*time.Millisecond, waitTimeout, true, func(context.Context) (bool, error) {
		ok, why := cond()
		last = why
		return ok, nil
	})
	if err != nil {
		t.Fatalf("timed out waiting for %s (last state: %s)", what, last)
	}
}

func (f *fixture) waitPhase(t *testing.T, name string, phase v1alpha1.Phase) *v1alpha1.ProgressiveRollout {
	t.Helper()
	var ro *v1alpha1.ProgressiveRollout
	eventually(t, fmt.Sprintf("%s to reach %s", name, phase), func() (bool, string) {
		ro = f.get(t, name)
		return ro.Status.Phase == phase, fmt.Sprintf("phase=%q weight=%d message=%q", ro.Status.Phase, ro.Status.CanaryWeight, ro.Status.Message)
	})
	return ro
}

func (f *fixture) waitWeights(t *testing.T, blue, green int32) {
	t.Helper()
	eventually(t, fmt.Sprintf("route weights %d/%d", blue, green), func() (bool, string) {
		w := f.weights(t)
		return w[f.blue] == blue && w[f.green] == green, fmt.Sprint(w)
	})
}

func (f *fixture) eventReasons(t *testing.T) []string {
	t.Helper()
	var list eventsv1.EventList
	if err := k8s.List(context.Background(), &list, clientInNamespace(f.ns)); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range list.Items {
		out = append(out, e.Reason)
	}
	return out
}

func clientInNamespace(ns string) client.InNamespace { return client.InNamespace(ns) }
