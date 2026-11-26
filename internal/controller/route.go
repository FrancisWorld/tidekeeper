package controller

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

// errNoTargetRule means the HTTPRoute has no rule the rollout can manage.
var errNoTargetRule = errors.New("no HTTPRoute rule to manage")

// routeTarget describes the traffic split to enforce.
type routeTarget struct {
	Key          client.ObjectKey
	RuleName     *string
	Stable       v1alpha1.Backend
	Canary       v1alpha1.Backend
	CanaryWeight int32
}

// desiredRoute returns a copy of route with the target weights applied and
// whether anything changed. It never touches backendRefs it does not own, so
// mirrors, header-based splits and unrelated services survive.
func desiredRoute(route *gwv1.HTTPRoute, t routeTarget) (*gwv1.HTTPRoute, bool, error) {
	out := route.DeepCopy()
	targets, err := targetRules(out, t)
	if err != nil {
		return nil, false, err
	}
	changed := false
	for _, rule := range targets {
		changed = ensureBackend(rule, route.Namespace, t.Stable, 100-t.CanaryWeight) || changed
		changed = ensureBackend(rule, route.Namespace, t.Canary, t.CanaryWeight) || changed
	}
	return out, changed, nil
}

func targetRules(route *gwv1.HTTPRoute, t routeTarget) ([]*gwv1.HTTPRouteRule, error) {
	var targets []*gwv1.HTTPRouteRule
	for i := range route.Spec.Rules {
		rule := &route.Spec.Rules[i]
		switch {
		case t.RuleName != nil:
			if rule.Name != nil && string(*rule.Name) == *t.RuleName {
				targets = append(targets, rule)
			}
		case findBackend(rule, route.Namespace, t.Stable.Name) >= 0 || findBackend(rule, route.Namespace, t.Canary.Name) >= 0:
			targets = append(targets, rule)
		}
	}
	if len(targets) == 0 {
		if t.RuleName != nil {
			return nil, fmt.Errorf("%w: route %s has no rule named %q", errNoTargetRule, t.Key.Name, *t.RuleName)
		}
		return nil, fmt.Errorf("%w: no rule of route %s references %s or %s", errNoTargetRule, t.Key.Name, t.Stable.Name, t.Canary.Name)
	}
	return targets, nil
}

// findBackend returns the index of the Service backendRef called name, or -1.
func findBackend(rule *gwv1.HTTPRouteRule, routeNamespace, name string) int {
	for i, ref := range rule.BackendRefs {
		if string(ref.Name) != name {
			continue
		}
		if ref.Kind != nil && *ref.Kind != "Service" {
			continue
		}
		if ref.Group != nil && *ref.Group != "" {
			continue
		}
		if ref.Namespace != nil && string(*ref.Namespace) != routeNamespace {
			continue
		}
		return i
	}
	return -1
}

// ensureBackend makes the rule carry backend with the given weight and reports
// whether it had to change anything.
func ensureBackend(rule *gwv1.HTTPRouteRule, routeNamespace string, b v1alpha1.Backend, weight int32) bool {
	i := findBackend(rule, routeNamespace, b.Name)
	if i < 0 {
		rule.BackendRefs = append(rule.BackendRefs, gwv1.HTTPBackendRef{
			BackendRef: gwv1.BackendRef{
				BackendObjectReference: gwv1.BackendObjectReference{
					Name: gwv1.ObjectName(b.Name),
					Port: ptr.To(b.Port),
				},
				Weight: ptr.To(weight),
			},
		})
		return true
	}
	ref := &rule.BackendRefs[i]
	changed := false
	if ref.Weight == nil || *ref.Weight != weight {
		ref.Weight = ptr.To(weight)
		changed = true
	}
	if ref.Port == nil || *ref.Port != b.Port {
		ref.Port = ptr.To(b.Port)
		changed = true
	}
	return changed
}

// applyRoute enforces the target on the live route. The write is conditional
// on the resourceVersion that was read, so a concurrent edit by a human or
// another controller is never overwritten: on conflict the route is re-read
// from the API server and the change recomputed on top of it.
func (r *ProgressiveRolloutReconciler) applyRoute(ctx context.Context, t routeTarget) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var live gwv1.HTTPRoute
		if err := r.APIReader.Get(ctx, t.Key, &live); err != nil {
			return err
		}
		desired, changed, err := desiredRoute(&live, t)
		if err != nil || !changed {
			return err
		}
		err = r.Update(ctx, desired)
		if apierrors.IsConflict(err) {
			r.Metrics.RouteConflict()
		}
		return err
	})
}

// carriesCanaryTraffic reports whether any managed rule gives the canary a
// positive weight.
func carriesCanaryTraffic(route *gwv1.HTTPRoute, t routeTarget) bool {
	rules, err := targetRules(route.DeepCopy(), t)
	if err != nil {
		return false
	}
	for _, rule := range rules {
		if i := findBackend(rule, route.Namespace, t.Canary.Name); i >= 0 {
			if w := rule.BackendRefs[i].Weight; w != nil && *w > 0 {
				return true
			}
		}
	}
	return false
}
