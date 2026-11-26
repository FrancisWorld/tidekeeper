package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
)

// routeNameIndex indexes rollouts by the HTTPRoute they manage.
const routeNameIndex = "spec.route.name"

// SetupWithManager registers the controller. Besides the rollouts themselves
// it watches HTTPRoutes, so a weight edited behind the controller's back is
// reverted as soon as the edit is observed.
func (r *ProgressiveRolloutReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrentReconciles int) error {
	err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.ProgressiveRollout{}, routeNameIndex,
		func(o client.Object) []string {
			return []string{o.(*v1alpha1.ProgressiveRollout).Spec.Route.Name}
		})
	if err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("progressiverollout").
		For(&v1alpha1.ProgressiveRollout{}).
		Watches(&gwv1.HTTPRoute{},
			handler.EnqueueRequestsFromMapFunc(r.rolloutsForRoute),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Complete(r)
}

func (r *ProgressiveRolloutReconciler) rolloutsForRoute(ctx context.Context, obj client.Object) []reconcile.Request {
	var list v1alpha1.ProgressiveRolloutList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{routeNameIndex: obj.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "list rollouts for route", "route", obj.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].Namespace, Name: list.Items[i].Name,
		}})
	}
	return reqs
}
