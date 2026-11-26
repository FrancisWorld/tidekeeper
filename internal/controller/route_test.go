package controller

import (
	"testing"

	"k8s.io/utils/ptr"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

func TestDesiredRouteOnlyMatchesPlainServicesOfTheSameNamespace(t *testing.T) {
	foreign := backendRef("checkout-blue", 7)
	foreign.Namespace = ptr.To(gwv1.Namespace("other"))
	notAService := backendRef("checkout-blue", 8)
	notAService.Kind = ptr.To(gwv1.Kind("ServiceImport"))
	otherGroup := backendRef("checkout-blue", 9)
	otherGroup.Group = ptr.To(gwv1.Group("example.test"))
	sameNamespace := backendRef("checkout-blue", 100)
	sameNamespace.Namespace = ptr.To(gwv1.Namespace(ns))
	sameNamespace.Kind = ptr.To(gwv1.Kind("Service"))

	route := newRoute()
	route.Spec.Rules[0].BackendRefs = []gwv1.HTTPBackendRef{foreign, notAService, otherGroup, sameNamespace}

	out, changed, err := desiredRoute(route, routeTarget{
		Key:      keyOf(route),
		RuleName: ptr.To("main"),
		Stable:   v1alpha1.Backend{Name: "checkout-blue", Port: 80},
		Canary:   v1alpha1.Backend{Name: "checkout-green", Port: 80},

		CanaryWeight: 25,
	})
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	refs := out.Spec.Rules[0].BackendRefs
	if len(refs) != 5 {
		t.Fatalf("got %d backendRefs, want the 4 originals plus the canary: %+v", len(refs), refs)
	}
	for i, wantWeight := range []int32{7, 8, 9, 75} {
		if got := *refs[i].Weight; got != wantWeight {
			t.Errorf("backendRef %d weight = %d, want %d", i, got, wantWeight)
		}
	}
	if *refs[4].Weight != 25 || string(refs[4].Name) != "checkout-green" || *refs[4].Port != 80 {
		t.Errorf("canary backendRef = %+v", refs[4])
	}
	if route.Spec.Rules[0].BackendRefs[3].Weight == nil || *route.Spec.Rules[0].BackendRefs[3].Weight != 100 {
		t.Error("desiredRoute mutated its input")
	}
}

func TestDesiredRouteReportsNoChangeWhenInSync(t *testing.T) {
	route := newRoute()
	target := routeTarget{
		Key:          keyOf(route),
		RuleName:     ptr.To("main"),
		Stable:       v1alpha1.Backend{Name: "checkout-blue", Port: 80},
		Canary:       v1alpha1.Backend{Name: "checkout-green", Port: 80},
		CanaryWeight: 10,
	}
	first, changed, err := desiredRoute(route, target)
	if err != nil || !changed {
		t.Fatalf("first pass: changed=%v err=%v", changed, err)
	}
	if _, changed, err := desiredRoute(first, target); err != nil || changed {
		t.Fatalf("second pass: changed=%v err=%v, want a no-op", changed, err)
	}

	first.Spec.Rules[0].BackendRefs[0].Port = ptr.To(gwv1.PortNumber(9999))
	if _, changed, _ := desiredRoute(first, target); !changed {
		t.Fatal("a wrong port must be corrected")
	}
}

func TestDesiredRouteFailsWithoutATargetRule(t *testing.T) {
	route := newRoute()
	_, _, err := desiredRoute(route, routeTarget{
		Key:    keyOf(route),
		Stable: v1alpha1.Backend{Name: "nobody", Port: 80},
		Canary: v1alpha1.Backend{Name: "nobody-else", Port: 80},
	})
	if err == nil {
		t.Fatal("expected errNoTargetRule")
	}
}
