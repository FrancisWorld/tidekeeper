package integration

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

func (f *fixture) specCurrent(t *testing.T, name string) *metav1.Condition {
	t.Helper()
	for _, c := range f.get(t, name).Status.Conditions {
		if c.Type == v1alpha1.ConditionSpecCurrent {
			c := c
			return &c
		}
	}
	return nil
}

// These tests run in namespaces that skip admission, so edits the webhook
// would refuse reach the controller, as they would with the webhook disabled
// or with failurePolicy Ignore during an outage.

func TestShorteningTheStepsWithoutAdmissionNeverPromotes(t *testing.T) {
	f := newBypassedFixture(t, "shorten")
	f.template(t, v1alpha1.NoDataFail)
	ro := f.rollout("checkout", []v1alpha1.Step{step(20, 100*time.Millisecond), step(60, time.Hour)}, true)
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	eventually(t, "step 1 to be held", func() (bool, string) {
		cur := f.get(t, "checkout")
		return cur.Status.Phase == v1alpha1.PhaseProgressing && cur.Status.CurrentStep == 1, cur.Status.Message
	})
	f.waitWeights(t, 40, 60)

	// Same revision: one step left and no analysis. Followed literally, the
	// rollout is "past the end" and would be promoted unanalysed.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := f.get(t, "checkout")
		cur.Spec.Steps = cur.Spec.Steps[:1]
		cur.Spec.Analysis = nil
		return k8s.Update(context.Background(), cur)
	})
	if err != nil {
		t.Fatalf("the edit should have reached the API unchecked: %v", err)
	}

	eventually(t, "the controller to report the ignored change", func() (bool, string) {
		c := f.specCurrent(t, "checkout")
		return c != nil && c.Status == metav1.ConditionFalse, "SpecCurrent not False yet"
	})
	time.Sleep(time.Second) // give a wrong implementation time to promote
	got := f.get(t, "checkout")
	if got.Status.Phase != v1alpha1.PhaseProgressing || got.Status.CurrentStep != 1 {
		t.Fatalf("status = phase %s step %d, the rollout followed the edited spec", got.Status.Phase, got.Status.CurrentStep)
	}
	f.waitWeights(t, 40, 60)
	if len(got.Status.Plan.Steps) != 2 || got.Status.Plan.Analysis == nil {
		t.Fatalf("plan = %+v", got.Status.Plan)
	}
}

func TestRetargetingTheRouteWithoutAdmissionKeepsTheOriginalRouteDriven(t *testing.T) {
	f := newBypassedFixture(t, "retarget")
	ro := f.rollout("checkout", []v1alpha1.Step{step(30, time.Hour)}, false)
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	f.waitWeights(t, 70, 30)

	var orig gwv1.HTTPRoute
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: f.ns, Name: "web"}, &orig); err != nil {
		t.Fatal(err)
	}
	other := &gwv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere", Namespace: f.ns}, Spec: *orig.Spec.DeepCopy()}
	other.Spec.Rules[0].BackendRefs[0].Weight = nil
	if err := k8s.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := f.get(t, "checkout")
		cur.Spec.Route.Name = "elsewhere"
		return k8s.Update(context.Background(), cur)
	})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "SpecCurrent=False", func() (bool, string) {
		c := f.specCurrent(t, "checkout")
		return c != nil && c.Status == metav1.ConditionFalse, "not yet"
	})

	// Drift on the original route is still corrected; the new target is never touched.
	f.waitWeights(t, 70, 30)
	var untouched gwv1.HTTPRoute
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: f.ns, Name: "elsewhere"}, &untouched); err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(untouched.Spec, other.Spec) {
		t.Fatal("the route named by the unchecked edit was modified")
	}

	// Deleting restores the route that was driven, not the one the spec now names.
	if err := k8s.Delete(context.Background(), f.get(t, "checkout")); err != nil {
		t.Fatal(err)
	}
	f.waitWeights(t, 100, 0)
}
