package v1

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// What a change of the access rules opens. Address lists are compared as
// sets of addresses: 0.0.0.0/1 and 128.0.0.0/1 are every IPv4 address.

// ReasonProtectionWeakened is the reason (problem detail "reason") of the
// preview warnings made from WeakerAccess.
const ReasonProtectionWeakened = "protection_weakened"

// AccessChange is one way in which new access rules let more in than the
// ones before.
type AccessChange struct {
	Field string // such as "access.allow_ips"
	Text  string // continues "this change weakens the protection: "
}

// LostAccess lists the fields of cur whose protection next no longer gives:
// "access" when the rules are gone, a list that was emptied, an allow list
// that lets everybody in, or one that new country rules turn into a list of
// exceptions.
func LostAccess(cur, next *AccessRules) []string {
	if cur == nil {
		return nil
	}
	if next == nil {
		return []string{"access"}
	}
	var out []string
	for _, l := range []struct {
		field    string
		was, now []string
	}{{"access.deny_ips", cur.DenyIPs, next.DenyIPs}, {"access.allow_ips", cur.AllowIPs, next.AllowIPs},
		{"access.allow_countries", cur.AllowCountries, next.AllowCountries}, {"access.deny_countries", cur.DenyCountries, next.DenyCountries}} {
		switch {
		case len(l.was) > 0 && len(l.now) == 0,
			// Without an allow list and country rules everybody was let in before.
			l.field == "access.allow_ips" && next.AllowsEveryone() && !cur.AllowsEveryone() && (len(l.was) > 0 || cur.Countries()),
			l.field == "access.allow_ips" && OpensAllowList(cur, next):
			out = append(out, l.field)
		}
	}
	return out
}

// OpensAllowList reports whether next adds country rules to an allow list
// that stood alone. Alone it refuses everybody else; with country rules it
// only lists exceptions to them, so whole countries come in.
func OpensAllowList(cur, next *AccessRules) bool {
	return cur != nil && next != nil && len(cur.AllowIPs) > 0 && !cur.Countries() && len(next.AllowIPs) > 0 && next.Countries()
}

// notPublic are the IPv4 blocks no visitor comes from over the internet: an
// allow list without them still lets everybody in.
var notPublic = accessRanges([]string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3"})

var (
	allIPv4 = []addrRange{{netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("255.255.255.255")}}
	allIPv6 = accessRanges([]string{"2000::/3"}) // public addresses
)

// AllowsEveryone reports whether the allow list covers every public IPv4 or
// every public IPv6 address.
func (a *AccessRules) AllowsEveryone() bool {
	if a == nil || len(a.AllowIPs) == 0 {
		return false
	}
	l := accessRanges(a.AllowIPs)
	return len(without(without(allIPv4, notPublic), l)) == 0 || len(without(allIPv6, l)) == 0
}

// WeakerAccess says what next lets in that cur refused, apart from what
// LostAccess lists.
func WeakerAccess(cur, next *AccessRules) []AccessChange {
	if cur == nil || next == nil {
		return nil
	}
	var out []AccessChange
	lost := LostAccess(cur, next)
	add := func(field, format string, a ...any) {
		if !slices.Contains(lost, field) {
			out = append(out, AccessChange{field, field + " " + fmt.Sprintf(format, a...)})
		}
	}
	denyWas, denyNow := accessRanges(cur.DenyIPs), accessRanges(next.DenyIPs)
	allowWas, allowNow := accessRanges(cur.AllowIPs), accessRanges(next.AllowIPs)
	open := without(denyWas, denyNow)
	if len(allowNow) > 0 && !next.Countries() { // the allow list still refuses the others
		open = without(open, without(open, allowNow))
	}
	if len(open) > 0 {
		add("access.deny_ips", "no longer refuses %s", rangesText(open))
	}
	if len(allowWas) > 0 || cur.Countries() {
		if open = without(without(without(allowNow, allowWas), denyWas), denyNow); len(open) > 0 {
			add("access.allow_ips", "now also lets in %s", rangesText(open))
		}
	}
	if !next.Countries() {
		return out
	}
	if !cur.Countries() {
		if len(allowWas) > 0 && len(allowNow) > 0 {
			if len(next.AllowCountries) > 0 {
				add("access.allow_countries", "now also lets in addresses outside access.allow_ips, from %s", listText(next.AllowCountries))
			} else {
				add("access.deny_countries", "now also lets in addresses outside access.allow_ips, from every country except %s", listText(next.DenyCountries))
			}
			if next.unknownAllowed() {
				add("access.unknown_country", "now lets in addresses whose country is not known")
			}
		}
		return out
	}
	minus := func(a, b []string) []string {
		return slices.DeleteFunc(slices.Clone(a), func(c string) bool { return slices.Contains(b, c) })
	}
	if len(cur.AllowCountries) > 0 {
		if l := minus(next.AllowCountries, cur.AllowCountries); len(l) > 0 {
			add("access.allow_countries", "now also lets in %s", listText(l))
		}
	} else if l := minus(cur.DenyCountries, next.DenyCountries); len(l) > 0 {
		add("access.deny_countries", "no longer refuses %s", listText(l))
	}
	if next.unknownAllowed() && !cur.unknownAllowed() {
		add("access.unknown_country", "now lets in addresses whose country is not known")
	}
	return out
}

func (a *AccessRules) unknownAllowed() bool {
	return a.UnknownCountry == UnknownCountryAllow || a.UnknownCountry == "" && len(a.DenyCountries) > 0
}

// addrRange is lo to hi, both included and of one family.
type addrRange struct{ lo, hi netip.Addr }

// accessRanges are the addresses of an address list: sorted, IPv4 first,
// and neither overlapping nor adjacent. Entries that are not valid are left
// out.
func accessRanges(list []string) []addrRange {
	var all []addrRange
	for _, s := range list {
		if p, err := ParseAccessIP(s); err == nil {
			all = append(all, addrRange{p.Masked().Addr(), lastAddr(p)})
		}
	}
	slices.SortFunc(all, func(a, b addrRange) int { return a.lo.Compare(b.lo) })
	var out []addrRange
	for _, r := range all {
		if n := len(out); n > 0 && out[n-1].hi.BitLen() == r.lo.BitLen() && (r.lo.Compare(out[n-1].hi) <= 0 || out[n-1].hi.Next() == r.lo) {
			if r.hi.Compare(out[n-1].hi) > 0 {
				out[n-1].hi = r.hi
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 0x80 >> (i % 8)
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

// without is a minus b.
func without(a, b []addrRange) []addrRange {
	var out []addrRange
	for _, r := range a {
		rest := true
		for _, x := range b {
			if x.hi.Compare(r.lo) < 0 || x.lo.BitLen() != r.lo.BitLen() {
				continue
			}
			if x.lo.Compare(r.hi) > 0 {
				break
			}
			if x.lo.Compare(r.lo) > 0 {
				out = append(out, addrRange{r.lo, x.lo.Prev()})
			}
			if x.hi.Compare(r.hi) >= 0 {
				rest = false
				break
			}
			r.lo = x.hi.Next()
		}
		if rest {
			out = append(out, r)
		}
	}
	return out
}

// rangesText names ranges as prefixes.
func rangesText(l []addrRange) string {
	var out []string
	for _, r := range l {
		for lo := r.lo; lo.IsValid() && lo.Compare(r.hi) <= 0; {
			bits := lo.BitLen()
			for bits > 0 {
				p := netip.PrefixFrom(lo, bits-1)
				if p.Masked().Addr() != lo || lastAddr(p).Compare(r.hi) > 0 {
					break
				}
				bits--
			}
			p := netip.PrefixFrom(lo, bits)
			if bits == lo.BitLen() {
				out = append(out, lo.String())
			} else {
				out = append(out, p.String())
			}
			lo = lastAddr(p).Next()
		}
	}
	return listText(out)
}

func listText(l []string) string {
	const shown = 8
	if len(l) > shown {
		return fmt.Sprintf("%s and %d more", strings.Join(l[:shown], ", "), len(l)-shown)
	}
	return strings.Join(l, ", ")
}
