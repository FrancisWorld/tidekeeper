package integration

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

func TestPromotionEndToEnd(t *testing.T) {
	f := newFixture(t, "promote")
	f.template(t, v1alpha1.NoDataFail)
	ro := f.rollout("checkout", []v1alpha1.Step{step(20, 300*time.Millisecond), step(60, 300*time.Millisecond)}, true)
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}

	got := f.waitPhase(t, "checkout", v1alpha1.PhaseSucceeded)
	if got.Status.StableService != f.green || got.Status.CanaryService != f.blue {
		t.Errorf("roles after promotion: stable=%s canary=%s", got.Status.StableService, got.Status.CanaryService)
	}
	f.waitWeights(t, 0, 100)
	if got.Status.Analysis == nil || len(got.Status.Analysis.Results) == 0 {
		t.Errorf("analysis results missing from status: %+v", got.Status.Analysis)
	}
	// The terminal outcome is recorded before the route is switched, so
	// RouteSynced may read False for an instant after the phase flips.
	eventually(t, "Ready and RouteSynced to be True", func() (bool, string) {
		var bad []string
		for _, c := range f.get(t, "checkout").Status.Conditions {
			if (c.Type == v1alpha1.ConditionReady || c.Type == v1alpha1.ConditionRouteSynced) && c.Status != metav1.ConditionTrue {
				bad = append(bad, c.Type+": "+c.Message)
			}
		}
		return len(bad) == 0, strings.Join(bad, "; ")
	})
	if len(got.Finalizers) != 1 || got.Finalizers[0] != v1alpha1.FinalizerName {
		t.Errorf("finalizers = %v", got.Finalizers)
	}
	eventually(t, "Promoted event", func() (bool, string) {
		r := f.eventReasons(t)
		return strings.Contains(strings.Join(r, ","), "Promoted"), strings.Join(r, ",")
	})

	// The next revision starts from the swapped roles: green stable, blue candidate.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := f.get(t, "checkout")
		cur.Spec.Revision = "v3"
		return k8s.Update(context.Background(), cur)
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "second promotion back to blue", func() (bool, string) {
		w := f.weights(t)
		ro := f.get(t, "checkout")
		return ro.Status.Revision == "v3" && ro.Status.Phase == v1alpha1.PhaseSucceeded && w[f.blue] == 100 && w[f.green] == 0, ""
	})
}

func TestUnhealthyCanaryIsRolledBack(t *testing.T) {
	f := newFixture(t, "rollback")
	f.template(t, v1alpha1.NoDataFail)
	provider.set(f.green, 0.5) // 50% errors on the candidate, threshold is 10%
	ro := f.rollout("checkout", []v1alpha1.Step{step(25, time.Minute)}, true)
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}

	got := f.waitPhase(t, "checkout", v1alpha1.PhaseRolledBack)
	f.waitWeights(t, 100, 0)
	if got.Status.StableService != f.blue {
		t.Errorf("stable = %s after a rollback", got.Status.StableService)
	}
	if !strings.Contains(got.Status.Message, "error-rate") {
		t.Errorf("message %q does not name the failing metric", got.Status.Message)
	}
	if got.Status.Analysis == nil || got.Status.Analysis.ConsecutiveFailures < 2 {
		t.Errorf("analysis = %+v", got.Status.Analysis)
	}
}

func TestDriftOnTheRouteIsRevertedAndConcurrentWritersAreNotClobbered(t *testing.T) {
	f := newFixture(t, "drift")
	ro := f.rollout("checkout", []v1alpha1.Step{step(30, time.Hour)}, false)
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	f.waitWeights(t, 70, 30)

	routeKey := types.NamespacedName{Namespace: f.ns, Name: "web"}
	mutate := func(fn func(*gwv1.HTTPRoute)) error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var r gwv1.HTTPRoute
			if err := k8s.Get(context.Background(), routeKey, &r); err != nil {
				return err
			}
			fn(&r)
			return k8s.Update(context.Background(), &r)
		})
	}

	// 1. A human sends everything to the candidate; the controller restores the plan.
	if err := mutate(func(r *gwv1.HTTPRoute) {
		for i := range r.Spec.Rules[0].BackendRefs {
			r.Spec.Rules[0].BackendRefs[i].Weight = ptr.To(int32(0))
		}
		r.Spec.Rules[0].BackendRefs[1].Weight = ptr.To(int32(100))
	}); err != nil {
		t.Fatal(err)
	}
	f.waitWeights(t, 70, 30)

	// 2. Another writer hammers the same object while the controller keeps
	// correcting weights. The controller's writes are conditional on the
	// resourceVersion, so none of the external annotation updates may be lost.
	const writes = 40
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= writes; i++ {
			_ = mutate(func(r *gwv1.HTTPRoute) {
				if r.Annotations == nil {
					r.Annotations = map[string]string{}
				}
				r.Annotations["test/counter"] = time.Duration(i).String()
				if i%3 == 0 { // keep provoking drift as well
					r.Spec.Rules[0].BackendRefs[0].Weight = ptr.To(int32(1))
				}
			})
		}
	}()
	wg.Wait()

	f.waitWeights(t, 70, 30)
	var final gwv1.HTTPRoute
	if err := k8s.Get(context.Background(), routeKey, &final); err != nil {
		t.Fatal(err)
	}
	if want := time.Duration(writes).String(); final.Annotations["test/counter"] != want {
		t.Fatalf("external writer's last update was lost: counter=%q, want %q", final.Annotations["test/counter"], want)
	}
}

func TestApprovalGatePausesUntilApproved(t *testing.T) {
	f := newFixture(t, "gate")
	gated := step(20, 100*time.Millisecond)
	gated.RequireApproval = true
	ro := f.rollout("checkout", []v1alpha1.Step{gated, step(60, 100*time.Millisecond)}, false)
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}

	got := f.waitPhase(t, "checkout", v1alpha1.PhasePaused)
	if got.Status.PauseReason != v1alpha1.PauseAwaitingApproval {
		t.Fatalf("pause reason = %s", got.Status.PauseReason)
	}
	f.waitWeights(t, 80, 20)
	time.Sleep(500 * time.Millisecond)
	if f.get(t, "checkout").Status.Phase != v1alpha1.PhasePaused {
		t.Fatal("rollout left the gate without approval")
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := f.get(t, "checkout")
		cur.Annotations = map[string]string{v1alpha1.ApprovalAnnotation: "0"}
		return k8s.Update(context.Background(), cur)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.waitPhase(t, "checkout", v1alpha1.PhaseSucceeded)
	f.waitWeights(t, 0, 100)
}

func TestManualPause(t *testing.T) {
	f := newFixture(t, "pause")
	ro := f.rollout("checkout", []v1alpha1.Step{step(30, time.Hour)}, false)
	ro.Spec.Paused = true
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	got := f.waitPhase(t, "checkout", v1alpha1.PhasePaused)
	if got.Status.CurrentStep != -1 || got.Status.CanaryWeight != 0 {
		t.Fatalf("a rollout created paused must hold at 0%%: %+v", got.Status)
	}
	f.waitWeights(t, 100, 0)

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := f.get(t, "checkout")
		cur.Spec.Paused = false
		return k8s.Update(context.Background(), cur)
	}); err != nil {
		t.Fatal(err)
	}
	f.waitPhase(t, "checkout", v1alpha1.PhaseProgressing)
	f.waitWeights(t, 70, 30)
}

func TestDeletingARolloutRestoresTheRoute(t *testing.T) {
	f := newFixture(t, "delete")
	ro := f.rollout("checkout", []v1alpha1.Step{step(40, time.Hour)}, false)
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	f.waitWeights(t, 60, 40)

	if err := k8s.Delete(context.Background(), f.get(t, "checkout")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the rollout to be gone", func() (bool, string) {
		var cur v1alpha1.ProgressiveRollout
		err := k8s.Get(context.Background(), types.NamespacedName{Namespace: f.ns, Name: "checkout"}, &cur)
		return isNotFound(err), "finalizers still present"
	})
	f.waitWeights(t, 100, 0)
}

func TestMissingRouteIsReportedThenPickedUp(t *testing.T) {
	f := newFixture(t, "lateroute")
	ro := f.rollout("checkout", []v1alpha1.Step{step(30, time.Hour)}, false)
	ro.Spec.Route.Name = "late"
	if err := k8s.Create(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	eventually(t, "RouteNotFound", func() (bool, string) {
		for _, c := range f.get(t, "checkout").Status.Conditions {
			if c.Type == v1alpha1.ConditionReady {
				return c.Status == metav1.ConditionFalse && c.Reason == "RouteNotFound", c.Reason
			}
		}
		return false, "no Ready condition"
	})

	var existing gwv1.HTTPRoute
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: f.ns, Name: "web"}, &existing); err != nil {
		t.Fatal(err)
	}
	late := &gwv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "late", Namespace: f.ns}, Spec: existing.Spec}
	if err := k8s.Create(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	// The HTTPRoute watch must wake the rollout up without any requeue timer.
	f.waitPhase(t, "checkout", v1alpha1.PhaseProgressing)
}
