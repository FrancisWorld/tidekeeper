package integration

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/yaml"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

func TestWebhookRejectsInvalidRollouts(t *testing.T) {
	f := newFixture(t, "admit")
	ro := f.rollout("bad", []v1alpha1.Step{step(50, 0), step(10, 0)}, false)
	err := k8s.Create(context.Background(), ro)
	if err == nil || !strings.Contains(err.Error(), "spec.steps[1].weight") {
		t.Fatalf("err = %v, want a rejection naming spec.steps[1].weight", err)
	}

	ro = f.rollout("bad-revision", []v1alpha1.Step{step(50, 0)}, false)
	ro.Spec.Revision = `v1"} or vector(1) #`
	if err := k8s.Create(context.Background(), ro); err == nil {
		t.Fatal("a revision that could break out of a PromQL label was accepted")
	}
}

func TestWebhookRejectsInvalidMetricTemplates(t *testing.T) {
	f := newFixture(t, "admittm")
	tm := &v1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: f.ns},
		Spec: v1alpha1.MetricTemplateSpec{
			Provider:         v1alpha1.MetricProvider{Prometheus: v1alpha1.PrometheusProvider{Address: "http://prom:9090"}},
			Query:            `up{svc="{{ .Typo }}"}`,
			SuccessCondition: v1alpha1.SuccessCondition{Operator: v1alpha1.OperatorLess, Threshold: resource.MustParse("1")},
		},
	}
	err := k8s.Create(context.Background(), tm)
	if err == nil || !strings.Contains(err.Error(), "spec.query") {
		t.Fatalf("err = %v, want a rejection naming spec.query", err)
	}
}

func TestRouteAndBackendsAreFrozenWhileInFlight(t *testing.T) {
	f := newFixture(t, "frozen")
	if err := k8s.Create(context.Background(), f.rollout("checkout", []v1alpha1.Step{step(30, time.Hour)}, false)); err != nil {
		t.Fatal(err)
	}
	f.waitPhase(t, "checkout", v1alpha1.PhaseProgressing)

	cur := f.get(t, "checkout")
	cur.Spec.Route.Name = "elsewhere"
	err := k8s.Update(context.Background(), cur)
	if err == nil || !strings.Contains(err.Error(), "cannot change while a rollout is in flight") {
		t.Fatalf("err = %v", err)
	}

	cur = f.get(t, "checkout")
	cur.Spec.Steps = []v1alpha1.Step{step(30, time.Hour), step(100, time.Hour)}
	if err := k8s.Update(context.Background(), cur); err == nil || !strings.Contains(err.Error(), "spec.steps") {
		t.Fatalf("extending the steps of an in-flight rollout: err = %v", err)
	}

	cur = f.get(t, "checkout")
	cur.Spec.Revision = "v3"
	cur.Spec.Route.Name = "elsewhere"
	if err := k8s.Update(context.Background(), cur); err != nil {
		t.Fatalf("a new revision must be allowed to re-target: %v", err)
	}
}

func TestSchemaDefaultsAndCEL(t *testing.T) {
	f := newFixture(t, "schema")
	// Typed Go structs always serialise Duration fields, so build the object
	// the way kubectl would send it: without the defaulted fields.
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "ProgressiveRollout",
		"metadata":   map[string]any{"name": "defaults", "namespace": f.ns},
		"spec": map[string]any{
			"revision": "v2",
			"paused":   true,
			"route":    map[string]any{"name": "web"},
			"backends": []any{
				map[string]any{"name": f.blue, "port": int64(80)},
				map[string]any{"name": f.green, "port": int64(80)},
			},
			"steps":    []any{map[string]any{"weight": int64(50)}},
			"analysis": map[string]any{"metrics": []any{map[string]any{"templateRef": "error-rate"}}},
		},
	}}
	if err := k8s.Create(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	got := f.get(t, "defaults")
	if got.Spec.Analysis.Interval.Duration != 30*time.Second || got.Spec.Analysis.FailureLimit != 3 {
		t.Errorf("analysis defaults = %+v", got.Spec.Analysis)
	}

	tm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "MetricTemplate",
		"metadata":   map[string]any{"name": "defaults", "namespace": f.ns},
		"spec": map[string]any{
			"provider":         map[string]any{"prometheus": map[string]any{"address": "http://prom:9090"}},
			"query":            "up",
			"successCondition": map[string]any{"operator": ">", "threshold": "0"},
		},
	}}
	if err := k8s.Create(context.Background(), tm); err != nil {
		t.Fatal(err)
	}
	var gotTm v1alpha1.MetricTemplate
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: f.ns, Name: "defaults"}, &gotTm); err != nil {
		t.Fatal(err)
	}
	if gotTm.Spec.Timeout.Duration != 10*time.Second || gotTm.Spec.NoData != v1alpha1.NoDataFail {
		t.Errorf("template defaults = %+v", gotTm.Spec)
	}

	dup := f.rollout("dup", []v1alpha1.Step{step(50, 0)}, false)
	dup.Spec.Backends[1].Name = dup.Spec.Backends[0].Name
	err := k8s.Create(context.Background(), dup)
	if err == nil || !strings.Contains(err.Error(), "must be different Services") {
		t.Fatalf("err = %v, want the CRD's CEL rule to reject identical backends", err)
	}
}

// TestSamplesAreAccepted applies config/samples through the real webhook and
// schema, so the documented example cannot rot.
func TestSamplesAreAccepted(t *testing.T) {
	f := newFixture(t, "samples")
	raw, err := os.ReadFile("../../config/samples/checkout.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := dec.Decode(&obj.Object); err != nil {
			break
		}
		if len(obj.Object) == 0 {
			continue
		}
		obj.SetNamespace(f.ns)
		if err := k8s.Create(context.Background(), obj); err != nil {
			t.Fatalf("sample %s %s rejected: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
}
