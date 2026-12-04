package agent

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
)

type fakeIfaces struct {
	addrs map[string][]netip.Addr
	fail  error // makes Resolve and Addresses fail
	// normalized counts Normalize calls; normalizeErr makes Normalize delete the address and fail
	normalized   int
	normalizeErr error
}

func (f *fakeIfaces) Resolve(mac string, _ bool) (string, error) {
	if f.fail != nil {
		return "", f.fail
	}
	if mac == "aa:bb:cc:dd:ee:ff" {
		return "eth1", nil
	}
	return "eth0", nil
}
func (f *fakeIfaces) Addresses(l string) ([]netip.Addr, error) { return f.addrs[l], f.fail }
func (f *fakeIfaces) Add(l string, a netip.Addr) error {
	f.addrs[l] = append(f.addrs[l], a)
	return nil
}
func (f *fakeIfaces) Normalize(l string, a netip.Addr) (bool, error) {
	f.normalized++
	if f.normalizeErr != nil {
		// like Netlink.Normalize when AddrAdd fails after deleting the old copy
		f.addrs[l] = slices.DeleteFunc(f.addrs[l], func(x netip.Addr) bool { return x == a })
		return true, f.normalizeErr
	}
	return false, nil
}
func (f *fakeIfaces) Remove(l string, a netip.Addr) error {
	f.addrs[l] = slices.DeleteFunc(f.addrs[l], func(x netip.Addr) bool { return x == a })
	return nil
}

func fa(name, addr string, holders ...string) *foipv2.FailoverAddress {
	return &foipv2.FailoverAddress{Name: name, Spec: foipv2.FailoverAddressSpec{Address: addr},
		Status: foipv2.FailoverAddressStatus{Holders: holders}}
}

func setup(t *testing.T, objs ...client.Object) (*Agent, *fakeIfaces, client.Client) {
	t.Helper()
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = foipv2.AddToScheme(s)
	node := &corev1.Node{Name: "n1", UID: "u1"}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(append(objs, node)...).
		WithStatusSubresource(&foipv2.FailoverNode{}, &foipv2.FailoverAddress{}).Build()
	ifs := &fakeIfaces{addrs: map[string][]netip.Addr{"eth0": {netip.MustParseAddr("10.0.0.1")}}}
	return &Agent{Client: c, NodeName: "n1", Version: "test", Interfaces: ifs}, ifs, c
}

func reported(t *testing.T, c client.Client) []string {
	t.Helper()
	var fn foipv2.FailoverNode
	if err := c.Get(context.Background(), types.NamespacedName{Name: "n1"}, &fn); err != nil {
		t.Fatal(err)
	}
	if fn.Status.HeartbeatTime == nil || fn.OwnerReferences[0].Kind != "Node" {
		t.Fatalf("bad FailoverNode %+v", fn)
	}
	return fn.Status.Addresses
}

func TestHoldsOnlyDesiredAndNeverTouchesOtherAddresses(t *testing.T) {
	a, ifs, c := setup(t, fa("a", "192.0.2.10", "n1"), fa("b", "192.0.2.11", "n2"), fa("c", "2001:db8::10", "n1"))
	ifs.addrs["eth0"] = append(ifs.addrs["eth0"], netip.MustParseAddr("192.0.2.11")) // stale from an earlier handoff
	if _, err := a.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	got := ifs.addrs["eth0"]
	for _, want := range []string{"10.0.0.1", "192.0.2.10", "2001:db8::10"} {
		if !slices.Contains(got, netip.MustParseAddr(want)) {
			t.Fatalf("missing %s in %v", want, got)
		}
	}
	if slices.Contains(got, netip.MustParseAddr("192.0.2.11")) {
		t.Fatalf("stale address not removed: %v", got)
	}
	if r := reported(t, c); !slices.Equal(r, []string{"192.0.2.10", "2001:db8::10"}) {
		t.Fatalf("reported %v", r)
	}
}

func TestReleasesAddressOfDeletedFailoverAddress(t *testing.T) {
	a, ifs, c := setup(t, fa("a", "192.0.2.10", "n1"))
	ctx := context.Background()
	if _, err := a.Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, fa("a", "192.0.2.10")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ifs.addrs["eth0"], []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
		t.Fatalf("addresses %v", ifs.addrs["eth0"])
	}
	if r := reported(t, c); len(r) != 0 {
		t.Fatalf("reported %v", r)
	}
}

func TestUsesAnnotatedInterface(t *testing.T) {
	a, ifs, c := setup(t, fa("a", "192.0.2.10", "n1"))
	var n corev1.Node
	_ = c.Get(context.Background(), types.NamespacedName{Name: "n1"}, &n)
	n.Annotations = map[string]string{foipv2.MACAnnotation: "aa:bb:cc:dd:ee:ff"}
	_ = c.Update(context.Background(), &n)
	if _, err := a.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ifs.addrs["eth1"], netip.MustParseAddr("192.0.2.10")) {
		t.Fatalf("eth1 = %v", ifs.addrs["eth1"])
	}
}

// While the interface cannot be inspected, a release must not be reported as
// done: the address stays in the report until it is known to be gone.
func TestKeepsReportingAddressWhileInspectionFails(t *testing.T) {
	a, ifs, c := setup(t, fa("a", "192.0.2.10", "n1"))
	ctx := context.Background()
	if _, err := a.Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, fa("a", "192.0.2.10")); err != nil {
		t.Fatal(err)
	}
	ifs.fail = errors.New("netlink: busy")
	if _, err := a.Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if r := reported(t, c); !slices.Equal(r, []string{"192.0.2.10"}) {
		t.Fatalf("reported %v during inspection failure", r)
	}
	ifs.fail = nil
	if _, err := a.Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if r := reported(t, c); len(r) != 0 || slices.Contains(ifs.addrs["eth0"], netip.MustParseAddr("192.0.2.10")) {
		t.Fatalf("reported %v, addresses %v", r, ifs.addrs["eth0"])
	}
}

func TestNormalizesAddressAlreadyHeld(t *testing.T) {
	a, ifs, c := setup(t, fa("a", "192.0.2.10", "n1"))
	ifs.addrs["eth0"] = append(ifs.addrs["eth0"], netip.MustParseAddr("192.0.2.10")) // added by an older agent
	if _, err := a.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if ifs.normalized != 1 {
		t.Fatalf("Normalize calls = %d, want 1", ifs.normalized)
	}
	if r := reported(t, c); !slices.Equal(r, []string{"192.0.2.10"}) {
		t.Fatalf("reported %v", r)
	}
}

func TestStopsReportingAddressLostByFailedNormalize(t *testing.T) {
	a, ifs, c := setup(t, fa("a", "192.0.2.10", "n1"))
	ifs.addrs["eth0"] = append(ifs.addrs["eth0"], netip.MustParseAddr("192.0.2.10"))
	ifs.normalizeErr = errors.New("netlink: no buffer space")
	if _, err := a.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err) // interface errors go to the FailoverNode status, not the result
	}
	if r := reported(t, c); len(r) != 0 {
		t.Fatalf("reported %v for an address that is no longer on the interface", r)
	}
	ifs.normalizeErr = nil
	if _, err := a.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if r := reported(t, c); !slices.Equal(r, []string{"192.0.2.10"}) {
		t.Fatalf("reported %v after recovery", r)
	}
}
