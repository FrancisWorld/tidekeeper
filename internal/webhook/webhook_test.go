package webhook

import (
	"context"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

func rollout() *v1alpha1.ProgressiveRollout {
	return &v1alpha1.ProgressiveRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout"},
		Spec: v1alpha1.ProgressiveRolloutSpec{
			Revision: "v2",
			Route:    v1alpha1.RouteReference{Name: "web"},
			Backends: []v1alpha1.Backend{{Name: "blue", Port: 80}, {Name: "green", Port: 80}},
			Steps:    []v1alpha1.Step{{Weight: 10}, {Weight: 100}},
		},
	}
}

func TestRolloutValidator(t *testing.T) {
	ctx := context.Background()
	v := RolloutValidator{}

	if _, err := v.ValidateCreate(ctx, rollout()); err != nil {
		t.Fatalf("valid object rejected: %v", err)
	}
	bad := rollout()
	bad.Spec.Steps = []v1alpha1.Step{{Weight: 50}, {Weight: 10}}
	_, err := v.ValidateCreate(ctx, bad)
	if !apierrors.IsInvalid(err) {
		t.Fatalf("err = %v, want an Invalid status error", err)
	}

	old := rollout()
	old.Status.Phase = v1alpha1.PhaseProgressing
	moved := old.DeepCopy()
	moved.Spec.Route.Name = "other"
	if _, err := v.ValidateUpdate(ctx, old, moved); !apierrors.IsInvalid(err) {
		t.Fatalf("route change mid-flight: err = %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, old, old.DeepCopy()); err != nil {
		t.Fatalf("no-op update rejected: %v", err)
	}
	if _, err := v.ValidateDelete(ctx, old); err != nil {
		t.Fatalf("delete rejected: %v", err)
	}
}

func TestMetricTemplateValidator(t *testing.T) {
	ctx := context.Background()
	v := MetricTemplateValidator{}
	good := &v1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "m"},
		Spec: v1alpha1.MetricTemplateSpec{
			Provider:         v1alpha1.MetricProvider{Prometheus: v1alpha1.PrometheusProvider{Address: "http://prom:9090"}},
			Query:            `up{svc="{{ .Canary }}"}`,
			SuccessCondition: v1alpha1.SuccessCondition{Operator: v1alpha1.OperatorGreater, Threshold: resource.MustParse("0")},
			Timeout:          metav1.Duration{Duration: time.Second},
			NoData:           v1alpha1.NoDataFail,
		},
	}
	if _, err := v.ValidateCreate(ctx, good); err != nil {
		t.Fatalf("valid template rejected: %v", err)
	}
	bad := good.DeepCopy()
	bad.Spec.Query = `{{ .Nope }}`
	if _, err := v.ValidateCreate(ctx, bad); !apierrors.IsInvalid(err) {
		t.Fatalf("create: err = %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, good, bad); !apierrors.IsInvalid(err) {
		t.Fatalf("update: err = %v", err)
	}
	if _, err := v.ValidateDelete(ctx, good); err != nil {
		t.Fatal(err)
	}
}
