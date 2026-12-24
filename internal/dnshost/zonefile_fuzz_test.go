package dnshost

import (
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// FuzzZoneFile (card D8) feeds arbitrary text to the zone file parser: it
// must not panic, report at most maxZoneFileErrors errors, return only
// normalized sets of the domain, and its sets must survive an export and
// a second parse unchanged (contract 5.2: export then import is a no-op),
// so text in TXT values can never turn into zone file directives.
func FuzzZoneFile(f *testing.F) {
	for _, s := range []string{
		"$ORIGIN example.com.\n$TTL 3600\n@ IN SOA ns1 host 1 2 3 4 5\n@ IN NS ns1.example.net.\nwww 300 IN A 192.0.2.1\n",
		"@ MX 10 mail\n  MX 20 mail2.example.net.\nmail A 192.0.2.25\n",
		"@ TXT \"v=spf1 -all\" \"second\"\n_dmarc TXT ( \"v=DMARC1;\" \"p=none\" ) ; comment\n",
		"t TXT \"a \\\"quoted\\\" \\\\ \\059 ;$INCLUDE /etc/passwd\"\n",
		"_sip._tcp SRV 10 5 5060 sip\n@ CAA 0 issue \"letsencrypt.org\"\n*.preview A 192.0.2.9\n",
		"$INCLUDE /etc/passwd\n$GENERATE 1-10 h$ A 192.0.2.$\nx CH TXT \"y\"\n",
		"lab NS ns1.example.net.\nhost.lab A 192.0.2.2\n@ ALIAS target.example.net.\n",
		"a 1h30m A 192.0.2.3\nb 2w A 192.0.2.4\nc 5 A 192.0.2.5\n",
		"\\065\\066 A 192.0.2.6\nxn--bcher-kva AAAA 2001:db8::1\n",
		"( unbalanced\n) )\n\"unterminated\n",
	} {
		f.Add(s)
	}
	dom := &apiv1.DNSDomain{Name: "example.com", Backend: apiv1.DNSBackendEridian}
	f.Fuzz(func(t *testing.T, content string) {
		if len(content) > 1<<16 {
			return
		}
		p := parseZoneFile(content, dom.Name, true)
		if len(p.errs) > maxZoneFileErrors || len(p.skipped) > apiv1.MaxDNSWarnings {
			t.Fatalf("%d errors, %d skipped", len(p.errs), len(p.skipped))
		}
		for _, s := range p.sets {
			c := s
			if err := apiv1.NormalizeRecordSet(&c, dom.Name, true); err != nil {
				t.Fatalf("set %s/%s not normalized: %v", s.Name, s.Type, err)
			}
			if !slices.Equal(c.Values, s.Values) || c.Name != s.Name || c.TTL != s.TTL {
				t.Fatalf("set %s/%s changes when normalized again: %+v -> %+v", s.Name, s.Type, s, c)
			}
		}
		text := exportZone(dom, p.sets, time.Unix(0, 0))
		q := parseZoneFile(text, dom.Name, true)
		if len(q.errs) > 0 {
			t.Fatalf("export does not parse: %v\n%s", q.errs, text)
		}
		if len(q.sets) != len(p.sets) {
			t.Fatalf("export has %d sets, parsed %d\n%s", len(q.sets), len(p.sets), text)
		}
		for i := range p.sets {
			a, b := p.sets[i], q.sets[i]
			ttlSame := a.TTL == b.TTL || (a.TTL == 0 && b.TTL == dom.EffectiveTTL())
			if a.Name != b.Name || a.Type != b.Type || !ttlSame || !slices.Equal(a.Values, b.Values) {
				t.Fatalf("round trip changed %+v into %+v\n%s", a, b, text)
			}
		}
		for _, l := range strings.Split(text, "\n") {
			if strings.HasPrefix(l, "$") && !strings.HasPrefix(l, "$ORIGIN example.com.") && !strings.HasPrefix(l, "$TTL ") {
				t.Fatalf("export has a directive line %q", l)
			}
		}
	})
}
