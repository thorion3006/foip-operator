package agent

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Interfaces manipulates addresses on one host interface.
type Interfaces interface {
	// Resolve returns the interface name for a MAC, or the default-route interface of the family when mac is empty.
	Resolve(mac string, v6 bool) (string, error)
	// Addresses returns the addresses on the interface.
	Addresses(link string) ([]netip.Addr, error)
	// Add adds addr as a host route address (/32 or /128, scope host).
	Add(link string, addr netip.Addr) error
	// Normalize rewrites a present addr that is not in Add's form (for example added by an
	// older agent with scope global, or by hand with another prefix). It reports whether it did.
	Normalize(link string, addr netip.Addr) (bool, error)
	// Remove removes addr.
	Remove(link string, addr netip.Addr) error
}

// Netlink is the real Interfaces implementation.
type Netlink struct{}

// Resolve implements Interfaces.
func (Netlink) Resolve(mac string, v6 bool) (string, error) {
	if mac != "" {
		links, err := netlink.LinkList()
		if err != nil {
			return "", fmt.Errorf("listing interfaces: %w", err)
		}
		for _, l := range links {
			if strings.EqualFold(l.Attrs().HardwareAddr.String(), mac) {
				return l.Attrs().Name, nil
			}
		}
		return "", fmt.Errorf("no interface with MAC %s", mac)
	}
	family := netlink.FAMILY_V4
	if v6 {
		family = netlink.FAMILY_V6
	}
	routes, err := netlink.RouteList(nil, family)
	if err != nil {
		return "", fmt.Errorf("listing routes: %w", err)
	}
	for _, r := range routes {
		if (r.Dst == nil || r.Dst.IP.IsUnspecified()) && r.LinkIndex > 0 {
			l, err := netlink.LinkByIndex(r.LinkIndex)
			if err != nil {
				return "", err
			}
			return l.Attrs().Name, nil
		}
	}
	return "", fmt.Errorf("no default route; set the node annotation foip.noshoes.xyz/primary-mac")
}

// Addresses implements Interfaces.
func (Netlink) Addresses(name string) ([]netip.Addr, error) {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return nil, err
	}
	list, err := netlink.AddrList(l, netlink.FAMILY_ALL)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(list))
	for _, a := range list {
		if ip, ok := netip.AddrFromSlice(a.IP); ok {
			out = append(out, ip.Unmap())
		}
	}
	return out, nil
}

func hostAddr(addr netip.Addr) *netlink.Addr {
	bits := 32
	if addr.Is6() {
		bits = 128
	}
	// Scope host (IPv4; the kernel ignores it for IPv6): the address is delivered locally but is
	// never a source address for outbound traffic, and node agents that publish addresses (Talos
	// discovery, which feeds KubePrism, skips scope >= link) do not advertise it.
	a := &netlink.Addr{IPNet: &net.IPNet{IP: net.IP(addr.AsSlice()), Mask: net.CIDRMask(bits, bits)}, Scope: unix.RT_SCOPE_HOST}
	if addr.Is6() {
		// No duplicate address detection: the address is routed to us, and DAD would delay it.
		a.Flags = unix.IFA_F_NODAD
	}
	return a
}

// Add implements Interfaces.
func (n Netlink) Add(name string, addr netip.Addr) error {
	_, err := n.Normalize(name, addr)
	return err
}

// conforms reports whether a configured address is in hostAddr's form. The kernel derives an
// IPv6 address's scope from the address itself and ignores the requested one, so only IPv4
// can be scope host; checking IPv6 scope would rewrite the address on every reconcile.
func conforms(a netlink.Addr) bool {
	ones, bits := a.Mask.Size()
	if ones != bits {
		return false
	}
	return bits == 128 || a.Scope == unix.RT_SCOPE_HOST
}

// Normalize implements Interfaces. It also adds addr when it is absent: every entry of addr
// that is not in hostAddr's form is deleted, then the host-scoped /32 or /128 is added.
func (Netlink) Normalize(name string, addr netip.Addr) (bool, error) {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return false, err
	}
	list, err := netlink.AddrList(l, netlink.FAMILY_ALL)
	if err != nil {
		return false, err
	}
	ok, changed := false, false
	for _, a := range list {
		ip, valid := netip.AddrFromSlice(a.IP)
		if !valid || ip.Unmap() != addr {
			continue
		}
		if conforms(a) {
			ok = true
			continue
		}
		// The kernel keys addresses by prefix, so a /32 scope-global copy must go before the
		// host-scoped one can be added. Incoming traffic pauses for the gap (microseconds).
		if err := netlink.AddrDel(l, &a); err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
			return changed, err
		}
		changed = true
	}
	if ok {
		return changed, nil
	}
	if err := netlink.AddrAdd(l, hostAddr(addr)); err != nil && !errors.Is(err, unix.EEXIST) {
		return changed, err
	}
	return true, nil
}

// Remove implements Interfaces.
func (Netlink) Remove(name string, addr netip.Addr) error {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return err
	}
	// Delete every configured entry of the address with its actual prefix: it may
	// have been added by hand with a prefix other than /32 or /128.
	list, err := netlink.AddrList(l, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	for _, a := range list {
		ip, ok := netip.AddrFromSlice(a.IP)
		if !ok || ip.Unmap() != addr {
			continue
		}
		if err := netlink.AddrDel(l, &a); err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
			return err
		}
	}
	return nil
}
