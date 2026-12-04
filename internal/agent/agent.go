// Package agent holds failover addresses on the local node as the controller directs.
package agent

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
	"github.com/thorion3006/foip-operator/internal/metrics"
)

// Resync is the period of the drift-repairing reconcile and heartbeat.
const Resync = 10 * time.Second

// Agent reconciles the failover addresses of one node.
type Agent struct {
	client.Client
	NodeName   string
	Version    string
	Interfaces Interfaces
	Now        func() time.Time
}

// +kubebuilder:rbac:groups=foip.noshoes.xyz,resources=failoveraddresses,verbs=get;list;watch
// +kubebuilder:rbac:groups=foip.noshoes.xyz,resources=failovernodes,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=foip.noshoes.xyz,resources=failovernodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Reconcile converges the local addresses. Any error before the desired state is
// known (for example an unreachable API server) changes nothing on the host.
func (a *Agent) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("node", a.NodeName)
	var node corev1.Node
	if err := a.Get(ctx, types.NamespacedName{Name: a.NodeName}, &node); err != nil {
		return ctrl.Result{}, err
	}
	var list foipv2.FailoverAddressList
	if err := a.List(ctx, &list); err != nil {
		return ctrl.Result{}, err
	}
	fn, err := a.ensureFailoverNode(ctx, &node)
	if err != nil {
		return ctrl.Result{}, err
	}

	desired := map[netip.Addr]bool{}
	managed := map[netip.Addr]bool{}
	reported := map[netip.Addr]bool{}
	for _, s := range fn.Status.Addresses {
		if ip, err := netip.ParseAddr(s); err == nil {
			managed[ip] = true
			reported[ip] = true
		}
	}
	for _, fa := range list.Items {
		ip, err := netip.ParseAddr(fa.Spec.Address)
		if err != nil {
			continue
		}
		managed[ip] = true
		if slices.Contains(fa.Status.Holders, a.NodeName) {
			desired[ip] = true
		}
	}

	mac := node.Annotations[foipv2.MACAnnotation]
	var errs []error
	held := map[netip.Addr]bool{}
	links := map[bool]string{}
	for ip := range managed {
		v6 := ip.Is6()
		link, ok := links[v6]
		if !ok {
			if link, err = a.Interfaces.Resolve(mac, v6); err != nil {
				if desired[ip] || reported[ip] {
					errs = append(errs, err)
				}
				// Unknown state: keep reporting what we held, so a release is never
				// confirmed before the address is known to be gone.
				if reported[ip] {
					held[ip] = true
				}
				continue
			}
			links[v6] = link
		}
		present, err := a.Interfaces.Addresses(link)
		if err != nil {
			errs = append(errs, err)
			if reported[ip] {
				held[ip] = true
			}
			continue
		}
		has := slices.Contains(present, ip)
		switch {
		case desired[ip] && !has:
			err := a.Interfaces.Add(link, ip)
			metrics.AgentAddressOperations.WithLabelValues("add", result(err)).Inc()
			if err != nil {
				errs = append(errs, fmt.Errorf("adding %s to %s: %w", ip, link, err))
				continue
			}
			log.Info("Added failover address", "address", ip, "interface", link)
			held[ip] = true
		case desired[ip]:
			// A failed rewrite may have deleted the old copy: report the address only while it
			// is known to be on the interface, so the engine never routes to a node without it.
			if stillHeld, err := a.normalize(log, link, ip); err != nil {
				errs = append(errs, err)
				if !stillHeld {
					continue
				}
			}
			held[ip] = true
		case has:
			err := a.Interfaces.Remove(link, ip)
			metrics.AgentAddressOperations.WithLabelValues("remove", result(err)).Inc()
			if err != nil {
				errs = append(errs, fmt.Errorf("removing %s from %s: %w", ip, link, err))
				held[ip] = true
				continue
			}
			log.Info("Removed failover address", "address", ip, "interface", link)
		}
	}

	addrs := make([]string, 0, len(held))
	for ip := range held {
		addrs = append(addrs, ip.String())
	}
	sort.Strings(addrs)
	iface := links[false]
	if iface == "" {
		iface = links[true]
	}
	err = errors.Join(errs...)
	if err := a.report(ctx, fn, addrs, iface, err); err != nil {
		return ctrl.Result{}, err
	}
	if err != nil {
		log.Error(err, "Could not converge failover addresses")
	}
	return ctrl.Result{RequeueAfter: Resync}, nil
}

// normalize rewrites a held address that is not in the agent's form: an older agent added it with
// scope global, which Talos publishes as a node address (KubePrism then dials it in cleartext).
// It reports whether the address is still held: false only when the rewrite deleted a copy and
// then failed.
func (a *Agent) normalize(log logr.Logger, link string, ip netip.Addr) (bool, error) {
	changed, err := a.Interfaces.Normalize(link, ip)
	if changed || err != nil {
		metrics.AgentAddressOperations.WithLabelValues("normalize", result(err)).Inc()
	}
	if err != nil {
		return !changed, fmt.Errorf("normalizing %s on %s: %w", ip, link, err)
	}
	if changed {
		log.Info("Normalized failover address to scope host", "address", ip, "interface", link)
	}
	return true, nil
}

func result(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

func (a *Agent) ensureFailoverNode(ctx context.Context, node *corev1.Node) (*foipv2.FailoverNode, error) {
	var fn foipv2.FailoverNode
	err := a.Get(ctx, types.NamespacedName{Name: a.NodeName}, &fn)
	if err == nil || !apierrors.IsNotFound(err) {
		return &fn, err
	}
	fn = foipv2.FailoverNode{
		Name: a.NodeName,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID,
		}}}
	if err := a.Create(ctx, &fn); err != nil {
		return nil, err
	}
	return &fn, nil
}

func (a *Agent) report(ctx context.Context, fn *foipv2.FailoverNode, addrs []string, iface string, opErr error) error {
	patch := client.MergeFrom(fn.DeepCopy())
	now := metav1.NewTime(a.now())
	fn.Status.HeartbeatTime = &now
	fn.Status.AgentVersion = a.Version
	fn.Status.Interface = iface
	fn.Status.Addresses = addrs
	fn.Status.LastError = ""
	if opErr != nil {
		fn.Status.LastError = opErr.Error()
	}
	if err := a.Status().Patch(ctx, fn, patch); err != nil {
		return err
	}
	metrics.AgentHeartbeat.Set(float64(now.Unix()))
	return nil
}

// SetupWithManager registers the agent. Every event maps to the single node request.
func (a *Agent) SetupWithManager(mgr ctrl.Manager) error {
	self := func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{Name: a.NodeName}}
	}
	isSelf := predicate.NewPredicateFuncs(func(o client.Object) bool { return o.GetName() == a.NodeName })
	return ctrl.NewControllerManagedBy(mgr).
		Named("agent").
		Watches(&foipv2.FailoverAddress{}, handler.EnqueueRequestsFromMapFunc(self)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(self), builder.WithPredicates(isSelf, predicate.AnnotationChangedPredicate{})).
		Complete(a)
}
