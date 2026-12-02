package controller

import (
	"context"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
)

// ServiceReconciler implements the foip.noshoes.xyz/netcup loadBalancerClass:
// it publishes the bound FailoverAddress in Service.status.loadBalancer.
type ServiceReconciler struct {
	client.Client
	Recorder events.EventRecorder
}

func isOurs(o client.Object) bool {
	s, ok := o.(*corev1.Service)
	return ok && s.Spec.Type == corev1.ServiceTypeLoadBalancer && s.Spec.LoadBalancerClass != nil &&
		*s.Spec.LoadBalancerClass == foipv2.LoadBalancerClass
}

// Reconcile implements reconcile.Reconciler.
func (r *ServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var svc corev1.Service
	if err := r.Get(ctx, req.NamespacedName, &svc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !isOurs(&svc) || svc.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	var list foipv2.FailoverAddressList
	if err := r.List(ctx, &list); err != nil {
		return ctrl.Result{}, err
	}
	var bound *foipv2.FailoverAddress
	for i := range list.Items {
		if fa := &list.Items[i]; fa.DeletionTimestamp == nil && BindsTo(&svc, fa) {
			bound = fa
			break
		}
	}
	want := corev1.LoadBalancerStatus{}
	if bound != nil {
		if ip, err := netip.ParseAddr(bound.Spec.Address); err == nil {
			mode := corev1.LoadBalancerIPModeVIP
			want.Ingress = []corev1.LoadBalancerIngress{{IP: ip.String(), IPMode: &mode}}
		}
	} else if r.Recorder != nil {
		r.Recorder.Eventf(&svc, nil, corev1.EventTypeWarning, "NoFailoverAddress", eventAction,
			"No FailoverAddress matches: set the %s annotation or spec.loadBalancerIP", foipv2.AddressAnnotation)
	}
	if equality.Semantic.DeepEqual(svc.Status.LoadBalancer, want) {
		return ctrl.Result{}, nil
	}
	svc.Status.LoadBalancer = want
	return ctrl.Result{}, r.Status().Update(ctx, &svc)
}

// SetupWithManager registers the controller.
func (r *ServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Service{}, builder.WithPredicates(predicate.NewPredicateFuncs(isOurs))).
		Watches(&foipv2.FailoverAddress{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
			var svcs corev1.ServiceList
			if err := r.List(ctx, &svcs); err != nil {
				return nil
			}
			var out []reconcile.Request
			for i := range svcs.Items {
				if isOurs(&svcs.Items[i]) {
					out = append(out, reconcile.Request{Namespace: svcs.Items[i].Namespace, Name: svcs.Items[i].Name})
				}
			}
			return out
		}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("loadbalancer").
		Complete(r)
}
