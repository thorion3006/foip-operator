package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
	"github.com/thorion3006/foip-operator/internal/engine"
	"github.com/thorion3006/foip-operator/internal/health"
	"github.com/thorion3006/foip-operator/internal/metrics"
	"github.com/thorion3006/foip-operator/internal/provider"
)

const (
	eventAction = "Reconcile"
	// releaseTimeout bounds how long deletion waits for agents to drop the address.
	releaseTimeout = 5 * time.Minute
)

// ProviderSource returns the provider for a credentials Secret.
type ProviderSource interface {
	For(ctx context.Context, secretName string) (provider.Provider, error)
}

// FailoverAddressReconciler decides and executes ownership of failover addresses.
type FailoverAddressReconciler struct {
	client.Client
	Recorder  events.EventRecorder
	Providers ProviderSource
	Tracker   *health.Tracker
	// Trigger delivers reconcile requests from the HealthLoop.
	Trigger <-chan event.GenericEvent
	Now     func() time.Time
}

// +kubebuilder:rbac:groups=foip.noshoes.xyz,resources=failoveraddresses,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=foip.noshoes.xyz,resources=failoveraddresses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=foip.noshoes.xyz,resources=failoveraddresses/finalizers,verbs=update
// +kubebuilder:rbac:groups=foip.noshoes.xyz,resources=failovernodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups="",namespace=foip-system,resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

func (r *FailoverAddressReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102T150405") + "-" + hex.EncodeToString(b)
}

func (r *FailoverAddressReconciler) event(fa *foipv2.FailoverAddress, warning bool, reason, msg string) {
	if r.Recorder == nil {
		return
	}
	typ := corev1.EventTypeNormal
	if warning {
		typ = corev1.EventTypeWarning
	}
	r.Recorder.Eventf(fa, nil, typ, reason, eventAction, "%s", msg)
}

// Reconcile implements reconcile.Reconciler.
func (r *FailoverAddressReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	var fa foipv2.FailoverAddress
	if err := r.Get(ctx, req.NamespacedName, &fa); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.Forget(req.Name)
			r.Tracker.Forget(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fa.DeletionTimestamp != nil {
		return r.finalize(ctx, &fa)
	}
	if controllerutil.AddFinalizer(&fa, foipv2.Finalizer) {
		if err := r.Update(ctx, &fa); err != nil {
			return ctrl.Result{}, err
		}
	}
	now := r.now()
	addr, err := netip.ParseAddr(fa.Spec.Address)
	if err != nil {
		return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("spec.address: %w", err))
	}
	v, err := observe(ctx, r.Client, &fa, now)
	if err != nil {
		return ctrl.Result{}, err
	}

	st := fa.Status.DeepCopy()
	prov, provErr := r.Providers.For(ctx, fa.Spec.Provider.Netcup.CredentialsSecret)
	known, serverID, taskFailed := r.syncProvider(ctx, &fa, st, prov, provErr, addr, v, now)

	in := engine.Input{
		Now: now, Spec: fa.Spec, Status: *st,
		ProviderKnown: known, ProviderServerID: serverID, TaskFailed: taskFailed,
		RequireEndpoints: len(v.Services) > 0, NewID: newID,
	}
	for _, nv := range v.Nodes {
		verdict, _ := r.Tracker.NodeVerdict(fa.Name, nv.Node.Name)
		in.Candidates = append(in.Candidates, engine.Candidate{
			Name: nv.Node.Name, ServerID: nv.ServerID, Verdict: verdict,
			LocalEndpoints: nv.TotalEndpoints(), Holding: nv.Holding, AgentReady: nv.AgentReady,
			SkippedUntil: r.Tracker.SkippedUntil(fa.Name, nv.Node.Name),
		})
	}
	if t := st.Transition; t != nil && t.RoutedAt != nil {
		// Status times have second precision: only count rounds that started at
		// least a second after the provider confirmed the new route.
		in.TrafficOK, _ = r.Tracker.TrafficOKSince(fa.Name, t.RoutedAt.Add(time.Second))
	} else {
		in.TrafficOK, _ = r.Tracker.TrafficOK(fa.Name)
	}
	d := engine.Decide(in)

	for _, s := range d.Skips {
		r.Tracker.Skip(fa.Name, s.Node, s.Until)
	}
	if d.RouteTo != 0 {
		r.Tracker.ResetTraffic(fa.Name)
	}
	next := d.Status
	r.fillStatus(&fa, &next, v, now)

	if !equality.Semantic.DeepEqual(fa.Status, next) {
		fa.Status = next
		if err := r.Status().Update(ctx, &fa); err != nil {
			// A conflict means someone else changed the object: no provider call on stale data.
			return ctrl.Result{}, err
		}
	}
	for _, e := range d.Events {
		r.event(&fa, e.Warning, e.Reason, e.Message)
		log.Info("Event", "reason", e.Reason, "message", e.Message)
	}
	if d.Blocked != "" {
		metrics.FailoverBlocked.WithLabelValues(fa.Name, d.Blocked).Inc()
	}
	if d.RouteTo != 0 {
		if err := r.route(ctx, &fa, prov, addr, d.RouteTo, now); err != nil {
			return ctrl.Result{}, err
		}
	}
	r.recordMetrics(&fa, v, now)

	requeue := time.Duration(max(fa.Spec.Provider.SyncSeconds, 10)) * time.Second
	if d.RequeueAfter > 0 && d.RequeueAfter < requeue {
		requeue = d.RequeueAfter
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// syncProvider reads the provider when needed and returns what is known about the route.
func (r *FailoverAddressReconciler) syncProvider(ctx context.Context, fa *foipv2.FailoverAddress, st *foipv2.FailoverAddressStatus,
	prov provider.Provider, provErr error, addr netip.Addr, v *view, now time.Time) (known bool, serverID int64, taskFailed bool) {
	if provErr != nil {
		engine.SetCondition(&st.Conditions, foipv2.ConditionProviderSynced, metav1.ConditionFalse, "Credentials", provErr.Error(), now)
		return false, st.ProviderServerID, false
	}
	sync := time.Duration(max(fa.Spec.Provider.SyncSeconds, 10)) * time.Second
	need := st.LastProviderSync == nil || st.ProviderID == 0 || fa.Generation != st.ObservedGeneration
	if !need {
		age := now.Sub(st.LastProviderSync.Time)
		// During a transition the provider is polled, but at most every 3s.
		need = age >= sync || (st.Transition != nil && age >= 3*time.Second)
	}
	if !need {
		return true, st.ProviderServerID, false
	}
	a, err := prov.Lookup(ctx, addr)
	if err != nil {
		engine.SetCondition(&st.Conditions, foipv2.ConditionProviderSynced, metav1.ConditionFalse, string(provider.ClassOf(err)), err.Error(), now)
		return false, st.ProviderServerID, false
	}
	st.ProviderID, st.ProviderServerID = a.ID, a.ServerID
	t := metav1.NewTime(now)
	st.LastProviderSync = &t
	engine.SetCondition(&st.Conditions, foipv2.ConditionProviderSynced, metav1.ConditionTrue, "Synced",
		fmt.Sprintf("Provider routes the address to server %d", a.ServerID), now)

	tr := st.Transition
	if tr != nil && tr.TaskID != "" && tr.RoutedAt == nil {
		target := int64(0)
		for _, nv := range v.Nodes {
			if nv.Node.Name == tr.To {
				target = nv.ServerID
			}
		}
		if a.ServerID != target {
			state, msg, err := prov.Task(ctx, tr.TaskID)
			if err == nil && state == provider.TaskFailed {
				r.event(fa, true, "RouteTaskFailed", "Provider task "+tr.TaskID+" failed: "+msg)
				taskFailed = true
			}
		}
	}
	return true, a.ServerID, taskFailed
}

// route calls the provider after the attempt was persisted.
func (r *FailoverAddressReconciler) route(ctx context.Context, fa *foipv2.FailoverAddress, prov provider.Provider,
	addr netip.Addr, serverID int64, now time.Time) error {
	tr := fa.Status.Transition
	taskID, err := prov.Route(ctx, addr, fa.Status.ProviderID, serverID)
	if err == nil {
		metrics.Failovers.WithLabelValues(fa.Name, tr.Reason).Inc()
		r.event(fa, false, "RouteRequested", fmt.Sprintf("Transition %s: requested route to %s (server %d)", tr.ID, tr.To, serverID))
		fa.Status.Transition.TaskID = taskID
		return r.Status().Update(ctx, fa)
	}
	class := provider.ClassOf(err)
	r.event(fa, true, "RouteFailed", fmt.Sprintf("Transition %s: route to %s failed: %v", tr.ID, tr.To, err))
	metrics.FailoverBlocked.WithLabelValues(fa.Name, "provider_error").Inc()
	switch class {
	case provider.ClassRateLimited, provider.ClassTransient:
		// Back to Preparing: the budget is checked again before the next attempt.
		fa.Status.Transition.RouteRequestedAt = nil
		if ra := provider.RetryAfterOf(err); ra > 0 {
			t := metav1.NewTime(now.Add(ra))
			fa.Status.NextRouteAllowedAt = &t
		}
	default:
		// The provider rejected this target (auth, validation): do not retry it in a loop.
		r.Tracker.Skip(fa.Name, tr.To, now.Add(engine.SkipAfterFailure))
		fa.Status.Transition = nil
		fa.Status.Holders = nonEmpty(fa.Status.Owner)
		fa.Status.Phase = foipv2.PhaseDegraded
	}
	return r.Status().Update(ctx, fa)
}

func nonEmpty(names ...string) []string {
	var out []string
	for _, n := range names {
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

// fillStatus sets the fields the engine does not own.
func (r *FailoverAddressReconciler) fillStatus(fa *foipv2.FailoverAddress, st *foipv2.FailoverAddressStatus, v *view, now time.Time) {
	st.ObservedGeneration = fa.Generation
	st.Services = nil
	for _, s := range v.Services {
		st.Services = append(st.Services, serviceKey(s))
	}
	st.Nodes = nil
	var uncovered []string
	for _, nv := range v.Nodes {
		verdict, reason := r.Tracker.NodeVerdict(fa.Name, nv.Node.Name)
		st.Nodes = append(st.Nodes, foipv2.NodeHealth{
			Name: nv.Node.Name, ServerID: nv.ServerID, Verdict: string(verdict),
			LocalEndpoints: int32(nv.TotalEndpoints()), Holding: nv.Holding, Reason: reason,
		})
		for _, s := range v.Services {
			if nv.Endpoints[serviceKey(s)] == 0 && nodeReady(nv.Node) && !nv.Node.Spec.Unschedulable {
				uncovered = append(uncovered, nv.Node.Name)
				break
			}
		}
	}
	switch {
	case len(v.Services) == 0:
		engine.SetCondition(&st.Conditions, foipv2.ConditionEndpointCoverage, metav1.ConditionTrue, "NoServices", "No Services are bound", now)
	case len(uncovered) > 0:
		engine.SetCondition(&st.Conditions, foipv2.ConditionEndpointCoverage, metav1.ConditionFalse, "NodesWithoutEndpoints",
			fmt.Sprintf("Eligible nodes without a ready local endpoint (cannot take over): %v", uncovered), now)
	default:
		engine.SetCondition(&st.Conditions, foipv2.ConditionEndpointCoverage, metav1.ConditionTrue, "AllNodesCovered", "Every eligible node has a ready local endpoint", now)
	}
	if len(fa.Spec.TrafficProbes) == 0 {
		engine.SetCondition(&st.Conditions, foipv2.ConditionPublicPathHealthy, metav1.ConditionUnknown, "NotConfigured", "No traffic probes", now)
	} else if ok, reason := r.Tracker.TrafficOK(fa.Name); ok == nil {
		engine.SetCondition(&st.Conditions, foipv2.ConditionPublicPathHealthy, metav1.ConditionUnknown, "NoVerdict", "Not enough traffic probes yet", now)
	} else if *ok {
		engine.SetCondition(&st.Conditions, foipv2.ConditionPublicPathHealthy, metav1.ConditionTrue, "ProbesPass", "Traffic probes through the address pass", now)
	} else {
		engine.SetCondition(&st.Conditions, foipv2.ConditionPublicPathHealthy, metav1.ConditionFalse, "ProbesFail", reason, now)
	}
	slices.SortFunc(st.Conditions, func(a, b metav1.Condition) int {
		if a.Type < b.Type {
			return -1
		}
		if a.Type > b.Type {
			return 1
		}
		return 0
	})
}

func (r *FailoverAddressReconciler) recordMetrics(fa *foipv2.FailoverAddress, v *view, now time.Time) {
	metrics.OwnerInfo.DeletePartialMatch(map[string]string{"failoveraddress": fa.Name})
	ownerEndpoints := -1.0
	if fa.Status.Owner != "" {
		metrics.OwnerInfo.WithLabelValues(fa.Name, fa.Status.Owner).Set(1)
		if len(v.Services) > 0 {
			ownerEndpoints = 0
			for _, nv := range v.Nodes {
				if nv.Node.Name == fa.Status.Owner {
					ownerEndpoints = float64(nv.TotalEndpoints())
				}
			}
		}
	}
	metrics.OwnerLocalEndpoints.WithLabelValues(fa.Name).Set(ownerEndpoints)
	b := engine.Budget{Per5Min: int(fa.Spec.Provider.MaxRoutesPer5Min), PerHour: int(fa.Spec.Provider.MaxRoutesPerHour)}
	s := b.Check(fa.Status.RouteHistory, nil, now)
	metrics.RouteBudgetRemaining.WithLabelValues(fa.Name, "5m").Set(float64(s.Remaining5Min))
	metrics.RouteBudgetRemaining.WithLabelValues(fa.Name, "1h").Set(float64(s.RemainingHour))
}

// finalize releases the address on every node, then removes the finalizer.
func (r *FailoverAddressReconciler) finalize(ctx context.Context, fa *foipv2.FailoverAddress) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(fa, foipv2.Finalizer) {
		return ctrl.Result{}, nil
	}
	now := r.now()
	if len(fa.Status.Holders) > 0 || fa.Status.Transition != nil {
		fa.Status.Holders, fa.Status.Transition, fa.Status.ReleaseAt = nil, nil, nil
		if err := r.Status().Update(ctx, fa); err != nil {
			return ctrl.Result{}, err
		}
		r.event(fa, false, "Releasing", "Releasing the address on every node before deletion")
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	addr, _ := netip.ParseAddr(fa.Spec.Address)
	var agents foipv2.FailoverNodeList
	if err := r.List(ctx, &agents); err != nil {
		return ctrl.Result{}, err
	}
	var still []string
	for _, a := range agents.Items {
		fresh := a.Status.HeartbeatTime != nil && now.Sub(a.Status.HeartbeatTime.Time) < 4*AgentStaleAfter
		if fresh && slices.Contains(a.Status.Addresses, addr.String()) {
			still = append(still, a.Name)
		}
	}
	if len(still) > 0 && now.Sub(fa.DeletionTimestamp.Time) < releaseTimeout {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	if len(still) > 0 {
		r.event(fa, true, "ReleaseTimeout", fmt.Sprintf("Agents still report the address on %v; deleting anyway", still))
	}
	var svcs corev1.ServiceList
	if err := r.List(ctx, &svcs); err != nil {
		return ctrl.Result{}, err
	}
	for i := range svcs.Items {
		s := &svcs.Items[i]
		if BindsTo(s, fa) && len(s.Status.LoadBalancer.Ingress) > 0 {
			s.Status.LoadBalancer = corev1.LoadBalancerStatus{}
			if err := r.Status().Update(ctx, s); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		}
	}
	controllerutil.RemoveFinalizer(fa, foipv2.Finalizer)
	if err := r.Update(ctx, fa); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	metrics.Forget(fa.Name)
	r.Tracker.Forget(fa.Name)
	return ctrl.Result{}, nil
}

func (r *FailoverAddressReconciler) all(ctx context.Context, _ client.Object) []reconcile.Request {
	var list foipv2.FailoverAddressList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(list.Items))
	for _, fa := range list.Items {
		out = append(out, reconcile.Request{Name: fa.Name})
	}
	return out
}

// forService maps a Service (or its namespace/name) to the FailoverAddresses that depend on it.
func (r *FailoverAddressReconciler) forService(ctx context.Context, namespace, name string) []reconcile.Request {
	var list foipv2.FailoverAddressList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var svc corev1.Service
	haveSvc := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &svc) == nil
	var out []reconcile.Request
	for i := range list.Items {
		fa := &list.Items[i]
		if references(fa, namespace, name) || (haveSvc && BindsTo(&svc, fa)) || slices.Contains(fa.Status.Services, namespace+"/"+name) {
			out = append(out, reconcile.Request{Name: fa.Name})
		}
	}
	return out
}

// agentReportChanged ignores heartbeat-only FailoverNode updates.
var agentReportChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, ok1 := e.ObjectOld.(*foipv2.FailoverNode)
		n, ok2 := e.ObjectNew.(*foipv2.FailoverNode)
		if !ok1 || !ok2 {
			return true
		}
		return !slices.Equal(o.Status.Addresses, n.Status.Addresses) || o.Status.Interface != n.Status.Interface ||
			(o.Status.HeartbeatTime == nil) != (n.Status.HeartbeatTime == nil)
	},
}

// SetupWithManager registers the controller.
func (r *FailoverAddressReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&foipv2.FailoverAddress{}).
		Watches(&foipv2.FailoverNode{}, handler.EnqueueRequestsFromMapFunc(r.all), builder.WithPredicates(agentReportChanged)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.all)).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			return r.forService(ctx, o.GetNamespace(), o.GetName())
		})).
		Watches(&discoveryv1.EndpointSlice{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			svc := o.GetLabels()[discoveryv1.LabelServiceName]
			if svc == "" {
				return nil
			}
			return r.forService(ctx, o.GetNamespace(), svc)
		})).
		Named("failoveraddress")
	if r.Trigger != nil {
		b = b.WatchesRawSource(source.Channel(r.Trigger, &handler.EnqueueRequestForObject{}))
	}
	return b.Complete(r)
}
