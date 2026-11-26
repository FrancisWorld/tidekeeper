// Package webhook registers the validating admission webhooks.
package webhook

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/validation"
)

// +kubebuilder:webhook:path=/validate-delivery-tidekeeper-dev-v1alpha1-progressiverollout,mutating=false,failurePolicy=fail,sideEffects=None,groups=delivery.tidekeeper.dev,resources=progressiverollouts,verbs=create;update,versions=v1alpha1,name=vprogressiverollout.delivery.tidekeeper.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-delivery-tidekeeper-dev-v1alpha1-metrictemplate,mutating=false,failurePolicy=fail,sideEffects=None,groups=delivery.tidekeeper.dev,resources=metrictemplates,verbs=create;update,versions=v1alpha1,name=vmetrictemplate.delivery.tidekeeper.dev,admissionReviewVersions=v1

// SetupWithManager registers both validators with the manager's webhook server.
func SetupWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha1.ProgressiveRollout{}).
		WithValidator(RolloutValidator{}).Complete(); err != nil {
		return err
	}
	return ctrl.NewWebhookManagedBy(mgr, &v1alpha1.MetricTemplate{}).
		WithValidator(MetricTemplateValidator{}).Complete()
}

func invalid(kind, name string, errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(v1alpha1.GroupVersion.WithKind(kind).GroupKind(), name, errs)
}

// RolloutValidator validates ProgressiveRollout objects.
type RolloutValidator struct{}

var _ admission.Validator[*v1alpha1.ProgressiveRollout] = RolloutValidator{}

// ValidateCreate implements admission.Validator.
func (RolloutValidator) ValidateCreate(_ context.Context, obj *v1alpha1.ProgressiveRollout) (admission.Warnings, error) {
	return nil, invalid("ProgressiveRollout", obj.Name, validation.ValidateRollout(obj))
}

// ValidateUpdate implements admission.Validator.
func (RolloutValidator) ValidateUpdate(_ context.Context, oldObj, newObj *v1alpha1.ProgressiveRollout) (admission.Warnings, error) {
	return nil, invalid("ProgressiveRollout", newObj.Name, validation.ValidateRolloutUpdate(oldObj, newObj))
}

// ValidateDelete implements admission.Validator. Deletion is always allowed:
// the finalizer restores the route.
func (RolloutValidator) ValidateDelete(context.Context, *v1alpha1.ProgressiveRollout) (admission.Warnings, error) {
	return nil, nil
}

// MetricTemplateValidator validates MetricTemplate objects.
type MetricTemplateValidator struct{}

var _ admission.Validator[*v1alpha1.MetricTemplate] = MetricTemplateValidator{}

// ValidateCreate implements admission.Validator.
func (MetricTemplateValidator) ValidateCreate(_ context.Context, obj *v1alpha1.MetricTemplate) (admission.Warnings, error) {
	return nil, invalid("MetricTemplate", obj.Name, validation.ValidateMetricTemplate(obj))
}

// ValidateUpdate implements admission.Validator.
func (MetricTemplateValidator) ValidateUpdate(_ context.Context, _, newObj *v1alpha1.MetricTemplate) (admission.Warnings, error) {
	return nil, invalid("MetricTemplate", newObj.Name, validation.ValidateMetricTemplate(newObj))
}

// ValidateDelete implements admission.Validator.
func (MetricTemplateValidator) ValidateDelete(context.Context, *v1alpha1.MetricTemplate) (admission.Warnings, error) {
	return nil, nil
}
