// Package v1alpha1 contains the API types of the delivery.tidekeeper.dev group.
//
// +kubebuilder:object:generate=true
// +groupName=delivery.tidekeeper.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the group and version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "delivery.tidekeeper.dev", Version: "v1alpha1"}

	// SchemeBuilder collects the functions that add this package's types to a scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme registers the types of this package in a runtime.Scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&ProgressiveRollout{}, &ProgressiveRolloutList{},
		&MetricTemplate{}, &MetricTemplateList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
