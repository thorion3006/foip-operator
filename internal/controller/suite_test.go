package controller

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
	"github.com/thorion3006/foip-operator/internal/health"
	"github.com/thorion3006/foip-operator/internal/provider"
	"github.com/thorion3006/foip-operator/internal/provider/fake"
)

var (
	cfg     *envtestConfig
	k8s     client.Client
	scheme  = runtime.NewScheme()
	testEnv *envtest.Environment
)

type envtestConfig struct{ started bool }

func TestMain(m *testing.M) {
	logf.SetLogger(zap.New(zap.WriteTo(os.Stderr), zap.UseDevMode(true)))
	_ = clientgoscheme.AddToScheme(scheme)
	_ = foipv2.AddToScheme(scheme)
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Fprintln(os.Stderr, "KUBEBUILDER_ASSETS not set: skipping envtest tests (run make test)")
		os.Exit(m.Run())
	}
	testEnv = &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	rc, err := testEnv.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest: %v\n", err)
		os.Exit(1)
	}
	k8s, err = client.New(rc, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "client: %v\n", err)
		os.Exit(1)
	}
	cfg = &envtestConfig{started: true}
	_ = k8s.Create(context.Background(), &corev1.Namespace{Name: "foip-system"})
	code := m.Run()
	_ = testEnv.Stop()
	os.Exit(code)
}

func needEnv(t *testing.T) {
	t.Helper()
	if cfg == nil {
		t.Skip("envtest not available")
	}
}

// fakeProber fails every probe against a host in Down.
type fakeProber struct {
	mu   sync.Mutex
	down map[string]bool
}

func (p *fakeProber) Probe(_ context.Context, _ foipv2.Probe, host string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down[host] {
		return fmt.Errorf("connection refused")
	}
	return nil
}

func (p *fakeProber) set(host string, down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down[host] = down
}

type staticProviders struct{ p provider.Provider }

func (s staticProviders) For(context.Context, string) (provider.Provider, error) { return s.p, nil }

// harness runs the controller against envtest with a fake provider, prober and agents.
type harness struct {
	t        *testing.T
	ctx      context.Context
	provider *fake.Provider
	prober   *fakeProber
	nodes    map[string]int64 // node -> server ID
}

func startHarness(t *testing.T, owners map[netip.Addr]int64) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := &harness{t: t, ctx: ctx, provider: fake.New(owners), prober: &fakeProber{down: map[string]bool{}}, nodes: map[string]int64{}}
	mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: ctrlConfig()})
	if err != nil {
		t.Fatal(err)
	}
	tracker := health.NewTracker()
	trigger := make(chan event.GenericEvent, 64)
	must(t, mgr.Add(&HealthLoop{Client: mgr.GetClient(), Tracker: tracker, Prober: h.prober, Trigger: trigger, Tick: 100 * time.Millisecond}))
	must(t, (&FailoverAddressReconciler{Client: mgr.GetClient(), Providers: staticProviders{h.provider}, Tracker: tracker, Trigger: trigger}).SetupWithManager(mgr))
	must(t, (&ServiceReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr))
	go func() { _ = mgr.Start(ctx) }()
	go h.runAgents()
	return h
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// runAgents emulates the node agents: each holds what status.holders says.
func (h *harness) runAgents() {
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
		var fas foipv2.FailoverAddressList
		if err := k8s.List(h.ctx, &fas); err != nil {
			continue
		}
		for node := range h.nodeNames() {
			var addrs []string
			for _, fa := range fas.Items {
				if slices.Contains(fa.Status.Holders, node) {
					addrs = append(addrs, fa.Spec.Address)
				}
			}
			slices.Sort(addrs)
			fn := &foipv2.FailoverNode{Name: node}
			if err := k8s.Get(h.ctx, types.NamespacedName{Name: node}, fn); apierrors.IsNotFound(err) {
				if err := k8s.Create(h.ctx, fn); err != nil {
					continue
				}
			} else if err != nil {
				continue
			}
			now := metav1.Now()
			fn.Status = foipv2.FailoverNodeStatus{HeartbeatTime: &now, Interface: "eth0", Addresses: addrs}
			_ = k8s.Status().Update(h.ctx, fn)
		}
	}
}

func (h *harness) nodeNames() map[string]bool {
	out := map[string]bool{}
	var list corev1.NodeList
	if err := k8s.List(h.ctx, &list); err == nil {
		for _, n := range list.Items {
			out[n.Name] = true
		}
	}
	return out
}

func (h *harness) addNode(name, ip string, serverID int64) {
	h.t.Helper()
	n := &corev1.Node{Name: name, Annotations: map[string]string{foipv2.ServerIDAnnotation: fmt.Sprint(serverID)}}
	must(h.t, k8s.Create(h.ctx, n))
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	must(h.t, k8s.Status().Update(h.ctx, n))
	h.nodes[name] = serverID
	h.t.Cleanup(func() { _ = k8s.Delete(context.Background(), n) })
}

// setEndpoints replaces the EndpointSlice of a Service with ready endpoints per node.
func (h *harness) setEndpoints(ns, svc string, perNode map[string]int) {
	h.t.Helper()
	es := &discoveryv1.EndpointSlice{Namespace: ns, Name: svc + "-eps", Labels: map[string]string{discoveryv1.LabelServiceName: svc}, AddressType: discoveryv1.AddressTypeIPv4}
	_ = k8s.Delete(h.ctx, es)
	i := 1
	for node, n := range perNode {
		for range n {
			nn := node
			es.Endpoints = append(es.Endpoints, discoveryv1.Endpoint{Addresses: []string{fmt.Sprintf("10.244.0.%d", i)}, NodeName: &nn,
				Conditions: discoveryv1.EndpointConditions{Ready: new(true)}})
			i++
		}
	}
	for {
		err := k8s.Create(h.ctx, es)
		if err == nil || !apierrors.IsAlreadyExists(err) {
			must(h.t, err)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (h *harness) get(name string) *foipv2.FailoverAddress {
	fa := &foipv2.FailoverAddress{}
	if err := k8s.Get(h.ctx, types.NamespacedName{Name: name}, fa); err != nil {
		return nil
	}
	return fa
}

func (h *harness) eventually(timeout time.Duration, what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
}
