// Package controller reconciles FailoverAddresses and the LoadBalancer Services bound to them.
package controller

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
)

// AgentStaleAfter is how old a FailoverNode heartbeat may be before the agent counts as down.
const AgentStaleAfter = 30 * time.Second

// nodeView is one eligible node as observed now.
type nodeView struct {
	Node     *corev1.Node
	ServerID int64
	IP       string
	Agent    *foipv2.FailoverNode
	// AgentReady is true when the agent heartbeat is fresh.
	AgentReady bool
	// Holding is true when the agent reports holding the address.
	Holding bool
	// Endpoints counts ready local endpoints per bound Service ("ns/name").
	Endpoints map[string]int
}

// TotalEndpoints is the sum of ready local endpoints over the bound Services.
func (n nodeView) TotalEndpoints() int {
	t := 0
	for _, c := range n.Endpoints {
		t += c
	}
	return t
}

// view is everything observed for one FailoverAddress.
type view struct {
	Nodes    []nodeView
	Services []*corev1.Service
}

func serviceKey(s *corev1.Service) string { return s.Namespace + "/" + s.Name }

// ServerID parses the netcup server ID annotation of a Node.
func ServerID(n *corev1.Node) (int64, bool) {
	v, ok := n.Annotations[foipv2.ServerIDAnnotation]
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	return id, err == nil && id > 0
}

// BindsTo reports whether a Service of our loadBalancerClass is bound to fa.
func BindsTo(svc *corev1.Service, fa *foipv2.FailoverAddress) bool {
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer || svc.Spec.LoadBalancerClass == nil || *svc.Spec.LoadBalancerClass != foipv2.LoadBalancerClass {
		return false
	}
	if name, ok := svc.Annotations[foipv2.AddressAnnotation]; ok {
		return name == fa.Name
	}
	want, err := netip.ParseAddr(fa.Spec.Address)
	if err != nil {
		return false
	}
	//nolint:staticcheck // loadBalancerIP is deprecated but is how Gateway API implementations request an address.
	got, err := netip.ParseAddr(svc.Spec.LoadBalancerIP)
	return err == nil && got == want
}

// references reports whether fa lists the Service in spec.services.
func references(fa *foipv2.FailoverAddress, namespace, name string) bool {
	return slices.ContainsFunc(fa.Spec.Services, func(r foipv2.ServiceReference) bool {
		return r.Namespace == namespace && r.Name == name
	})
}

// boundServices returns the Services listed in spec.services plus the LoadBalancer Services bound to fa.
func boundServices(ctx context.Context, c client.Reader, fa *foipv2.FailoverAddress) ([]*corev1.Service, error) {
	var out []*corev1.Service
	seen := map[string]bool{}
	for _, ref := range fa.Spec.Services {
		var s corev1.Service
		if err := c.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, &s); err != nil {
			if client.IgnoreNotFound(err) == nil {
				// A missing Service has no endpoints anywhere: keep it so every node fails the check.
				s = corev1.Service{Namespace: ref.Namespace, Name: ref.Name}
			} else {
				return nil, err
			}
		}
		seen[serviceKey(&s)] = true
		out = append(out, &s)
	}
	var list corev1.ServiceList
	if err := c.List(ctx, &list); err != nil {
		return nil, err
	}
	for i := range list.Items {
		s := &list.Items[i]
		if !seen[serviceKey(s)] && s.DeletionTimestamp == nil && BindsTo(s, fa) {
			seen[serviceKey(s)] = true
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b *corev1.Service) int { return strings.Compare(serviceKey(a), serviceKey(b)) })
	return out, nil
}

// localEndpoints counts ready endpoints per node for a Service.
func localEndpoints(ctx context.Context, c client.Reader, svc *corev1.Service) (map[string]int, error) {
	counts := map[string]int{}
	if svc.UID == "" {
		return counts, nil
	}
	var list discoveryv1.EndpointSliceList
	if err := c.List(ctx, &list, client.InNamespace(svc.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: svc.Name}); err != nil {
		return nil, err
	}
	// Dual-stack Services have one slice per family: count each backend once.
	seen := map[string]bool{}
	for _, s := range list.Items {
		for _, ep := range s.Endpoints {
			ready := ep.Conditions.Ready == nil || *ep.Conditions.Ready
			terminating := ep.Conditions.Terminating != nil && *ep.Conditions.Terminating
			if ep.NodeName != nil && ready && !terminating {
				key := *ep.NodeName + "/" + strings.Join(ep.Addresses, ",")
				if ep.TargetRef != nil && ep.TargetRef.UID != "" {
					key = string(ep.TargetRef.UID)
				}
				if !seen[key] {
					seen[key] = true
					counts[*ep.NodeName]++
				}
			}
		}
	}
	return counts, nil
}

// nodeIP returns the Node address of the wanted type, preferring the address family of the failover address.
func nodeIP(n *corev1.Node, typ foipv2.NodeAddressType, want netip.Addr) string {
	if typ == "" {
		typ = "InternalIP"
	}
	var fallback string
	for _, a := range n.Status.Addresses {
		if string(a.Type) != string(typ) {
			continue
		}
		ip, err := netip.ParseAddr(a.Address)
		if err != nil {
			continue
		}
		if ip.Is4() == want.Is4() {
			return ip.String()
		}
		if fallback == "" {
			fallback = ip.String()
		}
	}
	return fallback
}

// observe gathers the view of fa.
func observe(ctx context.Context, c client.Reader, fa *foipv2.FailoverAddress, now time.Time) (*view, error) {
	addr, err := netip.ParseAddr(fa.Spec.Address)
	if err != nil {
		return nil, fmt.Errorf("spec.address: %w", err)
	}
	sel := labels.Everything()
	if fa.Spec.NodeSelector != nil {
		if sel, err = metav1.LabelSelectorAsSelector(fa.Spec.NodeSelector); err != nil {
			return nil, fmt.Errorf("spec.nodeSelector: %w", err)
		}
	}
	services, err := boundServices(ctx, c, fa)
	if err != nil {
		return nil, err
	}
	perService := map[string]map[string]int{}
	for _, s := range services {
		if perService[serviceKey(s)], err = localEndpoints(ctx, c, s); err != nil {
			return nil, err
		}
	}
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes, client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, err
	}
	var agents foipv2.FailoverNodeList
	if err := c.List(ctx, &agents); err != nil {
		return nil, err
	}
	byName := map[string]*foipv2.FailoverNode{}
	for i := range agents.Items {
		byName[agents.Items[i].Name] = &agents.Items[i]
	}
	v := &view{Services: services}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		id, ok := ServerID(n)
		if !ok {
			continue
		}
		nv := nodeView{Node: n, ServerID: id, IP: nodeIP(n, fa.Spec.Health.NodeAddressType, addr), Endpoints: map[string]int{}}
		if a := byName[n.Name]; a != nil {
			nv.Agent = a
			hb := a.Status.HeartbeatTime
			nv.AgentReady = hb != nil && now.Sub(hb.Time) < AgentStaleAfter
			nv.Holding = slices.Contains(a.Status.Addresses, addr.String())
		}
		for _, s := range services {
			nv.Endpoints[serviceKey(s)] = perService[serviceKey(s)][n.Name]
		}
		v.Nodes = append(v.Nodes, nv)
	}
	slices.SortFunc(v.Nodes, func(a, b nodeView) int { return strings.Compare(a.Node.Name, b.Node.Name) })
	return v, nil
}

// staticCheck returns the first failing non-network check of a node, or "".
func staticCheck(nv nodeView, services []*corev1.Service) string {
	n := nv.Node
	switch {
	case n.DeletionTimestamp != nil:
		return "NodeDeleting"
	case !nodeReady(n):
		return "NodeNotReady"
	case n.Spec.Unschedulable:
		return "NodeCordoned"
	case !nv.AgentReady:
		return "AgentNotReady"
	}
	for _, s := range services {
		if nv.Endpoints[serviceKey(s)] == 0 {
			return "NoLocalEndpoints " + serviceKey(s)
		}
	}
	return ""
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
