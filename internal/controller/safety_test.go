package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

// advanceToLastHold drives a two-step rollout until the next reconcile will
// promote it (the second hold has elapsed).
func advanceToLastHold(h *harness) {
	h.step() // enter step 0
	h.step() // enter step 1
}

func TestPromotionIsRecordedBeforeTheRouteIsSwitched(t *testing.T) {
	var failStatus atomic.Bool
	h := newHarness(t, newRollout(), harnessOpts{interceptors: interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if failStatus.Load() {
				return errors.New("apiserver unavailable")
			}
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
	}})
	advanceToLastHold(h)
	wantWeights(t, h, 50, 50)

	failStatus.Store(true)
	if _, err := h.reconcile(); err == nil {
		t.Fatal("expected the status failure to surface")
	}
	// The intent could not be stored, so the live route must not have moved:
	// otherwise status and route would disagree about which backend is live.
	wantWeights(t, h, 50, 50)
	if h.rollout().Status.StableService != "checkout-blue" {
		t.Fatal("roles changed without being persisted")
	}

	failStatus.Store(false)
	h.mustReconcile()
	wantWeights(t, h, 0, 100)
	if st := h.rollout().Status; st.Phase != v1alpha1.PhaseSucceeded || st.StableService != "checkout-green" {
		t.Fatalf("status after replay = %+v", st)
	}
}

func TestPendingPromotionIsFinishedBeforeANewRevisionStarts(t *testing.T) {
	var failRoute atomic.Bool
	var mu sync.Mutex
	var writes [][2]int32 // blue, green weights of every route write, in order
	h := newHarness(t, newRollout(), harnessOpts{interceptors: interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if route, ok := obj.(*gwv1.HTTPRoute); ok {
				if failRoute.Load() {
					return errors.New("gateway admission webhook unavailable")
				}
				mu.Lock()
				var w [2]int32
				for _, b := range route.Spec.Rules[0].BackendRefs {
					switch b.Name {
					case "checkout-blue":
						w[0] = *b.Weight
					case "checkout-green":
						w[1] = *b.Weight
					}
				}
				writes = append(writes, w)
				mu.Unlock()
			}
			return c.Update(ctx, obj, opts...)
		},
	}})
	advanceToLastHold(h)

	// The promotion is recorded, but the route write fails.
	failRoute.Store(true)
	if _, err := h.reconcile(); err == nil {
		t.Fatal("expected the route failure to surface")
	}
	st := h.rollout().Status
	if st.Phase != v1alpha1.PhaseSucceeded || st.StableService != "checkout-green" {
		t.Fatalf("the promotion intent was not persisted: %+v", st)
	}
	if c := h.condition(v1alpha1.ConditionRouteSynced); c == nil || c.Status != "False" {
		t.Fatalf("RouteSynced = %+v, want False while the route lags", c)
	}
	wantWeights(t, h, 50, 50)

	// A new revision arrives before the replay. While the route cannot be
	// written, it must not start.
	h.update(func(r *v1alpha1.ProgressiveRollout) { r.Spec.Revision = "v3" })
	mu.Lock()
	writes = nil
	mu.Unlock()
	if _, err := h.reconcile(); err == nil {
		t.Fatal("expected the route failure to surface")
	}
	if got := h.rollout().Status.Revision; got != "v2" {
		t.Fatalf("revision %s started on top of an unfinished promotion", got)
	}

	// Once the route is writable, the promotion completes first, and only then
	// does the new rollout shift traffic away from the (now stable) green.
	failRoute.Store(false)
	h.mustReconcile()
	mu.Lock()
	defer mu.Unlock()
	if len(writes) < 2 || writes[0] != [2]int32{0, 100} {
		t.Fatalf("route writes = %v, want the pending promotion (blue=0 green=100) first", writes)
	}
	wantWeights(t, h, 10, 90)
	if st := h.rollout().Status; st.Revision != "v3" || st.StableService != "checkout-green" || st.CanaryService != "checkout-blue" {
		t.Fatalf("status = %+v", st)
	}
}

func TestDeletionRestoresARouteTouchedBeforeTheFirstStatusWrite(t *testing.T) {
	var failStatus atomic.Bool
	failStatus.Store(true)
	h := newHarness(t, newRollout(), harnessOpts{interceptors: interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if failStatus.Load() {
				return errors.New("apiserver unavailable")
			}
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
	}})
	if _, err := h.reconcile(); err == nil {
		t.Fatal("expected the status failure to surface")
	}
	wantWeights(t, h, 90, 10) // the route moved, the status never recorded it
	if h.rollout().Status.StableService != "" {
		t.Fatal("test precondition: status must still be empty")
	}

	if err := h.c.Delete(context.Background(), h.rollout()); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile()
	wantWeights(t, h, 100, 0)
	if err := h.c.Get(context.Background(), h.key, &v1alpha1.ProgressiveRollout{}); err == nil {
		t.Fatal("finalizer was not removed after the cleanup")
	}
}

func TestSpecEditedInFlightDoesNotChangeTheRunningPlan(t *testing.T) {
	ro := newRollout()
	withAnalysis(ro)
	h := newHarness(t, ro, harnessOpts{})
	if err := h.c.Create(context.Background(), newTemplate()); err != nil {
		t.Fatal(err)
	}
	h.step() // step 0 of 2, analysis configured
	h.drainEvents()

	// Same revision, webhook bypassed: shorten the plan to one step and drop
	// the analysis, the combination that used to end in an unanalysed promotion.
	h.update(func(r *v1alpha1.ProgressiveRollout) {
		r.Spec.Steps = r.Spec.Steps[:1]
		r.Spec.Analysis = nil
	})
	h.clk.Step(2 * time.Minute)
	h.mustReconcile()
	st := h.rollout().Status
	if st.Phase != v1alpha1.PhaseProgressing || st.CurrentStep != 1 {
		t.Fatalf("the rollout followed the edited spec: %+v", st)
	}
	if len(st.Plan.Steps) != 2 || st.Plan.Analysis == nil {
		t.Fatalf("plan snapshot changed: %+v", st.Plan)
	}
	if h.eval.calls == 0 {
		t.Error("analysis stopped running after being removed from the spec")
	}
	c := h.condition(v1alpha1.ConditionSpecCurrent)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "ChangeIgnored" {
		t.Fatalf("SpecCurrent = %+v", c)
	}
	h.mustReconcile()
	if n := strings.Count(strings.Join(h.drainEvents(), "|"), "SpecChangeIgnored"); n != 1 {
		t.Errorf("SpecChangeIgnored emitted %d times, want once", n)
	}

	// Superseding the revision is how a new plan takes effect.
	h.update(func(r *v1alpha1.ProgressiveRollout) { r.Spec.Revision = "v3" })
	h.mustReconcile()
	st = h.rollout().Status
	if len(st.Plan.Steps) != 1 || st.Plan.Analysis != nil || st.Revision != "v3" {
		t.Fatalf("new revision did not adopt the new plan: %+v", st.Plan)
	}
	if c := h.condition(v1alpha1.ConditionSpecCurrent); c.Status != metav1.ConditionTrue {
		t.Fatalf("SpecCurrent = %+v", c)
	}
}

func TestRouteEditedInFlightKeepsDrivingTheOriginalRoute(t *testing.T) {
	other := newRoute()
	other.Name = "elsewhere"
	h := newHarness(t, newRollout(), harnessOpts{objects: []client.Object{other}})
	h.mustReconcile()
	wantWeights(t, h, 90, 10)

	h.update(func(r *v1alpha1.ProgressiveRollout) {
		r.Spec.Route.Name = "elsewhere"
		r.Spec.Backends[1].Name = "checkout-purple"
	})
	h.clk.Step(2 * time.Minute)
	h.mustReconcile()

	wantWeights(t, h, 50, 50) // the original route keeps following the plan
	var untouched gwv1.HTTPRoute
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "elsewhere"}, &untouched); err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(untouched.Spec, other.Spec) {
		t.Fatal("the route named by the edited spec was modified")
	}
	if c := h.condition(v1alpha1.ConditionSpecCurrent); c.Status != metav1.ConditionFalse {
		t.Fatalf("SpecCurrent = %+v", c)
	}

	// Deleting restores the route that was actually driven.
	if err := h.c.Delete(context.Background(), h.rollout()); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile()
	wantWeights(t, h, 100, 0)
}

func TestACorruptedStepIndexHoldsInsteadOfPromoting(t *testing.T) {
	h := newHarness(t, newRollout(), harnessOpts{})
	h.step()
	ro := h.rollout()
	ro.Status.CurrentStep = 7
	if err := h.c.Status().Update(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	h.clk.Step(time.Hour)
	h.mustReconcile()
	st := h.rollout().Status
	if st.Phase != v1alpha1.PhaseProgressing || st.CurrentStep != 7 || !strings.Contains(st.Message, "outside the plan") {
		t.Fatalf("status = %+v", st)
	}
	wantWeights(t, h, 50, 50)
	if !hasEvent(h.drainEvents(), "InvalidStepIndex") {
		t.Error("no warning event")
	}
}
