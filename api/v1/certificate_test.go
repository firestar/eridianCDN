package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleCertificate() *Certificate {
	renew := t0.Add(60 * 24 * time.Hour)
	next := t0.Add(time.Hour)
	return &Certificate{Schema: SchemaCertificate, ID: fixedID(PrefixCertificate, 1), Name: "cdn-managed",
		Source: CertificateManaged, Domains: []string{"cdn.example.com", "static.example.com"}, CustomerID: fixedID(PrefixCustomer, 1),
		State: CertificateActive,
		Current: &CertificateVersion{Version: 2, Fingerprint: strings.Repeat("ab", 32), Serial: "04d2", Issuer: "Test ACME CA",
			DNSNames: []string{"cdn.example.com", "static.example.com"}, NotBefore: t0, NotAfter: t0.Add(90 * 24 * time.Hour),
			RenewAfter: &renew, InstalledAt: t0},
		Previous: &CertificateVersion{Version: 1, Fingerprint: strings.Repeat("cd", 32), Serial: "04d1", Issuer: "Test ACME CA",
			DNSNames: []string{"cdn.example.com", "static.example.com"}, NotBefore: t0.Add(-80 * 24 * time.Hour), NotAfter: t0.Add(10 * 24 * time.Hour),
			InstalledAt: t0.Add(-80 * 24 * time.Hour)},
		Renewal: &CertificateRenewal{LastAttemptAt: &t0, LastSuccessAt: &t0, NextAttemptAt: &next, Failures: 1,
			LastError: "acme: authorization for cdn.example.com failed"},
		Revision: 4}
}

func sampleTLSService() *Service {
	req := ServiceRequest{Schema: SchemaServiceRequest, Name: "site", Domains: []string{"cdn.example.com"},
		Listeners: []ListenerKind{ListenerHTTP, ListenerHTTPS}, Origin: ServiceOrigin{ShareID: fixedID(PrefixShare, 1)},
		Targets: ServiceTargets{SiteIDs: []string{fixedID(PrefixSite, 2)}},
		TLS:     &ServiceTLS{CertificateID: fixedID(PrefixCertificate, 1), RedirectHTTP: true, HTTP2: true, HTTP3: true}}
	s := req.Service(fixedID(PrefixService, 9), 2)
	return &s
}

func TestCertificateGolden(t *testing.T) {
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"certificate.json", SchemaCertificate, sampleCertificate(), func() any { return &Certificate{} }},
		{"certificate_request.json", SchemaCertificateRequest, &CertificateRequest{Schema: SchemaCertificateRequest,
			Name: "cdn-managed", Source: CertificateManaged, Domains: []string{"cdn.example.com"}}, func() any { return &CertificateRequest{} }},
		{"service_tls.json", SchemaService, sampleTLSService(), func() any { return &Service{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

func TestCertificateRequestValidation(t *testing.T) {
	ok := []CertificateRequest{
		{Schema: SchemaCertificateRequest, Name: "m", Source: CertificateManaged, Domains: []string{"a.example.com"}},
		{Schema: SchemaCertificateRequest, Name: "i", Source: CertificateImported, CertificatePEM: "x", PrivateKeyPEM: "y"},
	}
	for _, r := range ok {
		if err := r.Validate(); err != nil {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	bad := map[string]struct {
		r     CertificateRequest
		field string
	}{
		"no source":        {CertificateRequest{Name: "m", Domains: []string{"a.example.com"}}, "source"},
		"wildcard managed": {CertificateRequest{Name: "m", Source: CertificateManaged, Domains: []string{"*.example.com"}}, "domains[0]"},
		"no domains":       {CertificateRequest{Name: "m", Source: CertificateManaged}, "domains"},
		"dup domain":       {CertificateRequest{Name: "m", Source: CertificateManaged, Domains: []string{"a.example.com", "a.example.com"}}, "domains[1]"},
		"pem on managed":   {CertificateRequest{Name: "m", Source: CertificateManaged, Domains: []string{"a.example.com"}, CertificatePEM: "x"}, "certificate_pem"},
		"imported no key":  {CertificateRequest{Name: "i", Source: CertificateImported, CertificatePEM: "x"}, "private_key_pem"},
		"imported domains": {CertificateRequest{Name: "i", Source: CertificateImported, Domains: []string{"a.example.com"}, CertificatePEM: "x", PrivateKeyPEM: "y"}, "domains"},
		"ip domain":        {CertificateRequest{Name: "m", Source: CertificateManaged, Domains: []string{"10.0.0.1"}}, "domains[0]"},
		"bad customer":     {CertificateRequest{Name: "m", Source: CertificateManaged, Domains: []string{"a.example.com"}, CustomerID: "x"}, "customer_id"},
		"oversized pem":    {CertificateRequest{Name: "i", Source: CertificateImported, CertificatePEM: strings.Repeat("x", MaxCertificatePEM+1), PrivateKeyPEM: "y"}, "certificate_pem"},
		"bad name":         {CertificateRequest{Name: "has space", Source: CertificateManaged, Domains: []string{"a.example.com"}}, "name"},
	}
	for name, c := range bad {
		c.r.Schema = SchemaCertificateRequest
		err := c.r.Validate()
		if err == nil || err.(*Error).Field != c.field {
			t.Errorf("%s: got %v, want field %s", name, err, c.field)
		}
	}
}

func TestServiceTLSValidation(t *testing.T) {
	s := sampleTLSService()
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	s.Listeners = []ListenerKind{ListenerHTTPS}
	if err := s.Validate(); err == nil || err.(*Error).Field != "tls.redirect_http" {
		t.Fatalf("redirect without http listener: %v", err)
	}
	s.Listeners = []ListenerKind{ListenerHTTP}
	if err := s.Validate(); err == nil || err.(*Error).Field != "tls" {
		t.Fatalf("tls without https listener: %v", err)
	}
	s = sampleTLSService()
	s.TLS.CertificateID = "svc_x"
	if err := s.Validate(); err == nil || err.(*Error).Field != "tls.certificate_id" {
		t.Fatalf("bad certificate id: %v", err)
	}
	// An all-default TLS block normalizes away (no wire change).
	req := ServiceRequest{Schema: SchemaServiceRequest, Name: "x", Domains: []string{"x.example.com"},
		Listeners: []ListenerKind{ListenerHTTP}, Origin: ServiceOrigin{ShareID: fixedID(PrefixShare, 1)}, TLS: &ServiceTLS{}}
	if sv := req.Service(fixedID(PrefixService, 1), 1); sv.TLS != nil {
		t.Fatalf("empty tls kept: %+v", sv.TLS)
	}
}

func TestCertificateCovers(t *testing.T) {
	names := []string{"*.example.com", "Exact.Example.org"}
	for host, want := range map[string]bool{
		"a.example.com": true, "example.com": false, "a.b.example.com": false, "exact.example.org": true, "other.org": false,
	} {
		if got := CertificateCovers(names, host); got != want {
			t.Errorf("%s: got %v", host, got)
		}
	}
}

func TestSnapshotTLSValidation(t *testing.T) {
	good := NodeCertificate{CertificateID: fixedID(PrefixCertificate, 1), Version: 1, Fingerprint: strings.Repeat("0", 64),
		CertificatePEM: "c", PrivateKeyPEM: "k"}
	chal := NodeChallenge{Domain: "cdn.example.com", Token: strings.Repeat("A", 43), KeyAuthorization: strings.Repeat("A", 43) + ".thumb"}
	if err := validateNodeTLS([]NodeCertificate{good}, []NodeChallenge{chal}); err != nil {
		t.Fatal(err)
	}
	if err := validateNodeTLS([]NodeCertificate{good, good}, nil); err == nil {
		t.Fatal("duplicate certificate accepted")
	}
	bad := chal
	bad.Token = "../../etc/passwd"
	if err := validateNodeTLS(nil, []NodeChallenge{bad}); err == nil {
		t.Fatal("bad token accepted")
	}
	bad = chal
	bad.KeyAuthorization = "other.thumb"
	if err := validateNodeTLS(nil, []NodeChallenge{bad}); err == nil {
		t.Fatal("mismatched key authorization accepted")
	}
}
