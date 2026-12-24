package v1

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPunycodeVectors(t *testing.T) {
	// RFC 3492 section 7.1 and common IDNs.
	for _, c := range []struct{ u, a string }{
		{"bücher.example", "xn--bcher-kva.example"},
		{"münchen.de", "xn--mnchen-3ya.de"},
		{"日本.jp", "xn--wgv71a.jp"},
		{"ドメイン名例.jp", "xn--eckwd4c7cu47r2wf.jp"},
		{"straße.de", "xn--strae-oqa.de"}, // non-transitional: ß kept
		{"Bücher.Example.", "xn--bcher-kva.example"},
		{"www.пример.рф", "www.xn--e1afmkfd.xn--p1ai"},
	} {
		a, err := ToASCIIName(c.u)
		if err != nil || a != c.a {
			t.Errorf("ToASCIIName(%q) = %q, %v; want %q", c.u, a, err, c.a)
			continue
		}
		if err := ValidateDNSName(a, NameHost); err != nil {
			t.Errorf("ValidateDNSName(%q): %v", a, err)
		}
		if u := ToUnicodeName(a); u != strings.TrimSuffix(strings.ToLower(c.u), ".") {
			t.Errorf("ToUnicodeName(%q) = %q", a, u)
		}
	}
	for _, bad := range []string{"a b.example", "☃.example", "x\x00.example", "é\u200b.example", "é b.example"} {
		if _, err := NormalizeDNSName(bad, NameHost); err == nil {
			t.Errorf("NormalizeDNSName(%q) accepted", bad)
		}
	}
	// Invalid A-labels are refused by validation: empty, trailing hyphen,
	// a control character (U+0080), uppercase.
	for _, bad := range []string{"xn--.example", "xn--abc-.example", "xn--a.example", "xn--BCHER-KVA.example"} {
		if err := ValidateDNSName(bad, NameHost); err == nil {
			t.Errorf("ValidateDNSName(%q) accepted", bad)
		}
	}
}
func TestPunycodeRoundTrip(t *testing.T) {
	for _, s := range []string{"ü", "ñandú", "中文", "κόσμε", "a-b-ç", "ééééééééééééééééé", "٣"} {
		enc, err := punyEncode(s)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := punyDecode(enc)
		if err != nil || dec != s {
			t.Errorf("%q -> %q -> %q, %v", s, enc, dec, err)
		}
	}
}

func FuzzPunycodeDecode(f *testing.F) {
	for _, s := range []string{"bcher-kva", "wgv71a", "", "-", "a-", "99999999999"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		u, err := punyDecode(s)
		if err != nil {
			return
		}
		if !utf8.ValidString(u) {
			t.Fatalf("invalid UTF-8 from %q", s)
		}
		if enc, _ := punyEncode(u); enc != s {
			t.Fatalf("not canonical: %q -> %q -> %q", s, u, enc)
		}
	})
}

func TestValidateDNSName(t *testing.T) {
	long := strings.Repeat("a", 63)
	for _, c := range []struct {
		name string
		rule NameRule
		ok   bool
	}{
		{"example.com", NameHost, true},
		{"a-b.example.com", NameHost, true},
		{"_dmarc.example.com", NameHost, false},
		{"_dmarc.example.com", NameTarget, true},
		{"_sip._tcp.example.com", NameOwner, true},
		{"*.example.com", NameOwner, true},
		{"*.example.com", NameTarget, false},
		{"a.*.example.com", NameOwner, false},
		{"*a.example.com", NameOwner, false},
		{"-a.example.com", NameHost, false},
		{"a-.example.com", NameHost, false},
		{"Example.com", NameHost, false},
		{"a..example.com", NameHost, false},
		{"example.123", NameHost, false},
		{"1.2.3.4", NameHost, false},
		{long + ".com", NameHost, true},
		{long + "a.com", NameHost, false},
		{strings.Repeat(long+".", 4) + "com", NameHost, false},
		{"exa mple.com", NameHost, false},
		{"", NameHost, false},
	} {
		err := ValidateDNSName(c.name, c.rule)
		if (err == nil) != c.ok {
			t.Errorf("ValidateDNSName(%q, %d) = %v, want ok=%v", c.name, c.rule, err, c.ok)
		}
	}
}

func TestNormalizeRecordName(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "@"},
		{"@", "@"},
		{"www", "www"},
		{"WWW", "www"},
		{"www.example.com", "www"},  // typed in full: absolute
		{"www.example.com.", "www"}, // absolute with dot
		{"example.com.", "@"},
		{"example.com", "@"},
		{"*.cdn", "*.cdn"},
		{"_dmarc", "_dmarc"},
		{"bücher", "xn--bcher-kva"},
		{"a.b", "a.b"},
	} {
		got, err := NormalizeRecordName(c.in, "example.com")
		if err != nil || got != c.want {
			t.Errorf("NormalizeRecordName(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"www.other.org.", "a..b", "*.", "a.*", "-x", strings.Repeat("a.", 125) + "a"} {
		if _, err := NormalizeRecordName(bad, "example.com"); err == nil {
			t.Errorf("NormalizeRecordName(%q) accepted", bad)
		}
	}
	if rel, ok := RelativeName("a.example.com", "example.com"); !ok || rel != "a" {
		t.Error("RelativeName")
	}
	if _, ok := RelativeName("aexample.com", "example.com"); ok {
		t.Error("RelativeName matched a suffix that is not a label")
	}
}

func TestRecordValues(t *testing.T) {
	for _, c := range []struct {
		t        RecordType
		in, want string
	}{
		{RecordA, " 192.0.2.10 ", "192.0.2.10"},
		{RecordAAAA, "2001:DB8:0:0::10", "2001:db8::10"},
		{RecordAAAA, "::ffff:192.0.2.1", "::ffff:192.0.2.1"},
		{RecordCNAME, "Target.Example.NET.", "target.example.net"},
		{RecordCNAME, "s1._domainkey.example.net", "s1._domainkey.example.net"},
		{RecordALIAS, "lb.example.net", "lb.example.net"},
		{RecordNS, "ns1.example.net.", "ns1.example.net"},
		{RecordMX, "10  mail.example.com.", "10 mail.example.com"},
		{RecordMX, "0 .", "0 ."},
		{RecordTXT, " v=spf1 -all ", " v=spf1 -all "},
		{RecordTXT, "", ""},
		{RecordTXT, "tab\there", "tab\there"},
		{RecordSRV, "10 5 5060 sip.example.com.", "10 5 5060 sip.example.com"},
		{RecordSRV, "0 0 0 .", "0 0 0 ."},
		{RecordCAA, `0 issue "letsencrypt.org"`, `0 issue "letsencrypt.org"`},
		{RecordCAA, `128 ISSUEWILD ";"`, `128 issuewild ";"`},
		{RecordCAA, `0 iodef mailto:sec@example.com`, `0 iodef "mailto:sec@example.com"`},
		{RecordCAA, "0\tissue\t\"letsencrypt.org\"", `0 issue "letsencrypt.org"`},
	} {
		got, err := NormalizeRecordValue(c.t, c.in)
		if err != nil || got != c.want {
			t.Errorf("%s %q = %q, %v; want %q", c.t, c.in, got, err, c.want)
		}
	}
	for _, c := range []struct {
		t  RecordType
		in string
	}{
		{RecordA, "2001:db8::1"},
		{RecordA, "192.0.2.300"},
		{RecordA, "fe80::1%eth0"},
		{RecordAAAA, "192.0.2.1"},
		{RecordCNAME, "localhost"},
		{RecordCNAME, "*.example.com"},
		{RecordNS, "_ns.example.com"},
		{RecordMX, "mail.example.com"},
		{RecordMX, "70000 mail.example.com"},
		{RecordMX, "10 ."},
		{RecordTXT, strings.Repeat("x", MaxTXTValueBytes+1)},
		{RecordTXT, "bell\a"},
		{RecordTXT, "\xff"},
		{RecordSRV, "10 5 sip.example.com"},
		{RecordSRV, "10 5 99999 sip.example.com"},
		{RecordCAA, `0 foo "x"`},
		{RecordCAA, `256 issue "x"`},
		{RecordCAA, `0 issue "a\"b"`},
		{RecordCAA, "0 issue \"é\""},
		{"SOA", "x"},
	} {
		if _, err := NormalizeRecordValue(c.t, c.in); err == nil {
			t.Errorf("%s %q accepted", c.t, c.in)
		}
	}
}

func TestTXTChunks(t *testing.T) {
	if c := TXTChunks(""); len(c) != 1 || c[0] != "" {
		t.Errorf("empty: %q", c)
	}
	long := strings.Repeat("a", 600)
	c := TXTChunks(long)
	if len(c) != 3 || len(c[0]) != 255 || len(c[1]) != 255 || len(c[2]) != 90 || strings.Join(c, "") != long {
		t.Errorf("600 bytes: %d chunks", len(c))
	}
	// Never inside a character.
	u := strings.Repeat("a", 254) + "é" + "b"
	c = TXTChunks(u)
	if len(c) != 2 || len(c[0]) != 254 || !utf8.ValidString(c[0]) || !utf8.ValidString(c[1]) || strings.Join(c, "") != u {
		t.Errorf("split inside a character: %q", c)
	}
	for _, s := range c {
		if len(s) > 255 {
			t.Error("chunk too long")
		}
	}
}

func TestRecordSetWireSize(t *testing.T) {
	// "www.example.com" = 17 bytes on the wire; A = 4; header 10.
	if s := RecordSetWireSize("www.example.com", RecordA, []string{"192.0.2.1", "192.0.2.2"}); s != 2*(17+10+4) {
		t.Errorf("A: %d", s)
	}
	big := make([]string, 0, MaxRecordValues)
	for i := 0; i < MaxRecordValues; i++ {
		big = append(big, strings.Repeat("x", 250)+string(rune('a'+i%26)))
	}
	if RecordSetWireSize("t.example.com", RecordTXT, big) <= MaxRecordSetWireBytes {
		t.Error("100 long TXT values fit the bound")
	}
}

func TestRecordTypesAndTTL(t *testing.T) {
	if !slices.Contains(RecordTypes(), RecordALIAS) || RecordType("SOA").Valid() || RecordType("a").Valid() {
		t.Error("record types")
	}
	for ttl, ok := range map[int]bool{0: true, 30: true, 29: false, 604800: true, 604801: false, -1: false} {
		if (ValidateTTL(ttl) == nil) != ok {
			t.Errorf("ttl %d", ttl)
		}
	}
}
