package agent

import (
	"net"
	"net/netip"
	"os"
	"slices"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// skipWithoutNetAdmin skips a netlink test that cannot create its dummy link, except where
// FOIP_NETLINK_TESTS=1 (CI runs them in a network namespace) makes that a failure.
func skipWithoutNetAdmin(t *testing.T, err error) {
	t.Helper()
	if os.Getenv("FOIP_NETLINK_TESTS") == "1" {
		t.Fatalf("cannot create a dummy link: %v", err)
	}
	t.Skipf("cannot create a dummy link (needs NET_ADMIN): %v", err)
}

// Needs CAP_NET_ADMIN, for example: unshare -rn go test ./internal/agent/
func TestNetlinkRemoveDeletesAnyPrefix(t *testing.T) {
	link := &netlink.Dummy{Name: "foiptest0"}
	if err := netlink.LinkAdd(link); err != nil {
		skipWithoutNetAdmin(t, err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(link) })

	// Configured by hand with a /24 instead of the agent's /32.
	_, ipnet, _ := net.ParseCIDR("192.0.2.0/24")
	ipnet.IP = net.ParseIP("192.0.2.10").To4()
	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: ipnet}); err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddr("192.0.2.10")
	n := Netlink{}
	if got, _ := n.Addresses("foiptest0"); !slices.Contains(got, addr) {
		t.Fatalf("address not present: %v", got)
	}
	if err := n.Remove("foiptest0", addr); err != nil {
		t.Fatal(err)
	}
	if got, _ := n.Addresses("foiptest0"); slices.Contains(got, addr) {
		t.Fatalf("address still present after Remove: %v", got)
	}
}

// Needs CAP_NET_ADMIN, for example: unshare -rn go test ./internal/agent/
func TestNetlinkAddUsesScopeHostAndNormalizesGlobalCopy(t *testing.T) {
	link := &netlink.Dummy{Name: "foiptest1"}
	if err := netlink.LinkAdd(link); err != nil {
		skipWithoutNetAdmin(t, err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(link) })
	addr := netip.MustParseAddr("192.0.2.20")
	scopes := func() []int {
		list, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			t.Fatal(err)
		}
		var out []int
		for _, a := range list {
			if ip, _ := netip.AddrFromSlice(a.IP); ip.Unmap() == addr {
				out = append(out, a.Scope)
			}
		}
		return out
	}

	// An older agent added it with scope global.
	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: &net.IPNet{IP: net.IP(addr.AsSlice()), Mask: net.CIDRMask(32, 32)}}); err != nil {
		t.Fatal(err)
	}
	n := Netlink{}
	changed, err := n.Normalize("foiptest1", addr)
	if err != nil || !changed {
		t.Fatalf("Normalize = %v, %v; want true, nil", changed, err)
	}
	if got := scopes(); !slices.Equal(got, []int{unix.RT_SCOPE_HOST}) {
		t.Fatalf("scopes after Normalize = %v, want [host]", got)
	}
	if changed, err := n.Normalize("foiptest1", addr); err != nil || changed {
		t.Fatalf("second Normalize = %v, %v; want false, nil", changed, err)
	}
	if err := n.Remove("foiptest1", addr); err != nil {
		t.Fatal(err)
	}
	if err := n.Add("foiptest1", addr); err != nil {
		t.Fatal(err)
	}
	if got := scopes(); !slices.Equal(got, []int{unix.RT_SCOPE_HOST}) {
		t.Fatalf("scopes after Add = %v, want [host]", got)
	}
}

// Needs CAP_NET_ADMIN. The kernel ignores scope for IPv6, so Normalize must not rewrite a
// conforming /128 on every reconcile.
func TestNetlinkNormalizeLeavesIPv6Alone(t *testing.T) {
	link := &netlink.Dummy{Name: "foiptest2"}
	if err := netlink.LinkAdd(link); err != nil {
		skipWithoutNetAdmin(t, err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(link) })
	addr := netip.MustParseAddr("2001:db8::20")
	n := Netlink{}
	if err := n.Add("foiptest2", addr); err != nil {
		t.Fatal(err)
	}
	if changed, err := n.Normalize("foiptest2", addr); err != nil || changed {
		t.Fatalf("Normalize = %v, %v; want false, nil", changed, err)
	}
	if got, _ := n.Addresses("foiptest2"); !slices.Contains(got, addr) {
		t.Fatalf("address not present: %v", got)
	}
}
