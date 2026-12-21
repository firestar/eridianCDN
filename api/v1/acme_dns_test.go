package v1

import (
	"strings"
	"testing"
)

// Card PD5 contract (v40).
func TestDNSProviderRequestDecode(t *testing.T) {
	ref := NewID(PrefixStoredCredential)
	var r DNSProviderRequest
	body := `{"schema":"eridian.dns_provider_request/v1","name":"bind","kind":"rfc2136","auth_ref":"` + ref +
		`","zones":["Example.NET."],"settings":{"server":"ns1.example.net","tsig_key_name":"Acme-Update."}}`
	if err := Decode([]byte(body), SchemaDNSProviderRequest, &r); err != nil {
		t.Fatal(err)
	}
	if r.Zones[0] != "example.net" || r.Settings.Server != "ns1.example.net:53" || r.Settings.TSIGAlgorithm != "hmac-sha256" || r.Settings.TSIGKeyName != "acme-update" {
		t.Fatalf("not normalized: %+v", r)
	}
	bad := map[string]string{
		"kind":            `"kind":"bogus"`,
		"settings.server": `"settings":{"server":"ns1.example.net","tsig_key_name":"k","hosted_zone_id":"Z1"}`,
		"auth_ref":        `"auth_ref":"nope"`,
		"zones[0]":        `"zones":["localhost"]`,
	}
	for field, patch := range bad {
		doc := map[string]string{"kind": `"kind":"rfc2136"`, "auth_ref": `"auth_ref":"` + ref + `"`, "zones": `"zones":["example.net"]`,
			"settings": `"settings":{"server":"ns1.example.net","tsig_key_name":"k"}`}
		key, _, _ := strings.Cut(field, ".")
		key, _, _ = strings.Cut(key, "[")
		doc[key] = patch
		js := `{"schema":"eridian.dns_provider_request/v1","name":"x",` + doc["kind"] + "," + doc["auth_ref"] + "," + doc["zones"] + "," + doc["settings"] + "}"
		var r DNSProviderRequest
		err := Decode([]byte(js), SchemaDNSProviderRequest, &r)
		if err == nil {
			t.Fatalf("%s: accepted %s", field, js)
		}
		if f := err.(*Error).Field; !strings.HasPrefix(f, key) {
			t.Errorf("%s: field %q (%v)", field, f, err)
		}
	}
}

func TestCertificateChallenges(t *testing.T) {
	p := NewID(PrefixDNSProvider)
	req := func(domains []string, ch ...CertificateChallenge) error {
		r := CertificateRequest{Schema: SchemaCertificateRequest, Name: "c", Source: CertificateManaged, Domains: domains, Challenges: ch}
		return r.Validate()
	}
	if err := req([]string{"*.example.com"}); err == nil || !strings.Contains(err.Error(), "dns-01") {
		t.Fatalf("wildcard over http-01: %v", err)
	}
	if err := req([]string{"*.example.com", "example.com"}, CertificateChallenge{Domain: "*.EXAMPLE.com", Type: ChallengeDNS01, DNSProviderID: p}); err != nil {
		t.Fatal(err)
	}
	if err := req([]string{"a.example.com"}, CertificateChallenge{Domain: "a.example.com", Type: ChallengeHTTP01, DNSProviderID: p}); err == nil {
		t.Fatal("http-01 with a provider")
	}
	if err := req([]string{"a.example.com"}, CertificateChallenge{Domain: "a.example.com", Type: "tls-alpn-01"}); err == nil {
		t.Fatal("unknown type")
	}
	got := NormalizeChallenges([]CertificateChallenge{{Domain: "b.example.com", Type: ChallengeDNS01, DNSProviderID: p}, {Domain: "a.example.com", Type: ChallengeHTTP01}},
		[]string{"a.example.com", "b.example.com"})
	if len(got) != 1 || got[0].Domain != "b.example.com" {
		t.Fatalf("normalize: %+v", got)
	}
	if ZoneFor([]string{"example.com", "eu.example.com"}, "*.x.eu.example.com") != "eu.example.com" || ZoneFor([]string{"example.com"}, "notexample.com") != "" {
		t.Fatal("ZoneFor")
	}
	if ACMERecordName("*.Example.com") != "_acme-challenge.example.com" {
		t.Fatal("record name")
	}
}
