package agent

import (
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/vishvananda/netlink"
)

// Needs CAP_NET_ADMIN, for example: unshare -rn go test ./internal/agent/
func TestNetlinkRemoveDeletesAnyPrefix(t *testing.T) {
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "foiptest0"}}
	if err := netlink.LinkAdd(link); err != nil {
		t.Skipf("cannot create a dummy link (needs NET_ADMIN): %v", err)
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
