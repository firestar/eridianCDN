package v1

import (
	"net/netip"
	"strings"
)

// Controller egress addresses (card PD2, contract v37): the controller is
// private and only dials out, so new cloud servers open SSH/WinRM and
// their node control listener only to the addresses the controller's
// outbound connections come from.

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// ParseEgressAddress parses an egress address: an IP address (taken as a
// single-address prefix, /32 or /128) or a CIDR. The prefix is masked.
func ParseEgressAddress(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if p, err := netip.ParsePrefix(s); err == nil {
		if p.Addr().Is4In6() {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		if p.Bits() < 8 {
			return netip.Prefix{}, Errorf(CodeInvalidArgument, "%s is too wide: the managed firewall opens SSH/WinRM to it (at least /8 or /32 for one address)", s)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Prefix{}, Errorf(CodeInvalidArgument, "%q is not an IP address or CIDR", s)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// PublicPrefix reports whether p's addresses are routable on the
// internet (not loopback, RFC 1918 / unique local, link-local, CGNAT
// 100.64/10, unspecified or multicast).
func PublicPrefix(p netip.Prefix) bool {
	a := p.Addr()
	switch {
	case !a.IsValid(), a.IsLoopback(), a.IsPrivate(), a.IsLinkLocalUnicast(), a.IsUnspecified(), a.IsMulticast(),
		a.Is4() && sharedAddressSpace.Contains(a):
		return false
	}
	return true
}
