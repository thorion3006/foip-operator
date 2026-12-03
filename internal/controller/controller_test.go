package controller

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/config"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
)

func ctrlConfig() config.Controller { return config.Controller{SkipNameValidation: new(true)} }

func newFA(name, addr string, services ...foipv2.ServiceReference) *foipv2.FailoverAddress {
	return &foipv2.FailoverAddress{
		Name: name,
		Spec: foipv2.FailoverAddressSpec{
			Address: addr,
			Provider: foipv2.ProviderSpec{
				Netcup:                  foipv2.NetcupProvider{CredentialsSecret: "netcup"},
				MinRouteIntervalSeconds: 0,
				MaxRoutesPer5Min:        8,
				MaxRoutesPerHour:        16,
				SyncSeconds:             10,
				RouteTimeoutSeconds:     30,
			},
			Services:             services,
			Health:               foipv2.HealthSpec{IntervalSeconds: 1, FailureThreshold: 2, SuccessThreshold: 1},
			ReleaseDelaySeconds:  1,
			VerifyTimeoutSeconds: 5,
		},
	}
}

func lbService(ns, name, address string) *corev1.Service {
	return &corev1.Service{
		Namespace: ns, Name: name, Annotations: map[string]string{foipv2.AddressAnnotation: address},
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			LoadBalancerClass:     new(foipv2.LoadBalancerClass),
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal,
			Selector:              map[string]string{"app": name},
			Ports:                 []corev1.ServicePort{{Name: "https", Port: 443, TargetPort: intstr.FromInt32(8443)}},
		},
	}
}

func cond(fa *foipv2.FailoverAddress, typ string) metav1.ConditionStatus {
	if c := apimeta.FindStatusCondition(fa.Status.Conditions, typ); c != nil {
		return c.Status
	}
	return ""
}

func deleteFA(h *harness, name string) {
	fa := h.get(name)
	if fa == nil {
		return
	}
	_ = k8s.Delete(context.Background(), fa)
	h.eventually(20*time.Second, "FailoverAddress deleted", func() bool { return h.get(name) == nil })
}

// The production incident behind v2: a gateway rollout left the failover-IP owner with no
// local endpoint while every node stayed Ready. v2 must move the address to the
// node with the most local endpoints, and publish it on the LoadBalancer Service.
func TestOwnerWithoutLocalEndpointsFailsOver(t *testing.T) {
	needEnv(t)
	addr := netip.MustParseAddr("192.0.2.10")
	h := startHarness(t, map[netip.Addr]int64{addr: 11})
	h.addNode("node-b", "10.0.0.11", 11)
	h.addNode("node-a", "10.0.0.12", 12)
	h.addNode("node-c", "10.0.0.13", 13)

	svc := lbService("default", "public-gw", "public")
	must(t, k8s.Create(h.ctx, svc))
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), svc) })
	h.setEndpoints("default", "public-gw", map[string]int{"node-b": 1, "node-a": 2, "node-c": 1})

	must(t, k8s.Create(h.ctx, newFA("public", addr.String())))
	t.Cleanup(func() { deleteFA(h, "public") })

	h.eventually(15*time.Second, "adoption of the provider owner", func() bool {
		fa := h.get("public")
		return fa != nil && fa.Status.Owner == "node-b" && fa.Status.Phase == foipv2.PhaseReady &&
			slices.Equal(fa.Status.Holders, []string{"node-b"}) && slices.Equal(fa.Status.Services, []string{"default/public-gw"})
	})
	h.eventually(10*time.Second, "LoadBalancer status", func() bool {
		var s corev1.Service
		_ = k8s.Get(h.ctx, types.NamespacedName{Namespace: "default", Name: "public-gw"}, &s)
		return len(s.Status.LoadBalancer.Ingress) == 1 && s.Status.LoadBalancer.Ingress[0].IP == addr.String()
	})
	h.eventually(10*time.Second, "full endpoint coverage", func() bool {
		return cond(h.get("public"), foipv2.ConditionEndpointCoverage) == metav1.ConditionTrue
	})

	// The rollout moves node-b's gateway pod to node-a. All nodes stay Ready.
	h.setEndpoints("default", "public-gw", map[string]int{"node-a": 3, "node-c": 1})
	h.eventually(10*time.Second, "coverage warning", func() bool {
		return cond(h.get("public"), foipv2.ConditionEndpointCoverage) == metav1.ConditionFalse
	})
	h.eventually(30*time.Second, "failover to the node with the most endpoints", func() bool {
		fa := h.get("public")
		return h.provider.Owner(addr) == 12 && fa.Status.Owner == "node-a" && fa.Status.Phase == foipv2.PhaseReady &&
			slices.Equal(fa.Status.Holders, []string{"node-a"})
	})
	if n := h.provider.RouteCount(); n != 1 {
		t.Fatalf("route count = %d, want 1", n)
	}
}

// A blocked failover (route budget exhausted) must stay visible, not silent.
func TestBudgetExhaustionIsReported(t *testing.T) {
	needEnv(t)
	addr := netip.MustParseAddr("192.0.2.20")
	h := startHarness(t, map[netip.Addr]int64{addr: 21})
	h.addNode("budget-a", "10.0.1.1", 21)
	h.addNode("budget-b", "10.0.1.2", 22)
	h.addNode("budget-c", "10.0.1.3", 23)
	fa := newFA("budget", addr.String())
	fa.Spec.Provider.MaxRoutesPer5Min = 1
	fa.Spec.Health.NodeProbes = []foipv2.Probe{{Name: "tcp", TCP: &foipv2.TCPProbe{Port: 443}, TimeoutSeconds: 1}}
	must(t, k8s.Create(h.ctx, fa))
	t.Cleanup(func() { deleteFA(h, "budget") })

	h.eventually(15*time.Second, "adoption", func() bool { f := h.get("budget"); return f != nil && f.Status.Owner == "budget-a" })
	h.prober.set("10.0.1.1", true)
	h.eventually(30*time.Second, "first failover", func() bool {
		return h.get("budget").Status.Owner == "budget-b" && h.get("budget").Status.Transition == nil
	})
	h.prober.set("10.0.1.2", true)
	h.eventually(30*time.Second, "budget condition", func() bool {
		f := h.get("budget")
		return cond(f, foipv2.ConditionRouteBudgetAvailable) == metav1.ConditionFalse && cond(f, foipv2.ConditionReady) == metav1.ConditionFalse
	})
	if n := h.provider.RouteCount(); n != 1 {
		t.Fatalf("route count = %d, want 1", n)
	}
}

func TestOutOfBandRouteIsAdoptedAndDeletionReleases(t *testing.T) {
	needEnv(t)
	addr := netip.MustParseAddr("2001:db8:1::10")
	h := startHarness(t, map[netip.Addr]int64{addr: 31})
	h.addNode("oob-a", "10.0.2.1", 31)
	h.addNode("oob-b", "10.0.2.2", 32)
	fa := newFA("oob", addr.String())
	must(t, k8s.Create(h.ctx, fa))

	h.eventually(15*time.Second, "adoption", func() bool { f := h.get("oob"); return f != nil && f.Status.Owner == "oob-a" })
	h.provider.SetOwner(addr, 32)
	h.eventually(20*time.Second, "out-of-band adoption", func() bool {
		f := h.get("oob")
		return f.Status.Owner == "oob-b" && slices.Equal(f.Status.Holders, []string{"oob-b"})
	})
	if n := h.provider.RouteCount(); n != 0 {
		t.Fatalf("route count = %d, want 0", n)
	}
	deleteFA(h, "oob")
}

// An omitted spec.health must get the documented defaults, not zero values.
func TestOmittedHealthGetsDefaults(t *testing.T) {
	needEnv(t)
	fa := &foipv2.FailoverAddress{
		Name: "defaults",
		Spec: foipv2.FailoverAddressSpec{
			Address:  "192.0.2.99",
			Provider: foipv2.ProviderSpec{Netcup: foipv2.NetcupProvider{CredentialsSecret: "netcup"}},
		},
	}
	// Send JSON without the health key, as kubectl or Helm would.
	raw := map[string]any{
		"apiVersion": "foip.noshoes.xyz/v2", "kind": "FailoverAddress",
		"metadata": map[string]any{"name": fa.Name},
		"spec":     map[string]any{"address": fa.Spec.Address, "provider": map[string]any{"netcup": map[string]any{"credentialsSecret": "netcup"}}},
	}
	u := &unstructured.Unstructured{Object: raw}
	must(t, k8s.Create(context.Background(), u))
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), u) })
	got := &foipv2.FailoverAddress{}
	must(t, k8s.Get(context.Background(), types.NamespacedName{Name: fa.Name}, got))
	h := got.Spec.Health
	if h.IntervalSeconds != 5 || h.FailureThreshold != 6 || h.SuccessThreshold != 3 || h.ServiceHealthCheck == nil || !*h.ServiceHealthCheck {
		t.Fatalf("health defaults not applied: %+v", h)
	}
}
