package v1

import (
	"math/rand"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestAccessChanges(t *testing.T) {
	l := func(s ...string) []string { return s }
	const deny, allow = UnknownCountryDeny, UnknownCountryAllow
	for name, c := range map[string]struct {
		cur, next *AccessRules
		lost      []string
		weaker    []string
	}{
		"nothing before":       {nil, &AccessRules{AllowIPs: l("0.0.0.0/1", "128.0.0.0/1")}, nil, nil},
		"gone":                 {&AccessRules{DenyIPs: l("10.0.0.1")}, nil, l("access"), nil},
		"the same, other text": {&AccessRules{AllowIPs: l("10.0.0.0/8")}, &AccessRules{AllowIPs: l("10.128.0.0/9", "10.0.0.0/9")}, nil, nil},
		"narrower":             {&AccessRules{AllowIPs: l("10.0.0.0/8")}, &AccessRules{AllowIPs: l("10.1.0.0/16")}, nil, nil},
		"every IPv4 address":   {&AccessRules{AllowIPs: l("10.0.0.0/8")}, &AccessRules{AllowIPs: l("0.0.0.0/1", "128.0.0.0/1")}, l("access.allow_ips"), nil},
		"every public address": {&AccessRules{AllowIPs: l("10.0.0.0/8")}, &AccessRules{AllowIPs: l("0.0.0.0/1", "128.0.0.0/2", "192.0.0.0/3")}, l("access.allow_ips"), nil},
		"every IPv6 address":   {&AccessRules{AllowIPs: l("10.0.0.0/8")}, &AccessRules{AllowIPs: l("::/1", "8000::/1")}, l("access.allow_ips"), nil},
		"exceptions for all":   {&AccessRules{AllowCountries: l("DE"), UnknownCountry: deny}, &AccessRules{AllowCountries: l("DE"), UnknownCountry: deny, AllowIPs: l("0.0.0.0/1", "128.0.0.0/1")}, l("access.allow_ips"), nil},
		"was open before":      {&AccessRules{DenyIPs: l("10.0.0.1")}, &AccessRules{DenyIPs: l("10.0.0.1"), AllowIPs: l("0.0.0.0/1", "128.0.0.0/1")}, nil, nil},
		"was everyone before":  {&AccessRules{AllowIPs: l("0.0.0.0/1", "128.0.0.0/1")}, &AccessRules{AllowIPs: l("0.0.0.0/2", "64.0.0.0/2", "128.0.0.0/1")}, nil, nil},
		"half the internet":    {&AccessRules{AllowIPs: l("10.0.0.0/8")}, &AccessRules{AllowIPs: l("0.0.0.0/1")}, nil, l("access.allow_ips now also lets in 0.0.0.0/5, 8.0.0.0/7, 11.0.0.0/8, 12.0.0.0/6, 16.0.0.0/4, 32.0.0.0/3, 64.0.0.0/2")},
		"one address more":     {&AccessRules{AllowIPs: l("10.0.0.0/8")}, &AccessRules{AllowIPs: l("10.0.0.0/8", "2001:db8::1")}, nil, l("access.allow_ips now also lets in 2001:db8::1")},
		"allowed but denied":   {&AccessRules{AllowIPs: l("10.0.0.0/8"), DenyIPs: l("11.0.0.0/8")}, &AccessRules{AllowIPs: l("10.0.0.0/7"), DenyIPs: l("11.0.0.0/8")}, nil, nil},
		"denied less":          {&AccessRules{DenyIPs: l("10.0.0.0/8", "192.0.2.1")}, &AccessRules{DenyIPs: l("10.0.0.0/9")}, nil, l("access.deny_ips no longer refuses 10.128.0.0/9, 192.0.2.1")},
		"denied, not allowed":  {&AccessRules{AllowIPs: l("198.51.100.1"), DenyIPs: l("192.0.2.1", "192.0.2.2")}, &AccessRules{AllowIPs: l("198.51.100.1"), DenyIPs: l("192.0.2.1")}, nil, nil},
		"countries more": {&AccessRules{AllowCountries: l("DE"), UnknownCountry: deny}, &AccessRules{AllowCountries: l("DE", "FR"), UnknownCountry: allow}, nil,
			l("access.allow_countries now also lets in FR", "access.unknown_country now lets in addresses whose country is not known")},
		"countries fewer":       {&AccessRules{DenyCountries: l("DE", "FR"), UnknownCountry: allow}, &AccessRules{DenyCountries: l("FR"), UnknownCountry: allow}, nil, l("access.deny_countries no longer refuses DE")},
		"country rules tighter": {&AccessRules{AllowCountries: l("DE", "FR"), UnknownCountry: allow}, &AccessRules{AllowCountries: l("FR"), UnknownCountry: deny}, nil, nil},
		"list to exceptions": {&AccessRules{AllowIPs: l("10.0.0.0/8")}, &AccessRules{AllowIPs: l("10.0.0.0/8"), DenyCountries: l("FR"), UnknownCountry: allow}, l("access.allow_ips"),
			l("access.deny_countries now also lets in addresses outside access.allow_ips, from every country except FR", "access.unknown_country now lets in addresses whose country is not known")},
	} {
		if got := LostAccess(c.cur, c.next); !slices.Equal(got, c.lost) {
			t.Errorf("%s: lost %q, want %q", name, got, c.lost)
		}
		var got []string
		for _, w := range WeakerAccess(c.cur, c.next) {
			if !strings.HasPrefix(w.Text, w.Field+" ") {
				t.Errorf("%s: %+v", name, w)
			}
			got = append(got, w.Text)
		}
		if !slices.Equal(got, c.weaker) {
			t.Errorf("%s: weaker %q, want %q", name, got, c.weaker)
		}
	}
}

// TestAccessRangesAgainstPrefixes: the set arithmetic agrees with looking
// at every address of a small block.
func TestAccessRangesAgainstPrefixes(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	random := func() (out []string) {
		for range rnd.Intn(6) {
			a := netip.AddrFrom4([4]byte{192, 0, 2, byte(rnd.Intn(256))})
			out = append(out, netip.PrefixFrom(a, 25+rnd.Intn(8)).Masked().String())
		}
		return out
	}
	in := func(list []string, a netip.Addr) bool {
		return slices.ContainsFunc(list, func(s string) bool { return netip.MustParsePrefix(s).Contains(a) })
	}
	for range 2000 {
		a, b := random(), random()
		diff := without(accessRanges(a), accessRanges(b))
		for i := range 256 {
			x := netip.AddrFrom4([4]byte{192, 0, 2, byte(i)})
			got := slices.ContainsFunc(diff, func(r addrRange) bool { return r.lo.Compare(x) <= 0 && x.Compare(r.hi) <= 0 })
			if want := in(a, x) && !in(b, x); got != want {
				t.Fatalf("%v without %v: %s %v", a, b, x, got)
			}
		}
	}
}
