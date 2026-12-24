package v1

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ACME DNS-01 and challenge readiness (card PD5, contract v40).
//
// The controller is private and only dials out: a CA can never reach it.
// HTTP-01 is answered by the edges (the CA fetches
// http://<domain>/.well-known/acme-challenge/<token> on public port 80,
// which must reach edge.listen); DNS-01 needs no inbound port at all: the
// controller publishes the TXT record _acme-challenge.<domain> through a
// DNS provider's API (outbound HTTPS, or an RFC 2136 UPDATE to the
// primary), waits until the zone's nameservers answer it (outbound DNS),
// lets the CA validate and removes the record. DNS-01 also allows
// wildcard names.
//
// A DNS provider (eridian.dns_provider/v1, resource dns_provider, ID
// dnsp_...) names a provider kind, the DNS zones it may change, non-secret
// settings and AuthRef, the stored credential (internal/secrets, kind
// dns.<kind>) with the API secret. Managed certificates choose the
// challenge per domain (Certificate.Challenges; domains not listed use
// http-01).

// DNS-01 schemas.
const (
	SchemaDNSProvider                 = "eridian.dns_provider/v1"
	SchemaDNSProviderRequest          = "eridian.dns_provider_request/v1"
	SchemaDNSProviderKinds            = "eridian.dns_provider_kinds/v1"
	SchemaCertificateReadiness        = "eridian.certificate_readiness/v1"
	SchemaCertificateReadinessRequest = "eridian.certificate_readiness_request/v1"
	SchemaCertificateReadinessList    = "eridian.certificate_readiness_list/v1"
)

// ResourceDNSProvider is a DNS provider for ACME DNS-01 (ID dnsp_...).
const ResourceDNSProvider ResourceKind = "dns_provider"

// PrefixDNSProvider identifies DNS providers.
const PrefixDNSProvider = "dnsp"

func init() { idPrefixes[PrefixDNSProvider] = true }

// DNS provider limits and defaults.
const (
	MaxDNSProviderZones       = 50
	MaxDNSProviderNameservers = 10
	DefaultDNSPropagation     = 120 // seconds
	MinDNSPropagation         = 10
	MaxDNSPropagation         = 1800
	DefaultDNSTTL             = 60
	MinDNSTTL                 = 30
	MaxDNSTTL                 = 86400
)

// ACMEDNSLabel is the label DNS-01 TXT records live under.
const ACMEDNSLabel = "_acme-challenge."

// DNSProviderKind is a DNS provider API.
type DNSProviderKind string

// DNS provider kinds.
const (
	DNSCloudflare DNSProviderKind = "cloudflare" // Cloudflare API v4, API token
	DNSRoute53    DNSProviderKind = "route53"    // AWS Route 53, access key
	DNSAzure      DNSProviderKind = "azure_dns"  // Azure DNS (ARM), service principal
	DNSGoogle     DNSProviderKind = "google_dns" // Google Cloud DNS, service account
	DNSRFC2136    DNSProviderKind = "rfc2136"    // RFC 2136 dynamic update with TSIG
)

// DNSEridian (contract v48) is the provider kind of domains hosted on
// Eridian nameservers (dns.go): records are written into the controller's
// own store, so it has no credential, no settings and no nameservers of
// its own; its zones must be hosted domains (backend eridian), checked by
// the controller. It is not in DNSProviderKinds (the kinds with an API and
// a credential) and Valid is false for it.
const DNSEridian DNSProviderKind = "eridian"

// DNSEridianBuilt says whether this build can use DNSEridian providers.
// Card D4 turned it on with the adapter (internal/acmedns/eridian.go);
// before, requests with the kind were refused so a half-finished build
// could not appear to manage records. A variable so tests can turn it
// off.
var DNSEridianBuilt = true

// DNSProviderKinds lists the kinds in display order.
func DNSProviderKinds() []DNSProviderKind {
	return []DNSProviderKind{DNSCloudflare, DNSRoute53, DNSAzure, DNSGoogle, DNSRFC2136}
}

// Valid reports whether k is a known kind with an API and a credential
// (not DNSEridian; see Known).
func (k DNSProviderKind) Valid() bool { return slices.Contains(DNSProviderKinds(), k) }

// Known reports whether this build accepts providers of kind k.
func (k DNSProviderKind) Known() bool { return k.Valid() || (k == DNSEridian && DNSEridianBuilt) }

// NeedsCredential reports whether providers of kind k have an auth_ref.
func (k DNSProviderKind) NeedsCredential() bool { return k != DNSEridian }

// CredentialKind is the stored credential kind holding k's secret.
func (k DNSProviderKind) CredentialKind() string { return "dns." + string(k) }

// DNSCredentialFields are the write-only data fields of each kind's
// stored credential (required first, then optional).
var DNSCredentialFields = map[DNSProviderKind][]string{
	DNSCloudflare: {"api_token"},
	DNSRoute53:    {"access_key_id", "secret_access_key", "session_token"},
	DNSAzure:      {"tenant_id", "client_id", "client_secret"},
	DNSGoogle:     {"service_account_json"},
	DNSRFC2136:    {"tsig_secret"},
}

// TSIG algorithms (rfc2136).
var TSIGAlgorithms = []string{"hmac-sha256", "hmac-sha512", "hmac-sha384", "hmac-sha1"}

// DNSProviderSettings are a provider's non-secret settings.
type DNSProviderSettings struct {
	// HostedZoneID (route53, optional): the hosted zone; empty: looked up
	// by zone name.
	HostedZoneID string `json:"hosted_zone_id,omitempty"`
	// SubscriptionID and ResourceGroup (azure_dns, required) hold the zones.
	SubscriptionID string `json:"subscription_id,omitempty"`
	ResourceGroup  string `json:"resource_group,omitempty"`
	// Project (google_dns, optional): default the service account's project.
	Project string `json:"project,omitempty"`
	// Server (rfc2136, required) is the primary's host:port (port 53 when
	// omitted) the controller sends updates to over TCP.
	Server string `json:"server,omitempty"`
	// TSIGKeyName and TSIGAlgorithm (rfc2136): the key name (required) and
	// algorithm (default hmac-sha256); the secret is in the credential.
	TSIGKeyName   string `json:"tsig_key_name,omitempty"`
	TSIGAlgorithm string `json:"tsig_algorithm,omitempty"`
}

// DNSProviderTest is the outcome of the last test of a provider (POST
// /api/v1/dns-providers/{id}/test): credential accepted and every zone
// found.
type DNSProviderTest struct {
	At      time.Time `json:"at"`
	OK      bool      `json:"ok"`
	Message string    `json:"message,omitempty"`
	// Zones maps each zone to the provider's ID for it (zone ID, hosted
	// zone, managed zone) when found.
	Zones map[string]string `json:"zones,omitempty"`
}

// DNSProvider is a DNS provider for ACME DNS-01 (eridian.dns_provider/v1).
type DNSProvider struct {
	Schema string          `json:"schema"`
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	Kind   DNSProviderKind `json:"kind"`
	// AuthRef is the stored credential (scred_..., kind dns.<kind>) with
	// the provider's API secret.
	AuthRef string `json:"auth_ref"`
	// Zones are the DNS zones (apex names such as example.com) the
	// provider may change; a domain uses the longest zone it is in.
	Zones    []string            `json:"zones"`
	Settings DNSProviderSettings `json:"settings"`
	// Nameservers (host:port) are asked for the TXT record before the CA
	// validates; empty: the zone's authoritative nameservers (NS lookup).
	Nameservers []string `json:"nameservers,omitempty"`
	// PropagationSeconds bounds the wait for the nameservers (default 120).
	PropagationSeconds int `json:"propagation_seconds,omitempty"`
	// TTL of the TXT records (default 60).
	TTL       int              `json:"ttl,omitempty"`
	LastTest  *DNSProviderTest `json:"last_test,omitempty"`
	CreatedBy string           `json:"created_by,omitempty"`
	CreatedAt time.Time        `json:"created_at"`
	// UsedBy counts managed certificates and zone routes (managed DNS,
	// v41) using the provider (derived).
	UsedBy int `json:"used_by"`
	// UsedByZones counts the zone routes among UsedBy (derived, v41).
	UsedByZones int    `json:"used_by_zones"`
	Revision    uint64 `json:"revision"`
}

// DNSProviderRequest creates or replaces a provider
// (eridian.dns_provider_request/v1).
type DNSProviderRequest struct {
	Schema             string              `json:"schema"`
	Name               string              `json:"name"`
	Kind               DNSProviderKind     `json:"kind"`
	AuthRef            string              `json:"auth_ref"`
	Zones              []string            `json:"zones"`
	Settings           DNSProviderSettings `json:"settings"`
	Nameservers        []string            `json:"nameservers,omitempty"`
	PropagationSeconds int                 `json:"propagation_seconds,omitempty"`
	TTL                int                 `json:"ttl,omitempty"`
}

// Normalize lowercases zones and trims settings.
func (r *DNSProviderRequest) Normalize() {
	for i, z := range r.Zones {
		r.Zones[i] = NormalizeDomain(z)
	}
	for i, n := range r.Nameservers {
		r.Nameservers[i] = strings.TrimSpace(n)
	}
	s := &r.Settings
	s.HostedZoneID, s.SubscriptionID, s.ResourceGroup = strings.TrimSpace(s.HostedZoneID), strings.TrimSpace(s.SubscriptionID), strings.TrimSpace(s.ResourceGroup)
	s.Project, s.Server = strings.TrimSpace(s.Project), strings.TrimSpace(s.Server)
	s.TSIGKeyName, s.TSIGAlgorithm = NormalizeDomain(s.TSIGKeyName), strings.ToLower(strings.TrimSpace(s.TSIGAlgorithm))
	if r.Kind == DNSRFC2136 && s.TSIGAlgorithm == "" {
		s.TSIGAlgorithm = TSIGAlgorithms[0]
	}
	if r.Kind == DNSRFC2136 && s.Server != "" {
		if _, _, err := net.SplitHostPort(s.Server); err != nil {
			s.Server = net.JoinHostPort(strings.Trim(s.Server, "[]"), "53")
		}
	}
}

func validHostPort(s string) bool {
	h, p, err := net.SplitHostPort(s)
	if err != nil || h == "" {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n > 0 && n < 65536 && !strings.ContainsAny(h, " /\\")
}

func validSettingText(s string, max int) bool {
	return len(s) <= max && !strings.ContainsAny(s, " \t\r\n\x00/\\?#")
}

// Validate normalizes (Normalize, idempotent: Decode validates before the
// service sees the request) and checks a DNSProviderRequest.
func (r *DNSProviderRequest) Validate() error {
	r.Normalize()
	if err := CheckSchema(r.Schema, SchemaDNSProviderRequest); err != nil {
		return err
	}
	if err := validateShareName(r.Name); err != nil {
		return err
	}
	switch {
	case r.Kind == DNSEridian && !DNSEridianBuilt:
		return NewError(CodeFailedPrecondition, "this build cannot use DNS providers of kind eridian yet").WithField("kind")
	case r.Kind == DNSEridian:
		if r.AuthRef != "" {
			return NewError(CodeInvalidArgument, "kind eridian has no credential: leave auth_ref empty").WithField("auth_ref")
		}
		if len(r.Nameservers) > 0 {
			return NewError(CodeInvalidArgument, "kind eridian asks the domain's own nameservers: leave nameservers empty").WithField("nameservers")
		}
	case !r.Kind.Valid():
		return Errorf(CodeInvalidArgument, "kind must be one of cloudflare, route53, azure_dns, google_dns, rfc2136, got %q", r.Kind).WithField("kind")
	default:
		if err := ValidateID(r.AuthRef, PrefixStoredCredential); err != nil {
			return NewError(CodeInvalidArgument, "auth_ref must be a stored credential ID (scred_...) of kind "+r.Kind.CredentialKind()).WithField("auth_ref")
		}
	}
	if len(r.Zones) == 0 || len(r.Zones) > MaxDNSProviderZones {
		return Errorf(CodeInvalidArgument, "1-%d zones required", MaxDNSProviderZones).WithField("zones")
	}
	seen := map[string]bool{}
	for i, z := range r.Zones {
		f := fmt.Sprintf("zones[%d]", i)
		if err := ValidateDomain(z); err != nil || !strings.Contains(z, ".") {
			return Errorf(CodeInvalidArgument, "zone %q is not a DNS zone such as example.com", z).WithField(f)
		}
		if seen[z] {
			return Errorf(CodeInvalidArgument, "duplicate zone %q", z).WithField(f)
		}
		seen[z] = true
	}
	s := r.Settings
	set := map[string]string{"hosted_zone_id": s.HostedZoneID, "subscription_id": s.SubscriptionID, "resource_group": s.ResourceGroup,
		"project": s.Project, "server": s.Server, "tsig_key_name": s.TSIGKeyName, "tsig_algorithm": s.TSIGAlgorithm}
	allowed := map[DNSProviderKind][]string{
		DNSCloudflare: nil,
		DNSRoute53:    {"hosted_zone_id"},
		DNSAzure:      {"subscription_id", "resource_group"},
		DNSGoogle:     {"project"},
		DNSRFC2136:    {"server", "tsig_key_name", "tsig_algorithm"},
	}[r.Kind]
	for k, v := range set {
		if v != "" && !slices.Contains(allowed, k) {
			return Errorf(CodeInvalidArgument, "settings.%s does not apply to %s", k, r.Kind).WithField("settings." + k)
		}
		if !validSettingText(v, 256) {
			return Errorf(CodeInvalidArgument, "settings.%s has spaces or path characters", k).WithField("settings." + k)
		}
	}
	need := func(k, v string) error {
		if v == "" {
			return Errorf(CodeInvalidArgument, "settings.%s is required for %s", k, r.Kind).WithField("settings." + k)
		}
		return nil
	}
	switch r.Kind {
	case DNSAzure:
		if err := need("subscription_id", s.SubscriptionID); err != nil {
			return err
		}
		if err := need("resource_group", s.ResourceGroup); err != nil {
			return err
		}
	case DNSRFC2136:
		if err := need("server", s.Server); err != nil {
			return err
		}
		if !validHostPort(s.Server) {
			return NewError(CodeInvalidArgument, "settings.server must be host:port of the primary nameserver").WithField("settings.server")
		}
		if err := need("tsig_key_name", s.TSIGKeyName); err != nil {
			return err
		}
		if !slices.Contains(TSIGAlgorithms, s.TSIGAlgorithm) {
			return Errorf(CodeInvalidArgument, "settings.tsig_algorithm must be one of %s", strings.Join(TSIGAlgorithms, ", ")).WithField("settings.tsig_algorithm")
		}
	}
	if len(r.Nameservers) > MaxDNSProviderNameservers {
		return Errorf(CodeInvalidArgument, "at most %d nameservers", MaxDNSProviderNameservers).WithField("nameservers")
	}
	for i, n := range r.Nameservers {
		if !validHostPort(n) {
			return Errorf(CodeInvalidArgument, "nameserver %q must be host:port", n).WithField(fmt.Sprintf("nameservers[%d]", i))
		}
	}
	if p := r.PropagationSeconds; p != 0 && (p < MinDNSPropagation || p > MaxDNSPropagation) {
		return Errorf(CodeInvalidArgument, "propagation_seconds must be %d-%d", MinDNSPropagation, MaxDNSPropagation).WithField("propagation_seconds")
	}
	if t := r.TTL; t != 0 && (t < MinDNSTTL || t > MaxDNSTTL) {
		return Errorf(CodeInvalidArgument, "ttl must be %d-%d", MinDNSTTL, MaxDNSTTL).WithField("ttl")
	}
	return nil
}

// Propagation is the effective propagation wait.
func (p *DNSProvider) Propagation() time.Duration {
	if p.PropagationSeconds > 0 {
		return time.Duration(p.PropagationSeconds) * time.Second
	}
	return DefaultDNSPropagation * time.Second
}

// RecordTTL is the effective TXT record TTL.
func (p *DNSProvider) RecordTTL() int {
	if p.TTL > 0 {
		return p.TTL
	}
	return DefaultDNSTTL
}

// ZoneFor returns the longest zone containing domain ("*." stripped), or
// "".
func ZoneFor(zones []string, domain string) string {
	d := strings.TrimPrefix(NormalizeDomain(domain), "*.")
	best := ""
	for _, z := range zones {
		if (d == z || strings.HasSuffix(d, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best
}

// ACMERecordName is the DNS-01 TXT record name of domain (a wildcard's
// base name).
func ACMERecordName(domain string) string {
	return ACMEDNSLabel + strings.TrimPrefix(NormalizeDomain(domain), "*.")
}

// ---- per-domain challenges ----

// ChallengeType is an ACME challenge type.
type ChallengeType string

// Challenge types.
const (
	ChallengeHTTP01 ChallengeType = "http-01"
	ChallengeDNS01  ChallengeType = "dns-01"
)

// CertificateChallenge chooses how one domain of a managed certificate is
// validated. Domains without an entry use http-01.
type CertificateChallenge struct {
	Domain string        `json:"domain"`
	Type   ChallengeType `json:"type"`
	// DNSProviderID (dns-01, required) publishes the TXT record.
	DNSProviderID string `json:"dns_provider_id,omitempty"`
}

// ChallengeFor returns the challenge of domain in cs (http-01 default).
func ChallengeFor(cs []CertificateChallenge, domain string) CertificateChallenge {
	for _, c := range cs {
		if c.Domain == domain {
			return c
		}
	}
	return CertificateChallenge{Domain: domain, Type: ChallengeHTTP01}
}

// NormalizeChallenges lowercases domains, drops http-01 entries (the
// default) and orders the rest like domains.
func NormalizeChallenges(cs []CertificateChallenge, domains []string) []CertificateChallenge {
	var out []CertificateChallenge
	for _, d := range domains {
		for _, c := range cs {
			if NormalizeDomain(c.Domain) == d && c.Type != ChallengeHTTP01 {
				c.Domain = d
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// validateChallenges checks cs against the certificate's domains (before
// normalization: unknown and duplicate domains are reported) and the
// domains themselves: wildcards need dns-01.
func validateChallenges(cs []CertificateChallenge, domains []string) error {
	if len(cs) > MaxCertificateDomains {
		return Errorf(CodeInvalidArgument, "at most %d challenges", MaxCertificateDomains).WithField("challenges")
	}
	seen := map[string]bool{}
	dns := map[string]bool{}
	for i, c := range cs {
		f := fmt.Sprintf("challenges[%d]", i)
		d := NormalizeDomain(c.Domain)
		if !slices.Contains(domains, d) {
			return Errorf(CodeInvalidArgument, "challenge for %q, which is not one of the domains", c.Domain).WithField(f + ".domain")
		}
		if seen[d] {
			return Errorf(CodeInvalidArgument, "two challenges for %q", d).WithField(f + ".domain")
		}
		seen[d] = true
		switch c.Type {
		case ChallengeHTTP01:
			if c.DNSProviderID != "" {
				return NewError(CodeInvalidArgument, "dns_provider_id applies to dns-01 only").WithField(f + ".dns_provider_id")
			}
		case ChallengeDNS01:
			if err := ValidateID(c.DNSProviderID, PrefixDNSProvider); err != nil {
				return NewError(CodeInvalidArgument, "dns-01 needs dns_provider_id (a DNS provider, dnsp_...)").WithField(f + ".dns_provider_id")
			}
			dns[d] = true
		default:
			return Errorf(CodeInvalidArgument, "challenge type must be http-01 or dns-01, got %q", c.Type).WithField(f + ".type")
		}
	}
	return validateManagedDomains(domains, dns)
}

// validateManagedDomains checks managed domains: host names, plus
// one-label wildcards validated over dns-01.
func validateManagedDomains(ds []string, dns map[string]bool) error {
	if len(ds) == 0 || len(ds) > MaxCertificateDomains {
		return Errorf(CodeInvalidArgument, "1-%d domains required", MaxCertificateDomains).WithField("domains")
	}
	seen := map[string]bool{}
	for i, d := range ds {
		f := fmt.Sprintf("domains[%d]", i)
		wild := strings.HasPrefix(d, "*.")
		if wild && !dns[d] {
			return Errorf(CodeInvalidArgument, "wildcard %q needs the dns-01 challenge (HTTP-01 cannot validate wildcards): choose DNS-01 for it, "+
				"or import a wildcard certificate", d).WithField(f)
		}
		if err := ValidateCertName(d, wild); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[d] {
			return Errorf(CodeInvalidArgument, "duplicate domain %q", d).WithField(f)
		}
		seen[d] = true
	}
	return nil
}

// DNSProviderIDs lists the distinct providers cs uses.
func DNSProviderIDs(cs []CertificateChallenge) []string {
	var out []string
	for _, c := range cs {
		if c.Type == ChallengeDNS01 && !slices.Contains(out, c.DNSProviderID) {
			out = append(out, c.DNSProviderID)
		}
	}
	return out
}

// ---- readiness ----

// CertificateCheck is one readiness check of a domain's challenge.
// Status is ok, warning (issuance may fail) or blocking (it will fail).
type CertificateCheck struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Fix    string `json:"fix,omitempty"`
}

// DomainReadiness is the readiness of one domain's challenge.
type DomainReadiness struct {
	Domain        string             `json:"domain"`
	Challenge     ChallengeType      `json:"challenge"`
	DNSProviderID string             `json:"dns_provider_id,omitempty"`
	Status        string             `json:"status"`
	Checks        []CertificateCheck `json:"checks"`
}

// CertificateReadiness tells whether a managed certificate can be issued
// with its challenges (GET /api/v1/certificates/readiness lists them;
// POST checks domains and challenges before creating one).
type CertificateReadiness struct {
	Schema        string            `json:"schema"`
	CertificateID string            `json:"certificate_id,omitempty"`
	Name          string            `json:"name,omitempty"`
	ACMEEnabled   bool              `json:"acme_enabled"`
	Ready         bool              `json:"ready"`
	Domains       []DomainReadiness `json:"domains"`
}

// CertificateReadinessRequest asks for the readiness of domains with
// challenges (eridian.certificate_readiness_request/v1).
type CertificateReadinessRequest struct {
	Schema     string                 `json:"schema"`
	Domains    []string               `json:"domains"`
	Challenges []CertificateChallenge `json:"challenges,omitempty"`
}

// Validate normalizes and checks the request.
func (r *CertificateReadinessRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCertificateReadinessRequest); err != nil {
		return err
	}
	for i, d := range r.Domains {
		r.Domains[i] = NormalizeDomain(d)
	}
	if err := validateChallenges(r.Challenges, r.Domains); err != nil {
		return err
	}
	r.Challenges = NormalizeChallenges(r.Challenges, r.Domains)
	return nil
}

// CertificateReadinessList is GET /api/v1/certificates/readiness.
type CertificateReadinessList struct {
	Schema string                 `json:"schema"`
	Items  []CertificateReadiness `json:"items"`
}

// WorstStatus returns the most severe of ok, warning and blocking.
func WorstStatus(checks []CertificateCheck) string {
	out := ReadyOK
	for _, c := range checks {
		switch {
		case c.Status == ReadyBlocking:
			return ReadyBlocking
		case c.Status == ReadyWarning:
			out = ReadyWarning
		}
	}
	return out
}

// DNSProviderKindInfo describes a kind for forms (GET
// /api/v1/dns-provider-kinds).
type DNSProviderKindInfo struct {
	Kind             DNSProviderKind `json:"kind"`
	Title            string          `json:"title"`
	CredentialKind   string          `json:"credential_kind"`
	CredentialFields []string        `json:"credential_fields"`
	Settings         []string        `json:"settings"`
	Required         []string        `json:"required_settings"`
	Help             string          `json:"help"`
}

// DNSProviderKindList is GET /api/v1/dns-provider-kinds.
type DNSProviderKindList struct {
	Schema         string                `json:"schema"`
	Kinds          []DNSProviderKindInfo `json:"kinds"`
	TSIGAlgorithms []string              `json:"tsig_algorithms"`
}

// DNSKinds returns the kind catalog (with each kind's credential kind
// and fields).
func DNSKinds() DNSProviderKindList {
	l := DNSProviderKindList{Schema: SchemaDNSProviderKinds, TSIGAlgorithms: slices.Clone(TSIGAlgorithms), Kinds: []DNSProviderKindInfo{
		{Kind: DNSCloudflare, Title: "Cloudflare", Settings: []string{}, Required: []string{},
			Help: "API token with Zone:Read and DNS:Edit on the zones (My Profile > API Tokens)."},
		{Kind: DNSRoute53, Title: "AWS Route 53", Settings: []string{"hosted_zone_id"}, Required: []string{},
			Help: "IAM access key allowed route53:ListHostedZonesByName, route53:ChangeResourceRecordSets, route53:GetChange and route53:ListResourceRecordSets."},
		{Kind: DNSAzure, Title: "Azure DNS", Settings: []string{"subscription_id", "resource_group"}, Required: []string{"subscription_id", "resource_group"},
			Help: "Service principal with the DNS Zone Contributor role on the resource group holding the zones."},
		{Kind: DNSGoogle, Title: "Google Cloud DNS", Settings: []string{"project"}, Required: []string{},
			Help: "Service account JSON key with the DNS Administrator role (roles/dns.admin) in the project of the managed zones."},
		{Kind: DNSRFC2136, Title: "RFC 2136 (BIND, Knot, PowerDNS ...)", Settings: []string{"server", "tsig_key_name", "tsig_algorithm"},
			Required: []string{"server", "tsig_key_name"},
			Help:     "TSIG key allowed to update TXT records under _acme-challenge in the zones; the controller sends updates over TCP to the primary."},
	}}
	if DNSEridianBuilt {
		l.Kinds = append(l.Kinds, DNSProviderKindInfo{Kind: DNSEridian, Title: "Eridian nameservers (hosted domains)", Settings: []string{}, Required: []string{},
			Help: "Domains hosted on Eridian nameservers (DNS > Domains, backend eridian): records are written into the controller's own store, " +
				"so there is no credential. Zones must be hosted domains; DNS-01 waits until every assigned nameserver answers the record."})
	}
	for i := range l.Kinds {
		k := &l.Kinds[i]
		k.CredentialFields = slices.Clone(DNSCredentialFields[k.Kind])
		if k.CredentialFields == nil {
			k.CredentialFields = []string{}
		}
		if k.Kind.NeedsCredential() {
			k.CredentialKind = k.Kind.CredentialKind()
		}
	}
	return l
}
