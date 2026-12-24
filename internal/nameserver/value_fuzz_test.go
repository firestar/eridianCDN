package nameserver

import (
	"strings"
	"testing"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
)

// FuzzRecordValue (card D8) feeds arbitrary record values of every type
// through the path from the API to the wire: a value NormalizeRecordValue
// accepts must normalize to itself again, parse, become a record that
// packs and unpacks, and (TXT) reach the wire as exactly its bytes, in
// chunks of at most 255 bytes. So nothing an editor can store breaks
// answers or turns into other records.
func FuzzRecordValue(f *testing.F) {
	for _, s := range []struct {
		t apiv1.RecordType
		v string
	}{
		{apiv1.RecordA, "192.0.2.1"}, {apiv1.RecordAAAA, "2001:db8::1"}, {apiv1.RecordCNAME, "target.example.net."},
		{apiv1.RecordMX, "10 mail.example.com"}, {apiv1.RecordMX, "0 ."}, {apiv1.RecordTXT, `v=spf1 "quoted" \ ; $INCLUDE x`},
		{apiv1.RecordTXT, strings.Repeat("é", 300)}, {apiv1.RecordSRV, "10 5 5060 sip.example.com"}, {apiv1.RecordNS, "ns1.example.net"},
		{apiv1.RecordCAA, `0 issue "letsencrypt.org"`}, {apiv1.RecordCAA, `128 iodef "mailto:x@example.com"`}, {apiv1.RecordALIAS, "lb.example.net"},
	} {
		f.Add(string(s.t), s.v)
	}
	f.Fuzz(func(t *testing.T, typ, v string) {
		rt := apiv1.RecordType(typ)
		if !rt.Valid() || len(v) > 8192 {
			return
		}
		c, err := apiv1.NormalizeRecordValue(rt, v)
		if err != nil {
			return
		}
		c2, err := apiv1.NormalizeRecordValue(rt, c)
		if err != nil || c2 != c {
			t.Fatalf("%s %q normalizes to %q, then to %q (%v)", rt, v, c, c2, err)
		}
		d, err := apiv1.ParseRecordValue(rt, c)
		if err != nil {
			t.Fatalf("%s %q normalized but does not parse: %v", rt, c, err)
		}
		if rt == apiv1.RecordALIAS {
			return
		}
		rr, err := makeRR("x.example.com.", rt, 300, d)
		if err != nil {
			t.Fatalf("%s %q: %v", rt, c, err)
		}
		m := &dns.Msg{Answer: []dns.RR{rr}}
		b, err := m.Pack()
		if err != nil {
			t.Fatalf("%s %q does not pack: %v", rt, c, err)
		}
		var back dns.Msg
		if err := back.Unpack(b); err != nil || len(back.Answer) != 1 || back.Answer[0].Header().Rrtype != wireType(rt) {
			t.Fatalf("%s %q does not unpack as one record: %v %v", rt, c, err, back.Answer)
		}
		if rt == apiv1.RecordTXT {
			// The wire strings, read from the packed bytes.
			var wire []string
			off := len(b) - int(back.Answer[0].Header().Rdlength)
			for off < len(b) {
				n := int(b[off])
				if n > 255 || off+1+n > len(b) {
					t.Fatalf("bad TXT string at %d", off)
				}
				wire = append(wire, string(b[off+1:off+1+n]))
				off += 1 + n
			}
			if strings.Join(wire, "") != d.Text {
				t.Fatalf("TXT %q reached the wire as %q", d.Text, wire)
			}
		}
	})
}
