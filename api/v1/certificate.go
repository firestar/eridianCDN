package v1

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// TLS certificates and listener options (card 27).
//
// A certificate (eridian.certificate/v1, resource "certificate") is either
// managed — issued and renewed by the controller over ACME, domain control
// proven with HTTP-01 challenges that the edges answer on their plain HTTP
// listener — or imported from PEM. Each keeps its active version (Current)
// and the one it replaced (Previous): a new version is activated only after
// it validated (key matches, chain parses, names cover every service using
// it, currently valid), a failed renewal never replaces the active version,
// and an operator can roll back to Previous.
//
// Services opt in with Service.TLS: certificate_id, redirect_http (the
// HTTP listener answers 308 to https), http2 and http3. Edges receive the
// referenced certificates' active versions, key included, in their
// ClusterSnapshot (NodeCertificate) over the mutual-TLS control stream; the
// controller keeps private keys encrypted at rest. Private keys never appear
// in API responses or audit events.

// Certificate schema identifiers.
const (
	SchemaCertificate        = "eridian.certificate/v1"
	SchemaCertificateRequest = "eridian.certificate_request/v1"
)

// Certificate resource kinds.
const (
	ResourceCertificate ResourceKind = "certificate"
	// ResourceCertificateKey holds one version's chain and encrypted
	// private key (ID "<certificate id>.<version>"); never served by the API.
	ResourceCertificateKey ResourceKind = "certificate_key"
	// ResourceACMEAccount is the controller's ACME account (ID "default").
	ResourceACMEAccount ResourceKind = "acme_account"
	// ResourceACMEChallenge is a pending HTTP-01 challenge (ID = token),
	// delivered to edges serving its domain.
	ResourceACMEChallenge ResourceKind = "acme_challenge"
)

// PrefixCertificate identifies certificates.
const PrefixCertificate = "crt"

// Certificate limits.
const (
	MaxCertificateDomains = 50
	MaxCertificatePEM     = 64 << 10
	// MaxNodeChallenges bounds the challenges in one snapshot.
	MaxNodeChallenges = 1000
)

// CertificateSource is how a certificate is obtained.
type CertificateSource string

const (
	CertificateManaged  CertificateSource = "managed"  // ACME, renewed by the controller
	CertificateImported CertificateSource = "imported" // PEM uploaded by an operator
)

// Valid reports whether s is a known source.
func (s CertificateSource) Valid() bool { return s == CertificateManaged || s == CertificateImported }

// CertificateState summarizes a certificate.
type CertificateState string

const (
	// CertificatePending: managed, not issued yet.
	CertificatePending CertificateState = "pending"
	// CertificateActive: a valid version is in use (renewal may be
	// failing: see Renewal).
	CertificateActive CertificateState = "active"
	// CertificateFailed: managed, issuance failed and no version exists.
	CertificateFailed CertificateState = "failed"
	// CertificateExpired: the active version is past not_after.
	CertificateExpired CertificateState = "expired"
)

// CertificateVersion describes one issued or imported certificate chain
// (public data only).
type CertificateVersion struct {
	Version int `json:"version"`
	// Fingerprint is the lowercase hex SHA-256 of the leaf certificate.
	Fingerprint string    `json:"fingerprint"`
	Serial      string    `json:"serial"`
	Issuer      string    `json:"issuer"`
	DNSNames    []string  `json:"dns_names"`
	NotBefore   time.Time `json:"not_before"`
	NotAfter    time.Time `json:"not_after"`
	// RenewAfter is when a managed certificate is renewed (a third of its
	// lifetime, at most 30 days, before not_after).
	RenewAfter  *time.Time `json:"renew_after,omitempty"`
	InstalledAt time.Time  `json:"installed_at"`
}

// CertificateRenewal is the issuance state of a managed certificate.
type CertificateRenewal struct {
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	// NextAttemptAt: no attempt before this time (backoff after failures,
	// hold after a rollback). Empty: as soon as due.
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	// Failures counts consecutive failed attempts.
	Failures  int    `json:"failures,omitempty"`
	LastError string `json:"last_error,omitempty"`
	// Requested: issue a new version at the next attempt even if the
	// current one is not due (POST .../renew, domain change).
	Requested bool `json:"requested,omitempty"`
}

// Certificate is a TLS certificate (eridian.certificate/v1).
type Certificate struct {
	Schema string            `json:"schema"`
	ID     string            `json:"id"` // crt_...
	Name   string            `json:"name"`
	Source CertificateSource `json:"source"`
	// Domains: managed — the names ordered (host names; one-label
	// wildcards with dns-01); imported — the active version's DNS names
	// (may include one-label wildcards).
	Domains    []string            `json:"domains"`
	CustomerID string              `json:"customer_id,omitempty"`
	State      CertificateState    `json:"state"`
	// Challenges (managed, card PD5 v40) choose each domain's ACME
	// challenge; domains not listed use http-01. Wildcards need dns-01.
	Challenges []CertificateChallenge `json:"challenges,omitempty"`
	Current    *CertificateVersion    `json:"current,omitempty"`
	// Previous is the version Current replaced (rollback target).
	Previous *CertificateVersion `json:"previous,omitempty"`
	// Renewal is set for managed certificates.
	Renewal  *CertificateRenewal `json:"renewal,omitempty"`
	Revision uint64              `json:"revision"`
}

// CertificateRequest creates or replaces a certificate
// (eridian.certificate_request/v1). Managed: name, domains. Imported:
// name, certificate_pem (leaf first, then intermediates) and
// private_key_pem; a PUT with new PEM installs a new version, a PUT with
// neither keeps the current one. The source of an existing certificate
// cannot change.
type CertificateRequest struct {
	Schema         string            `json:"schema"`
	Name           string            `json:"name"`
	Source         CertificateSource `json:"source"`
	Domains        []string          `json:"domains,omitempty"`
	CustomerID     string            `json:"customer_id,omitempty"`
	CertificatePEM string            `json:"certificate_pem,omitempty"`
	PrivateKeyPEM  string            `json:"private_key_pem,omitempty"`
	// Challenges (managed, v40): per-domain challenge; omitted domains
	// use http-01.
	Challenges []CertificateChallenge `json:"challenges,omitempty"`
}

// Validate checks a CertificateRequest (domains normalized first).
func (r *CertificateRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCertificateRequest); err != nil {
		return err
	}
	if err := validateShareName(r.Name); err != nil {
		return err
	}
	if r.CustomerID != "" {
		if err := ValidateID(r.CustomerID, PrefixCustomer); err != nil {
			return err.(*Error).WithField("customer_id")
		}
	}
	switch r.Source {
	case CertificateManaged:
		if r.CertificatePEM != "" || r.PrivateKeyPEM != "" {
			return NewError(CodeInvalidArgument, "managed certificates are issued by the controller; omit certificate_pem and private_key_pem").
				WithField("certificate_pem")
		}
		return validateChallenges(r.Challenges, r.Domains)
	case CertificateImported:
		if len(r.Challenges) > 0 {
			return NewError(CodeInvalidArgument, "imported certificates are not validated by ACME; omit challenges").WithField("challenges")
		}
		if len(r.Domains) > 0 {
			return NewError(CodeInvalidArgument, "imported certificates take their domains from the certificate; omit domains").WithField("domains")
		}
		if len(r.CertificatePEM) > MaxCertificatePEM {
			return Errorf(CodeInvalidArgument, "certificate_pem is at most %d bytes", MaxCertificatePEM).WithField("certificate_pem")
		}
		if len(r.PrivateKeyPEM) > MaxCertificatePEM {
			return Errorf(CodeInvalidArgument, "private_key_pem is at most %d bytes", MaxCertificatePEM).WithField("private_key_pem")
		}
		if (r.CertificatePEM == "") != (r.PrivateKeyPEM == "") {
			if r.CertificatePEM == "" {
				return NewError(CodeInvalidArgument, "certificate_pem required with private_key_pem").WithField("certificate_pem")
			}
			return NewError(CodeInvalidArgument, "private_key_pem required with certificate_pem").WithField("private_key_pem")
		}
		return nil
	}
	return Errorf(CodeInvalidArgument, "source must be managed or imported, got %q", r.Source).WithField("source")
}

// NormalizeDomains lowercases the request's domains.
func (r *CertificateRequest) NormalizeDomains() {
	for i, d := range r.Domains {
		r.Domains[i] = NormalizeDomain(d)
	}
}

// NormalizeChallenges drops http-01 entries and orders the rest like the
// domains (call after Validate).
func (r *CertificateRequest) NormalizeChallenges() {
	r.Challenges = NormalizeChallenges(r.Challenges, r.Domains)
}

// ValidateCertName checks a certificate DNS name: a host name, or with
// wildcard a one-label wildcard such as *.example.com.
func ValidateCertName(d string, wildcard bool) error {
	if rest, ok := strings.CutPrefix(d, "*."); ok && wildcard {
		if err := ValidateDomain(rest); err != nil || !strings.Contains(rest, ".") {
			return Errorf(CodeInvalidArgument, "invalid wildcard name %q", d)
		}
		return nil
	}
	return ValidateDomain(d)
}

func validateCertDomains(ds []string, wildcard bool) error {
	if len(ds) == 0 || len(ds) > MaxCertificateDomains {
		return Errorf(CodeInvalidArgument, "1-%d domains required", MaxCertificateDomains).WithField("domains")
	}
	seen := map[string]bool{}
	for i, d := range ds {
		f := fmt.Sprintf("domains[%d]", i)
		if err := ValidateCertName(d, wildcard); err != nil {
			if strings.HasPrefix(d, "*.") && !wildcard {
				return Errorf(CodeInvalidArgument, "wildcard %q cannot be validated over HTTP-01; import a wildcard certificate instead", d).WithField(f)
			}
			return err.(*Error).WithField(f)
		}
		if seen[d] {
			return Errorf(CodeInvalidArgument, "duplicate domain %q", d).WithField(f)
		}
		seen[d] = true
	}
	return nil
}

// Validate checks Certificate invariants.
func (c *Certificate) Validate() error {
	if err := CheckSchema(c.Schema, SchemaCertificate); err != nil {
		return err
	}
	if err := ValidateID(c.ID, PrefixCertificate); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateShareName(c.Name); err != nil {
		return err
	}
	if !c.Source.Valid() {
		return Errorf(CodeInvalidArgument, "unknown source %q", c.Source).WithField("source")
	}
	if c.Source == CertificateImported {
		if err := validateCertDomains(c.Domains, true); err != nil {
			return err
		}
		if len(c.Challenges) > 0 {
			return NewError(CodeInvalidArgument, "challenges apply to managed certificates").WithField("challenges")
		}
	} else if err := validateChallenges(c.Challenges, c.Domains); err != nil {
		return err
	}
	switch c.State {
	case CertificatePending, CertificateFailed:
		if c.Source != CertificateManaged || c.Current != nil {
			return Errorf(CodeInvalidArgument, "state %s applies to managed certificates without a version", c.State).WithField("state")
		}
	case CertificateActive, CertificateExpired:
		if c.Current == nil {
			return Errorf(CodeInvalidArgument, "state %s needs a current version", c.State).WithField("current")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown state %q", c.State).WithField("state")
	}
	if (c.Renewal != nil) != (c.Source == CertificateManaged) {
		return NewError(CodeInvalidArgument, "renewal is set exactly for managed certificates").WithField("renewal")
	}
	if c.CustomerID != "" {
		if err := ValidateID(c.CustomerID, PrefixCustomer); err != nil {
			return err.(*Error).WithField("customer_id")
		}
	}
	if c.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	return nil
}

// CertificateCovers reports whether certificate DNS names cover host: an
// exact name, or a one-label wildcard (*.example.com covers
// a.example.com, not example.com or a.b.example.com).
func CertificateCovers(names []string, host string) bool {
	for _, n := range names {
		n = NormalizeDomain(n)
		if n == host {
			return true
		}
		if rest, ok := strings.CutPrefix(n, "*."); ok {
			if _, after, found := strings.Cut(host, "."); found && after == rest {
				return true
			}
		}
	}
	return false
}

// ServiceTLS are a service's HTTPS options (card 27).
type ServiceTLS struct {
	// CertificateID is the certificate edges present for the service's
	// domains; it must cover every domain. Empty: the edge's local
	// edge.certificates files.
	CertificateID string `json:"certificate_id,omitempty"`
	// RedirectHTTP makes the http listener answer 308 to the same URL on
	// https (ACME challenges are still answered). Needs both listeners.
	RedirectHTTP bool `json:"redirect_http,omitempty"`
	// HTTP2 offers h2 over TLS (ALPN) for the service's domains.
	HTTP2 bool `json:"http2,omitempty"`
	// HTTP3 serves the domains on the edge's QUIC listener
	// (edge.quic_listen) and advertises it with Alt-Svc.
	HTTP3 bool `json:"http3,omitempty"`
}

func (t *ServiceTLS) validate(listeners []ListenerKind) error {
	if t == nil {
		return nil
	}
	has := func(k ListenerKind) bool {
		for _, l := range listeners {
			if l == k {
				return true
			}
		}
		return false
	}
	if !has(ListenerHTTPS) {
		return NewError(CodeInvalidArgument, "tls options need the https listener").WithField("tls")
	}
	if t.RedirectHTTP && !has(ListenerHTTP) {
		return NewError(CodeInvalidArgument, "redirect_http needs both the http and https listeners").WithField("tls.redirect_http")
	}
	if t.CertificateID != "" {
		if err := ValidateID(t.CertificateID, PrefixCertificate); err != nil {
			return err.(*Error).WithField("tls.certificate_id")
		}
	}
	return nil
}

// NodeCertificate is a certificate's active version as delivered to an
// edge (snapshot): chain and private key PEM.
type NodeCertificate struct {
	CertificateID  string `json:"certificate_id"`
	Version        int    `json:"version"`
	Fingerprint    string `json:"fingerprint"`
	CertificatePEM string `json:"certificate_pem"`
	PrivateKeyPEM  string `json:"private_key_pem"`
}

// NodeChallenge is an ACME HTTP-01 challenge an edge answers on its HTTP
// listener: GET http://<domain>/.well-known/acme-challenge/<token> →
// key_authorization.
type NodeChallenge struct {
	Domain           string `json:"domain"`
	Token            string `json:"token"`
	KeyAuthorization string `json:"key_authorization"`
}

// ACMEChallengePath is the HTTP-01 challenge path prefix.
const ACMEChallengePath = "/.well-known/acme-challenge/"

var (
	acmeTokenRe       = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	certFingerprintRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidACMEToken reports whether t is a well-formed challenge token.
func ValidACMEToken(t string) bool { return acmeTokenRe.MatchString(t) }

func validateNodeTLS(certs []NodeCertificate, chals []NodeChallenge) error {
	seen := map[string]bool{}
	for i, c := range certs {
		f := fmt.Sprintf("certificates[%d]", i)
		if err := ValidateID(c.CertificateID, PrefixCertificate); err != nil {
			return err.(*Error).WithField(f + ".certificate_id")
		}
		if seen[c.CertificateID] {
			return NewError(CodeInvalidArgument, "duplicate certificate").WithField(f + ".certificate_id")
		}
		seen[c.CertificateID] = true
		if c.Version < 1 || !certFingerprintRe.MatchString(c.Fingerprint) {
			return NewError(CodeInvalidArgument, "version and fingerprint required").WithField(f + ".fingerprint")
		}
		if c.CertificatePEM == "" || c.PrivateKeyPEM == "" || len(c.CertificatePEM) > MaxCertificatePEM || len(c.PrivateKeyPEM) > MaxCertificatePEM {
			return NewError(CodeInvalidArgument, "certificate and key PEM required").WithField(f + ".certificate_pem")
		}
	}
	if len(chals) > MaxNodeChallenges {
		return Errorf(CodeInvalidArgument, "at most %d challenges", MaxNodeChallenges).WithField("challenges")
	}
	for i, c := range chals {
		f := fmt.Sprintf("challenges[%d]", i)
		if err := ValidateDomain(c.Domain); err != nil {
			return err.(*Error).WithField(f + ".domain")
		}
		if !ValidACMEToken(c.Token) || !strings.HasPrefix(c.KeyAuthorization, c.Token+".") || len(c.KeyAuthorization) > 512 {
			return NewError(CodeInvalidArgument, "malformed challenge").WithField(f + ".token")
		}
	}
	return nil
}
