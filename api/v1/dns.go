package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DNS editor and nameservers (contract v48, docs/dns-contract.md).
//
// A DNS domain (resource dns_domain, ID dnsd_...) is either hosted on
// Eridian servers acting as authoritative nameservers (backend eridian:
// records live in the controller's store, every change has a history entry
// and can be undone) or kept at an existing DNS provider (backend provider:
// the dns_provider resources of acme_dns.go; records are read from and
// written to the provider's API, Eridian keeps no copy).
//
// Being a nameserver is a runtime switch per server (node settings
// nameserver.*), not a bootstrap role. The controller is private and only
// dials out: a nameserver gets the IDs and digests of its domains in
// ClusterSnapshot.nameserver and fetches each domain's content over its
// control connection (GET /node/v1/dns/zones/{id}/{sha256}), keeping the
// last good copy on disk. Servers report what they have in
// Heartbeat.nameserver; builds without the nameserver send none, so they
// cannot be chosen, and they ignore the snapshot field.
//
// Out of scope for v48, with room left: DNSSEC signing (domain field
// "dnssec" and record types DS/DNSKEY reserved), secondaries and zone
// transfers ("secondaries", AXFR/IXFR refused), location-aware answers
// ("geo" on record sets).

// DNS schemas.
const (
	SchemaDNSDomain         = "eridian.dns_domain/v1"
	SchemaDNSDomainRequest  = "eridian.dns_domain_request/v1"
	SchemaDNSRecordList     = "eridian.dns_record_list/v1"
	SchemaDNSChangeSet      = "eridian.dns_change_set/v1"
	SchemaDNSChangePreview  = "eridian.dns_change_preview/v1"
	SchemaDNSChangeResult   = "eridian.dns_change_result/v1"
	SchemaDNSHistoryEntry   = "eridian.dns_history_entry/v1"
	SchemaDNSImportRequest  = "eridian.dns_import_request/v1"
	SchemaDNSDelegation     = "eridian.dns_delegation/v1"
	SchemaDNSDomainStatus   = "eridian.dns_domain_status/v1"
	SchemaDNSNameserverList = "eridian.dns_nameserver_list/v1"
	SchemaNameserverZone    = "eridian.nameserver_zone/v1"
)

// ResourceDNSDomain is a DNS domain (ID dnsd_...).
const ResourceDNSDomain ResourceKind = "dns_domain"

// PrefixDNSDomain identifies DNS domains.
const PrefixDNSDomain = "dnsd"

func init() { idPrefixes[PrefixDNSDomain] = true }

// DNS editor limits and defaults.
const (
	MaxDNSDomains         = 1000
	MaxDomainNameservers  = 13
	MaxDNSChanges         = 1000 // changes in one change set
	MaxDNSCommentLen      = 256
	MaxZoneFileBytes      = 4 << 20
	MaxNameserverZoneSize = 16 << 20 // bytes of one NameserverZone document
	MaxDNSHistoryEntries  = 1000     // kept per domain (older ones pruned)
	MaxDNSWarnings        = 1000

	DefaultDomainTTL     = 3600
	DefaultSOARefresh    = 3600
	DefaultSOARetry      = 600
	DefaultSOAExpire     = 1209600 // 14 days
	DefaultSOANegative   = 300
	DefaultNameserverUDP = 1232 // EDNS buffer size the nameserver offers
)

// DNSBackend says where a domain's records live.
type DNSBackend string

const (
	DNSBackendEridian  DNSBackend = "eridian"  // hosted on Eridian nameservers
	DNSBackendProvider DNSBackend = "provider" // at a DNS provider (ProviderID)
)

// Valid reports whether b is a known backend.
func (b DNSBackend) Valid() bool { return b == DNSBackendEridian || b == DNSBackendProvider }

// DNSSOA are a hosted domain's SOA settings. Zero values take the defaults
// (EffectiveSOA).
type DNSSOA struct {
	// PrimaryNS is the SOA MNAME; empty: the first assigned nameserver's
	// public name.
	PrimaryNS string `json:"primary_ns,omitempty"`
	// Contact is the responsible mailbox as an email address (written as
	// an RNAME on the wire); empty: hostmaster@<domain>.
	Contact     string `json:"contact,omitempty"`
	Refresh     int    `json:"refresh,omitempty"`
	Retry       int    `json:"retry,omitempty"`
	Expire      int    `json:"expire,omitempty"`
	NegativeTTL int    `json:"negative_ttl,omitempty"` // SOA MINIMUM
}

// EffectiveSOA fills defaults; primary is the first nameserver's public name.
func (s DNSSOA) EffectiveSOA(domain, primary string) DNSSOA {
	if s.PrimaryNS == "" {
		s.PrimaryNS = primary
	}
	if s.Contact == "" {
		s.Contact = "hostmaster@" + domain
	}
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	def(&s.Refresh, DefaultSOARefresh)
	def(&s.Retry, DefaultSOARetry)
	def(&s.Expire, DefaultSOAExpire)
	def(&s.NegativeTTL, DefaultSOANegative)
	return s
}

// RName is Contact in SOA RNAME form (hostmaster@example.com ->
// hostmaster.example.com; dots in the local part escaped).
func (s DNSSOA) RName() string {
	local, dom, ok := strings.Cut(s.Contact, "@")
	if !ok {
		return s.Contact
	}
	return strings.ReplaceAll(local, ".", `\.`) + "." + dom
}

func (s *DNSSOA) validate() error {
	if s.PrimaryNS != "" {
		n, err := NormalizeDNSName(s.PrimaryNS, NameHost)
		if err != nil {
			return err.(*Error).WithField("soa.primary_ns")
		}
		s.PrimaryNS = n
	}
	if s.Contact != "" {
		a, err := mail.ParseAddress(s.Contact)
		if err != nil || a.Name != "" || a.Address != s.Contact || len(s.Contact) > 254 || strings.ContainsAny(s.Contact, " \\") {
			return NewError(CodeInvalidArgument, "soa.contact must be an email address such as hostmaster@example.com").WithField("soa.contact")
		}
		_, dom, _ := strings.Cut(s.Contact, "@")
		if n, err := NormalizeDNSName(dom, NameHost); err != nil {
			return NewError(CodeInvalidArgument, "soa.contact has an invalid domain").WithField("soa.contact")
		} else {
			local, _, _ := strings.Cut(s.Contact, "@")
			s.Contact = local + "@" + n
		}
	}
	for _, b := range []struct {
		field    string
		v        int
		min, max int
	}{
		{"soa.refresh", s.Refresh, 60, 2419200},
		{"soa.retry", s.Retry, 60, 86400},
		{"soa.expire", s.Expire, 3600, 2419200},
		{"soa.negative_ttl", s.NegativeTTL, MinRecordTTL, 86400},
	} {
		if b.v != 0 && (b.v < b.min || b.v > b.max) {
			return Errorf(CodeInvalidArgument, "%s must be 0 (default) or %d to %d seconds", b.field, b.min, b.max).WithField(b.field)
		}
	}
	e := s.EffectiveSOA("x", "")
	if e.Expire < e.Refresh+e.Retry {
		return NewError(CodeInvalidArgument, "soa.expire must be at least refresh plus retry").WithField("soa.expire")
	}
	return nil
}

// DNSDomain is a DNS domain (eridian.dns_domain/v1, resource dns_domain).
type DNSDomain struct {
	Schema string `json:"schema"`
	ID     string `json:"id"`
	// Name is the domain in ASCII (punycode A-labels), lowercase, without
	// a trailing dot; DisplayName the Unicode form when it differs.
	Name        string     `json:"name"`
	DisplayName string     `json:"display_name,omitempty"`
	Backend     DNSBackend `json:"backend"`
	// ProviderID (backend provider) is the DNS provider (dnsp_...) whose
	// zones contain Name; ProviderZoneID the provider's own ID of the
	// zone (derived from its last test).
	ProviderID     string `json:"provider_id,omitempty"`
	ProviderZoneID string `json:"provider_zone_id,omitempty"`
	// NameserverNodeIDs (backend eridian) are the servers answering for
	// the domain, in the order of its NS records. Each must run a build
	// with the nameserver (Heartbeat.nameserver.features) and have
	// nameserver.public_name set.
	NameserverNodeIDs []string `json:"nameserver_node_ids,omitempty"`
	// DefaultTTL is the TTL of records without one (0: DefaultDomainTTL).
	DefaultTTL int    `json:"default_ttl,omitempty"`
	SOA        DNSSOA `json:"soa"`
	// Serial is the SOA serial of the current content (backend eridian,
	// derived): it increases with every change.
	Serial uint32 `json:"serial,omitempty"`
	// SHA256 is the digest of the current NameserverZone document
	// (backend eridian, derived).
	SHA256 string `json:"sha256,omitempty"`
	// RecordSets counts the domain's record sets (derived; for provider
	// domains as of the last read).
	RecordSets int `json:"record_sets"`
	// Delegation is the state of the last delegation check (derived,
	// backend eridian; DelegationUnchecked before the first).
	Delegation DelegationState `json:"delegation,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	CreatedBy  string          `json:"created_by,omitempty"`
	UpdatedAt  *time.Time      `json:"updated_at,omitempty"`
	Revision   uint64          `json:"revision"`
}

// EffectiveTTL is DefaultTTL with the default applied.
func (d *DNSDomain) EffectiveTTL() int {
	if d.DefaultTTL == 0 {
		return DefaultDomainTTL
	}
	return d.DefaultTTL
}

// DNSDomainRequest creates or replaces a domain
// (eridian.dns_domain_request/v1). Backend and Name cannot change after
// creation (failed_precondition): moving a domain is a new domain plus an
// import.
type DNSDomainRequest struct {
	Schema            string     `json:"schema"`
	Name              string     `json:"name"`
	Backend           DNSBackend `json:"backend"`
	ProviderID        string     `json:"provider_id,omitempty"`
	NameserverNodeIDs []string   `json:"nameserver_node_ids,omitempty"`
	DefaultTTL        int        `json:"default_ttl,omitempty"`
	SOA               DNSSOA     `json:"soa"`
}

// Validate normalizes (Name to ASCII, SOA names) and checks the request.
// Whether the provider covers the name and the servers can be
// nameservers is checked by the controller.
func (r *DNSDomainRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaDNSDomainRequest); err != nil {
		return err
	}
	n, err := NormalizeDNSName(r.Name, NameHost)
	if err != nil {
		return err.(*Error).WithField("name")
	}
	if !strings.Contains(n, ".") {
		return Errorf(CodeInvalidArgument, "%q is not a domain such as example.com", r.Name).WithField("name")
	}
	r.Name = n
	switch r.Backend {
	case DNSBackendEridian:
		if r.ProviderID != "" {
			return NewError(CodeInvalidArgument, "provider_id applies to backend provider only").WithField("provider_id")
		}
		if len(r.NameserverNodeIDs) > MaxDomainNameservers {
			return Errorf(CodeInvalidArgument, "at most %d nameservers", MaxDomainNameservers).WithField("nameserver_node_ids")
		}
		for i, id := range r.NameserverNodeIDs {
			if err := ValidateID(id, PrefixNode); err != nil || slices.Contains(r.NameserverNodeIDs[:i], id) {
				return Errorf(CodeInvalidArgument, "invalid or duplicate server %q", id).WithField(indexed("nameserver_node_ids", i))
			}
		}
		if err := r.SOA.validate(); err != nil {
			return err
		}
	case DNSBackendProvider:
		if err := ValidateID(r.ProviderID, PrefixDNSProvider); err != nil {
			return NewError(CodeInvalidArgument, "backend provider needs provider_id (a DNS provider, dnsp_...)").WithField("provider_id")
		}
		if len(r.NameserverNodeIDs) > 0 {
			return NewError(CodeInvalidArgument, "nameserver_node_ids apply to backend eridian only").WithField("nameserver_node_ids")
		}
		if r.SOA != (DNSSOA{}) {
			return NewError(CodeInvalidArgument, "soa applies to backend eridian only; the provider keeps the SOA").WithField("soa")
		}
	default:
		return Errorf(CodeInvalidArgument, "backend must be %q or %q, got %q", DNSBackendEridian, DNSBackendProvider, r.Backend).WithField("backend")
	}
	if err := ValidateTTL(r.DefaultTTL); err != nil {
		return err.(*Error).WithField("default_ttl")
	}
	return nil
}

// ---- record sets ----

// RecordOwner says who may change a record set.
type RecordOwner string

const (
	// OwnerUser: the console, API and MCP edit it (default, "").
	OwnerUser RecordOwner = "user"
	// OwnerZone: managed zone DNS (zone_dns.go) keeps it; OwnerRef is the
	// zone (zone_...).
	OwnerZone RecordOwner = "zone"
	// OwnerACME: an ACME DNS-01 challenge; OwnerRef is the certificate
	// (cert_...).
	OwnerACME RecordOwner = "acme"
	// OwnerSystem: derived from the domain itself (apex SOA and NS of a
	// hosted domain); OwnerRef empty.
	OwnerSystem RecordOwner = "system"
	// OwnerNameserver (v50): the address record of an automatic nameserver
	// name at a DNS provider (setting dns.nameserver_domain); OwnerRef is
	// the server (node_...). In hosted domains these sets are derived
	// (OwnerSystem), never stored.
	OwnerNameserver RecordOwner = "nameserver"
	// OwnerService (v51): the address records of a domain of a site service
	// (Service.Delivery.DNS, site_delivery.go); OwnerRef is the service
	// (svc_...).
	OwnerService RecordOwner = "service"
)

// Valid reports whether o is a known owner ("" is OwnerUser).
func (o RecordOwner) Valid() bool {
	return o == "" || o == OwnerUser || o == OwnerZone || o == OwnerACME || o == OwnerSystem || o == OwnerNameserver || o == OwnerService
}

// Editable reports whether users may change a set with this owner.
func (o RecordOwner) Editable() bool { return o == "" || o == OwnerUser }

// DNSRecordSet is all records of one name and type.
type DNSRecordSet struct {
	// Name is relative to the domain ("@" for the apex, "www",
	// "*.cdn", "_dmarc"), ASCII.
	Name string     `json:"name"`
	Type RecordType `json:"type"`
	// TTL in seconds; 0: the domain's default (hosted) or the provider's
	// automatic TTL.
	TTL int `json:"ttl,omitempty"`
	// Values in canonical presentation form (NormalizeRecordValue),
	// sorted; at least one.
	Values []string `json:"values"`
	// Owner and OwnerRef: who keeps the set (RecordOwner). Only sets
	// that are Editable change through change sets.
	Owner    RecordOwner `json:"owner,omitempty"`
	OwnerRef string      `json:"owner_ref,omitempty"`
	// Proxied (Cloudflare only; A, AAAA and CNAME): traffic goes through
	// Cloudflare and the published address is Cloudflare's. nil: not a
	// Cloudflare domain or not applicable.
	Proxied *bool `json:"proxied,omitempty"`
	// Version is opaque: the state of the set when it was read. A change
	// that names it fails with revision_mismatch when the set changed
	// since (provider domains: the provider's record IDs and contents).
	Version string `json:"version,omitempty"`
	// ReadOnly marks a provider record the editor cannot represent or
	// change (ReadOnlyReason says why); change sets may not touch it.
	ReadOnly       bool       `json:"read_only,omitempty"`
	ReadOnlyReason string     `json:"read_only_reason,omitempty"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
}

// Key identifies a record set within a domain ("<name>/<type>").
func (r *DNSRecordSet) Key() string { return RecordKey(r.Name, r.Type) }

// RecordKey is the key of name and type.
func RecordKey(name string, t RecordType) string { return name + "/" + string(t) }

// HostedVersion is the Version of a hosted record set: a digest of TTL,
// values and owner, so equal content has an equal version.
func HostedVersion(r DNSRecordSet) string {
	b, _ := json.Marshal([]any{r.TTL, r.Values, r.Owner, r.OwnerRef})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// NormalizeRecordSet checks one set of domain and puts it in canonical form:
// name relative, values normalized, sorted and unique. hosted says whether
// the domain is hosted (ALIAS allowed, Proxied not).
func NormalizeRecordSet(r *DNSRecordSet, domain string, hosted bool) error {
	n, err := NormalizeRecordName(r.Name, domain)
	if err != nil {
		return err.(*Error).WithField("name")
	}
	r.Name = n
	if !r.Type.Valid() {
		return Errorf(CodeInvalidArgument, "type must be one of A, AAAA, CNAME, ALIAS, MX, TXT, NS, SRV, CAA, got %q", r.Type).WithField("type")
	}
	if err := ValidateTTL(r.TTL); err != nil {
		return err.(*Error).WithField("ttl")
	}
	if !r.Owner.Valid() {
		return Errorf(CodeInvalidArgument, "unknown owner %q", r.Owner).WithField("owner")
	}
	if len(r.Values) == 0 || len(r.Values) > MaxRecordValues {
		return Errorf(CodeInvalidArgument, "1-%d values required", MaxRecordValues).WithField("values")
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(r.Values))
	for i, v := range r.Values {
		c, err := NormalizeRecordValue(r.Type, v)
		if err != nil {
			return err.(*Error).WithField(indexed("values", i))
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	slices.Sort(out)
	r.Values = out
	switch r.Type {
	case RecordCNAME, RecordALIAS:
		if len(r.Values) != 1 {
			return Errorf(CodeInvalidArgument, "a %s has exactly one value", r.Type).WithField("values")
		}
		if r.Values[0] == AbsoluteName(r.Name, domain) {
			return Errorf(CodeInvalidArgument, "a %s cannot point at itself", r.Type).WithField("values")
		}
	case RecordSRV:
		labels := strings.Split(AbsoluteName(r.Name, domain), ".")
		if len(labels) < 3 || !strings.HasPrefix(labels[0], "_") || !strings.HasPrefix(labels[1], "_") {
			return NewError(CodeInvalidArgument, "an SRV name starts with _service._protocol, such as _sip._tcp").WithField("name")
		}
	}
	if r.Type == RecordALIAS {
		if !hosted {
			return NewError(CodeInvalidArgument, "ALIAS records exist on domains hosted on Eridian nameservers only").WithField("type")
		}
		if r.Name != ApexName {
			return NewError(CodeInvalidArgument, "an ALIAS is at the apex (@) only; use a CNAME below it").WithField("name")
		}
	}
	if r.Proxied != nil {
		if hosted {
			return NewError(CodeInvalidArgument, "proxied applies to Cloudflare domains only").WithField("proxied")
		}
		if r.Type != RecordA && r.Type != RecordAAAA && r.Type != RecordCNAME {
			return NewError(CodeInvalidArgument, "proxied applies to A, AAAA and CNAME records only").WithField("proxied")
		}
	}
	if IsWildcard(r.Name) && r.Type == RecordNS {
		return NewError(CodeInvalidArgument, "a wildcard cannot have NS records").WithField("name")
	}
	if s := RecordSetWireSize(AbsoluteName(r.Name, domain), r.Type, r.Values); s > MaxRecordSetWireBytes {
		return Errorf(CodeInvalidArgument, "the record set is %d bytes; at most %d", s, MaxRecordSetWireBytes).WithField("values")
	}
	return nil
}

// CheckRecordSets checks the rules between the sets of one domain
// (normalized by NormalizeRecordSet): one set per name and type, CNAME
// exclusivity, no CNAME at the apex, ALIAS not beside A or AAAA,
// delegations (NS below the apex) alone at their name with only addresses
// (glue) below, at most MaxDomainRecordSets. The apex SOA and NS of a
// hosted domain are not in sets (OwnerSystem; the nameserver adds them).
// The error's field is "record_sets[i]..." of the offending set.
func CheckRecordSets(sets []DNSRecordSet, hosted bool) error {
	if len(sets) > MaxDomainRecordSets {
		return Errorf(CodeInvalidArgument, "at most %d record sets", MaxDomainRecordSets).WithField("record_sets")
	}
	at := map[string][]int{} // name -> indexes
	for i, s := range sets {
		f := indexed("record_sets", i)
		for _, j := range at[s.Name] {
			if sets[j].Type == s.Type {
				return Errorf(CodeInvalidArgument, "two %s sets for %q", s.Type, s.Name).WithField(f)
			}
		}
		at[s.Name] = append(at[s.Name], i)
		if s.Type == RecordCNAME && s.Name == ApexName {
			return NewError(CodeInvalidArgument, "the apex cannot have a CNAME (it has SOA and NS records); use ALIAS on a hosted domain").WithField(f + ".type")
		}
		if hosted && s.Name == ApexName && s.Type == RecordNS {
			return NewError(CodeInvalidArgument, "the apex NS records of a hosted domain follow its nameservers; change nameserver_node_ids instead").WithField(f + ".type")
		}
	}
	names := make([]string, 0, len(at))
	for n := range at {
		names = append(names, n)
	}
	slices.Sort(names) // the same set is reported every time
	for _, name := range names {
		idx := at[name]
		types := make([]RecordType, 0, len(idx))
		for _, i := range idx {
			types = append(types, sets[i].Type)
		}
		first := indexed("record_sets", idx[len(idx)-1])
		if slices.Contains(types, RecordCNAME) && len(types) > 1 {
			return Errorf(CodeInvalidArgument, "%q has a CNAME, so it cannot have other records", name).WithField(first + ".type")
		}
		if slices.Contains(types, RecordALIAS) && (slices.Contains(types, RecordA) || slices.Contains(types, RecordAAAA)) {
			return NewError(CodeInvalidArgument, "the apex has an ALIAS, so it cannot also have A or AAAA records").WithField(first + ".type")
		}
		if name != ApexName && slices.Contains(types, RecordNS) && len(types) > 1 {
			return Errorf(CodeInvalidArgument, "%q is delegated (NS), so it cannot have other records", name).WithField(first + ".type")
		}
	}
	// Below a delegation only glue addresses.
	for _, name := range names {
		idx := at[name]
		if name == ApexName {
			continue
		}
		for parent := name; strings.Contains(parent, "."); {
			_, parent, _ = strings.Cut(parent, ".")
			for _, j := range at[parent] {
				if sets[j].Type != RecordNS {
					continue
				}
				for _, i := range idx {
					if t := sets[i].Type; t != RecordA && t != RecordAAAA {
						return Errorf(CodeInvalidArgument, "%q is below the delegation %q: only A and AAAA (glue) records may be there", name, parent).WithField(indexed("record_sets", i) + ".type")
					}
				}
			}
		}
	}
	return nil
}

// DNSRecordList is GET /api/v1/dns/domains/{id}/records
// (eridian.dns_record_list/v1): every record set, sorted by name then type;
// for hosted domains with the derived apex SOA and NS (OwnerSystem,
// read-only). Provider domains are read live (ReadAt).
type DNSRecordList struct {
	Schema   string         `json:"schema"`
	DomainID string         `json:"domain_id"`
	Domain   string         `json:"domain"`
	Backend  DNSBackend     `json:"backend"`
	Revision uint64         `json:"revision"`
	Serial   uint32         `json:"serial,omitempty"`
	Items    []DNSRecordSet `json:"items"`
	ReadAt   *time.Time     `json:"read_at,omitempty"`
	Warnings []DNSWarning   `json:"warnings,omitempty"`
}

// ---- change sets ----

// DNSChangeOp is what a change does to one set.
type DNSChangeOp string

const (
	DNSUpsert DNSChangeOp = "upsert" // create, or replace TTL, values and proxied
	DNSDelete DNSChangeOp = "delete"
)

// DNSChange is one change of a change set.
type DNSChange struct {
	Op      DNSChangeOp `json:"op"`
	Name    string      `json:"name"`
	Type    RecordType  `json:"type"`
	TTL     int         `json:"ttl,omitempty"`
	Values  []string    `json:"values,omitempty"` // upsert
	Proxied *bool       `json:"proxied,omitempty"`
	// Version is the Version the set had when read; empty: no check (a
	// hosted domain's expected_revision still guards the whole set).
	Version string `json:"version,omitempty"`
}

// DNSChangeSet previews or applies changes to one domain
// (eridian.dns_change_set/v1; POST .../changes/preview and .../changes).
// Apply is all or nothing for hosted domains; provider domains apply in
// order and report each change (DNSChangeResult.Items).
type DNSChangeSet struct {
	Schema string `json:"schema"`
	// ExpectedRevision is the domain revision the changes were made
	// against (required to apply on hosted domains, where every change
	// bumps it): revision_mismatch when it moved.
	ExpectedRevision uint64      `json:"expected_revision,omitempty"`
	Changes          []DNSChange `json:"changes"`
	Comment          string      `json:"comment,omitempty"`
	// UndoOf is the history entry this change set reverses (from POST
	// .../history/{seq}/undo).
	UndoOf uint64 `json:"undo_of,omitempty"`
	// Kind is ChangeKindImport for a change set from POST .../import (its
	// history entry has kind import), else empty (additive, dns_move.go).
	Kind string `json:"kind,omitempty"`
}

// Validate checks the form of a change set. Names and values are checked
// against the domain by NormalizeChange.
func (c *DNSChangeSet) Validate() error {
	if err := CheckSchema(c.Schema, SchemaDNSChangeSet); err != nil {
		return err
	}
	if len(c.Changes) == 0 || len(c.Changes) > MaxDNSChanges {
		return Errorf(CodeInvalidArgument, "1-%d changes required", MaxDNSChanges).WithField("changes")
	}
	if !validText(c.Comment, MaxDNSCommentLen) {
		return Errorf(CodeInvalidArgument, "comment must be at most %d printable bytes", MaxDNSCommentLen).WithField("comment")
	}
	if c.Kind != ChangeKindEdit && c.Kind != ChangeKindImport {
		return Errorf(CodeInvalidArgument, "kind must be empty or %q", ChangeKindImport).WithField("kind")
	}
	if c.Kind == ChangeKindImport && c.UndoOf != 0 {
		return NewError(CodeInvalidArgument, "an import is not an undo").WithField("undo_of")
	}
	for i, ch := range c.Changes {
		f := indexed("changes", i)
		switch ch.Op {
		case DNSUpsert:
			if len(ch.Values) == 0 {
				return NewError(CodeInvalidArgument, "upsert needs values").WithField(f + ".values")
			}
		case DNSDelete:
			if len(ch.Values) > 0 || ch.TTL != 0 || ch.Proxied != nil {
				return NewError(CodeInvalidArgument, "delete takes name, type and version only").WithField(f + ".values")
			}
		default:
			return Errorf(CodeInvalidArgument, "op must be upsert or delete, got %q", ch.Op).WithField(f + ".op")
		}
		if !ch.Type.Valid() {
			return Errorf(CodeInvalidArgument, "unknown record type %q", ch.Type).WithField(f + ".type")
		}
		if len(ch.Version) > 512 || !validText(ch.Version, 512) {
			return NewError(CodeInvalidArgument, "version too long").WithField(f + ".version")
		}
	}
	return nil
}

// NormalizeChange checks change i of a set for domain and returns it
// normalized (name relative; upsert values canonical). Two changes of one
// set in a change set are refused by the controller.
func NormalizeChange(ch DNSChange, domain string, hosted bool) (DNSChange, error) {
	if ch.Op == DNSDelete {
		n, err := NormalizeRecordName(ch.Name, domain)
		if err != nil {
			return ch, err.(*Error).WithField("name")
		}
		ch.Name = n
		return ch, nil
	}
	rs := DNSRecordSet{Name: ch.Name, Type: ch.Type, TTL: ch.TTL, Values: ch.Values, Proxied: ch.Proxied}
	if err := NormalizeRecordSet(&rs, domain, hosted); err != nil {
		return ch, err
	}
	ch.Name, ch.Values = rs.Name, rs.Values
	return ch, nil
}

// DNSChangeAction is what a change does after comparing with the current
// state.
type DNSChangeAction string

const (
	DNSCreate    DNSChangeAction = "create"
	DNSUpdate    DNSChangeAction = "update"
	DNSRemove    DNSChangeAction = "delete"
	DNSUnchanged DNSChangeAction = "unchanged"
)

// DNSChangeItem is one set before and after (nil: absent).
type DNSChangeItem struct {
	Name     string          `json:"name"`
	Type     RecordType      `json:"type"`
	Action   DNSChangeAction `json:"action"`
	Before   *DNSRecordSet   `json:"before,omitempty"`
	After    *DNSRecordSet   `json:"after,omitempty"`
	Warnings []DNSWarning    `json:"warnings,omitempty"`
	// Error is set in DNSChangeResult of a provider domain when this
	// change failed (later changes are not tried).
	Error *Error `json:"error,omitempty"`
}

// DNSWarning is a non-blocking finding about a set or the domain.
type DNSWarning struct {
	Code    string     `json:"code"`
	Name    string     `json:"name,omitempty"`
	Type    RecordType `json:"type,omitempty"`
	Message string     `json:"message"`
}

// Warning codes.
const (
	WarnProxiedExposesAddress = "proxied_exposes_address" // import of a proxied record publishes the real address
	WarnDNSSECAtParent        = "dnssec_at_parent"        // DS records at the parent: remove them before delegating (no DNSSEC signing)
	WarnUnsupportedType       = "unsupported_type"        // record type the editor does not handle (skipped or read-only)
	WarnApexNSReplaced        = "apex_ns_replaced"        // imported apex NS replaced by the domain's nameservers
	WarnSOAIgnored            = "soa_ignored"             // imported SOA replaced by the domain's settings
	WarnApexCNAMEAsAlias      = "apex_cname_as_alias"     // a flattened apex CNAME became an ALIAS
	WarnOutOfZone             = "out_of_zone"             // a record not in the domain (skipped)
	WarnOwnedRecord           = "owned_record"            // the set is kept by a zone or certificate
	WarnNoVersion             = "no_version"              // the change replaces the set as it is now, unread
	WarnTTLRaised             = "ttl_raised"              // TTL below the minimum raised to it
	WarnLowTTLAtProvider      = "provider_ttl"            // the provider does not support the TTL; it uses the nearest
	WarnFewNameservers        = "few_nameservers"         // fewer than two nameservers
	WarnNameserverNotServing  = "nameserver_not_serving"  // an assigned server does not serve the domain
	WarnDuplicateMerged       = "duplicate_merged"        // duplicate import lines merged
	WarnWildcard              = "wildcard"                // a wildcard answers every name below it
	WarnMailRecords           = "mail_records"            // the change touches MX, SPF, DKIM or DMARC
	WarnTransferRefused       = "transfer_refused"        // RFC 2136 primary refuses zone transfers: only the changed names were read and checked (v48 rev 1)
)

// DNSProblem is a blocking finding of a preview: apply would fail.
// Details (v48 rev 1) carry non-secret context; a change refused because
// the set is owned has details "owner" and "owner_ref" (contract 4.1 step
// 3). Additive: older readers ignore it.
type DNSProblem struct {
	Field   string            `json:"field,omitempty"` // e.g. "changes[2].values[0]"
	Code    Code              `json:"code"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}

// OwnedProblem is the problem of change field f ("changes[i]") whose set
// is kept by owner/ref: failed_precondition on f.name with details owner
// and owner_ref.
func OwnedProblem(f string, owner RecordOwner, ref, msg string) DNSProblem {
	return DNSProblem{Field: f + ".name", Code: CodeFailedPrecondition, Message: msg,
		Details: map[string]string{"owner": string(owner), "owner_ref": ref}}
}

// DNSChangePreview answers POST .../changes/preview, POST .../import and
// POST .../history/{seq}/undo (eridian.dns_change_preview/v1). For import
// and undo, ChangeSet is the change set to apply.
type DNSChangePreview struct {
	Schema   string          `json:"schema"`
	DomainID string          `json:"domain_id"`
	Domain   string          `json:"domain"`
	Revision uint64          `json:"revision"`
	Serial   uint32          `json:"serial,omitempty"`
	Items    []DNSChangeItem `json:"items"`
	Problems []DNSProblem    `json:"problems,omitempty"`
	Warnings []DNSWarning    `json:"warnings,omitempty"`
	// Skipped are imported lines left out (import only).
	Skipped   []DNSWarning  `json:"skipped,omitempty"`
	ChangeSet *DNSChangeSet `json:"change_set,omitempty"`
}

// DNSChangeResult answers POST .../changes (eridian.dns_change_result/v1).
type DNSChangeResult struct {
	Schema   string `json:"schema"`
	DomainID string `json:"domain_id"`
	Revision uint64 `json:"revision"`
	Serial   uint32 `json:"serial,omitempty"`
	// HistorySeq is the history entry of the change (hosted domains).
	HistorySeq uint64          `json:"history_seq,omitempty"`
	Items      []DNSChangeItem `json:"items"`
}

// ---- history ----

// DNSHistoryKind says what made a history entry.
type DNSHistoryKind string

const (
	HistoryChange   DNSHistoryKind = "change"   // a change set
	HistoryImport   DNSHistoryKind = "import"   // an applied import
	HistoryUndo     DNSHistoryKind = "undo"     // a change set with undo_of
	HistoryZone     DNSHistoryKind = "zone"     // managed zone records changed
	HistoryACME     DNSHistoryKind = "acme"     // a DNS-01 challenge record
	HistorySettings DNSHistoryKind = "settings" // nameservers, TTL or SOA changed
)

// DNSHistoryEntry is one change of a hosted domain
// (eridian.dns_history_entry/v1; GET .../history pages them newest first).
type DNSHistoryEntry struct {
	Schema    string          `json:"schema"`
	DomainID  string          `json:"domain_id"`
	Seq       uint64          `json:"seq"` // per domain, from 1
	At        time.Time       `json:"at"`
	Actor     Actor           `json:"actor"`
	ActorName string          `json:"actor_name,omitempty"`
	Kind      DNSHistoryKind  `json:"kind"`
	Comment   string          `json:"comment,omitempty"`
	Revision  uint64          `json:"revision"`
	Serial    uint32          `json:"serial"`
	UndoOf    uint64          `json:"undo_of,omitempty"`
	Items     []DNSChangeItem `json:"items"`
}

// ---- import and export ----

// DNSImportSource is where an import reads records.
type DNSImportSource string

const (
	ImportZoneFile DNSImportSource = "zonefile" // RFC 1035 master file text
	ImportProvider DNSImportSource = "provider" // the zone of the same name at a DNS provider
)

// DNSImportMode says what happens to sets the source does not have.
type DNSImportMode string

const (
	ImportMerge   DNSImportMode = "merge"   // keep them (default)
	ImportReplace DNSImportMode = "replace" // delete the editable ones
)

// DNSImportRequest previews an import into a domain
// (eridian.dns_import_request/v1; POST .../import). The answer is a
// DNSChangePreview whose ChangeSet is then applied as usual.
type DNSImportRequest struct {
	Schema     string          `json:"schema"`
	Source     DNSImportSource `json:"source"`
	Content    string          `json:"content,omitempty"`     // zonefile
	ProviderID string          `json:"provider_id,omitempty"` // provider
	Mode       DNSImportMode   `json:"mode,omitempty"`
}

// Validate checks the request.
func (r *DNSImportRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaDNSImportRequest); err != nil {
		return err
	}
	switch r.Source {
	case ImportZoneFile:
		if r.Content == "" || len(r.Content) > MaxZoneFileBytes {
			return Errorf(CodeInvalidArgument, "content must be 1 to %d bytes of zone file text", MaxZoneFileBytes).WithField("content")
		}
		if r.ProviderID != "" {
			return NewError(CodeInvalidArgument, "provider_id applies to source provider only").WithField("provider_id")
		}
	case ImportProvider:
		if err := ValidateID(r.ProviderID, PrefixDNSProvider); err != nil {
			return NewError(CodeInvalidArgument, "source provider needs provider_id (dnsp_...)").WithField("provider_id")
		}
		if r.Content != "" {
			return NewError(CodeInvalidArgument, "content applies to source zonefile only").WithField("content")
		}
	default:
		return Errorf(CodeInvalidArgument, "source must be zonefile or provider, got %q", r.Source).WithField("source")
	}
	if r.Mode != "" && r.Mode != ImportMerge && r.Mode != ImportReplace {
		return Errorf(CodeInvalidArgument, "mode must be merge or replace, got %q", r.Mode).WithField("mode")
	}
	return nil
}

// ZoneFileContentType is the media type of GET .../zonefile (RFC 4027).
const ZoneFileContentType = "text/dns"

// ---- delegation ----

// DelegationState is the result of a delegation check.
type DelegationState string

const (
	DelegationUnchecked    DelegationState = "unchecked"
	DelegationOK           DelegationState = "ok"            // parent lists exactly the nameservers, each answers authoritatively with the serial
	DelegationNotDelegated DelegationState = "not_delegated" // parent lists none of them
	DelegationMismatch     DelegationState = "mismatch"      // parent lists others or only some
	DelegationLame         DelegationState = "lame"          // listed, but some do not answer authoritatively
	DelegationStaleSerial  DelegationState = "stale_serial"  // answering, some with an older serial
	DelegationError        DelegationState = "error"         // the check itself failed
)

// DNSNameserverTarget is one nameserver of a domain as the registrar needs it.
type DNSNameserverTarget struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	Name     string `json:"name"` // public name (NS target)
	// Addresses are the public addresses glue needs (reach role dns,
	// else the server's public address); Glue says whether the registrar
	// needs them (the name is inside the domain).
	Addresses []string `json:"addresses,omitempty"`
	Glue      bool     `json:"glue,omitempty"`
	Problems  []string `json:"problems,omitempty"`
}

// DNSServerCheck is one nameserver's answer in a delegation check.
type DNSServerCheck struct {
	Name          string `json:"name"`
	Address       string `json:"address"`
	Authoritative bool   `json:"authoritative"`
	Serial        uint32 `json:"serial,omitempty"`
	Error         string `json:"error,omitempty"`
}

// DNSDelegationCheck is what the parent zone and the nameservers say.
type DNSDelegationCheck struct {
	CheckedAt time.Time       `json:"checked_at"`
	State     DelegationState `json:"state"`
	Message   string          `json:"message,omitempty"`
	// ParentNS are the NS names the parent's servers return; Missing and
	// Extra compare them with the domain's nameservers.
	ParentNS []string `json:"parent_ns"`
	Missing  []string `json:"missing,omitempty"`
	Extra    []string `json:"extra,omitempty"`
	// GlueOK: every glue address the parent returns is a current
	// address of the nameserver.
	GlueOK bool `json:"glue_ok"`
	// DSAtParent: the parent has DS records (DNSSEC on). Eridian does not
	// sign, so resolution breaks until they are removed.
	DSAtParent bool             `json:"ds_at_parent,omitempty"`
	Servers    []DNSServerCheck `json:"servers"`
}

// DNSDelegation is GET .../delegation and POST .../delegation/check
// (eridian.dns_delegation/v1): what to enter at the registrar and the last
// check.
type DNSDelegation struct {
	Schema      string                `json:"schema"`
	DomainID    string                `json:"domain_id"`
	Domain      string                `json:"domain"`
	Nameservers []DNSNameserverTarget `json:"nameservers"`
	// Instructions are the registrar steps in order (plain sentences).
	Instructions []string            `json:"instructions"`
	Check        *DNSDelegationCheck `json:"check,omitempty"`
}

// ---- nameserver status ----

// NameserverDomainState is a server's state for one domain.
type NameserverDomainState string

const (
	NSServing     NameserverDomainState = "serving"     // answers with the delivered serial
	NSLoading     NameserverDomainState = "loading"     // fetching or loading the delivered content
	NSStale       NameserverDomainState = "stale"       // answers with an older serial (fetch failing)
	NSExpired     NameserverDomainState = "expired"     // no contact for SOA expire: answers SERVFAIL
	NSError       NameserverDomainState = "error"       // cannot load the content
	NSNotServing  NameserverDomainState = "not_serving" // controller view: assigned, nameserver off or not listening
	NSOffline     NameserverDomainState = "offline"     // controller view: no heartbeat
	NSUnsupported NameserverDomainState = "unsupported" // controller view: build without the nameserver
)

// DNSDomainServer is one assigned server's state for a domain.
type DNSDomainServer struct {
	NodeID     string                `json:"node_id"`
	NodeName   string                `json:"node_name"`
	Name       string                `json:"name,omitempty"` // public name
	State      NameserverDomainState `json:"state"`
	Serial     uint32                `json:"serial,omitempty"`
	Error      string                `json:"error,omitempty"`
	ReportedAt *time.Time            `json:"reported_at,omitempty"`
}

// DNSDomainStatus is GET .../status (eridian.dns_domain_status/v1).
type DNSDomainStatus struct {
	Schema   string            `json:"schema"`
	DomainID string            `json:"domain_id"`
	Serial   uint32            `json:"serial"`
	SHA256   string            `json:"sha256"`
	Servers  []DNSDomainServer `json:"servers"`
}

// DNSNameserver is one server in GET /api/v1/dns/nameservers.
type DNSNameserver struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	Version  string `json:"version,omitempty"`
	// Supported: the server's build has the nameserver.
	Supported bool `json:"supported"`
	// Enabled, PublicName and Listen are its resolved node settings.
	Enabled    bool   `json:"enabled"`
	PublicName string `json:"public_name,omitempty"`
	Listen     string `json:"listen,omitempty"`
	// Addresses are the public addresses glue would use.
	Addresses []string `json:"addresses,omitempty"`
	// DomainIDs are the domains it is assigned to.
	DomainIDs []string `json:"domain_ids,omitempty"`
	// Problems say why it cannot serve (e.g. no public name, port 53 not
	// reachable, exposure internal).
	Problems []string `json:"problems,omitempty"`
	// HostFirewall (1.4.1, card B11 gap) is the server's own firewall as
	// its cloud install recorded it (CloudServer.HostFirewall);
	// HostFirewallEridian means no provider firewall filters it and port
	// 53 is opened by its nftables while the nameserver switch is on.
	// Absent for servers Eridian did not create.
	HostFirewall string            `json:"host_firewall,omitempty"`
	Report       *NameserverReport `json:"report,omitempty"`
	ReportedAt   *time.Time        `json:"reported_at,omitempty"`
	// Automatic names (v50, setting dns.nameserver_domain; all absent
	// from older controllers). PublicNameSource says where PublicName
	// comes from: manual (the server's own nameserver.public_name) or auto
	// (ns<Number>.<nameserver domain>); empty without a name.
	PublicNameSource NameserverNameSource `json:"public_name_source,omitempty"`
	// Number is the server's number while automatic names are on; it is
	// kept while a manual name overrides the automatic one.
	Number int `json:"number,omitempty"`
	// RecordState is the state of the name's A/AAAA records in the
	// nameserver domain; absent while automatic names are off, the
	// nameserver is off or the name is outside that domain. RecordError
	// says why it is not in_sync.
	RecordState NameserverRecordState `json:"record_state,omitempty"`
	RecordError string                `json:"record_error,omitempty"`
	// RecordFound (clash only) are the sets found at the name.
	RecordFound []NameserverFoundRecord `json:"record_found,omitempty"`
	// CanTakeOver (clash only): POST .../take-over can replace them.
	CanTakeOver bool `json:"can_take_over,omitempty"`
}

// NameserverNameSource says where a server's nameserver name comes from.
type NameserverNameSource string

const (
	NameSourceManual NameserverNameSource = "manual"
	NameSourceAuto   NameserverNameSource = "auto"
)

// NameserverRecordState is the state of a nameserver name's address
// records.
type NameserverRecordState string

const (
	NSRecordInSync  NameserverRecordState = "in_sync" // published with the server's addresses
	NSRecordPending NameserverRecordState = "pending" // not written yet
	NSRecordClash   NameserverRecordState = "clash"   // other records hold the name; never overwritten without take-over
	NSRecordError   NameserverRecordState = "error"   // cannot be written (no public address, provider failure, name used twice)
)

// NameserverFoundRecord is a record set found at a nameserver's name.
type NameserverFoundRecord struct {
	Type     RecordType  `json:"type"`
	Values   []string    `json:"values"`
	Owner    RecordOwner `json:"owner,omitempty"`
	OwnerRef string      `json:"owner_ref,omitempty"`
	// ReadOnly: the provider holds it in a form Eridian does not write (an
	// alias, a routing policy); Proxied: Cloudflare answers its own
	// addresses, so even equal values do not lead to the server.
	ReadOnly bool `json:"read_only,omitempty"`
	Proxied  bool `json:"proxied,omitempty"`
}

// AutoNameserverName is the automatic name of number n in domain.
func AutoNameserverName(n int, domain string) string { return fmt.Sprintf("ns%d.%s", n, domain) }

// NameserverNumber is the number n when name is ns<n>.domain in canonical
// form (n from 1, no leading zeros), else 0.
func NameserverNumber(name, domain string) int {
	label, ok := strings.CutSuffix(name, "."+domain)
	if !ok {
		return 0
	}
	digits, ok := strings.CutPrefix(label, "ns")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 1 || n > MaxNameserverNumber || strconv.Itoa(n) != digits {
		return 0
	}
	return n
}

// MaxNameserverNumber bounds automatic nameserver numbers.
const MaxNameserverNumber = 99999

// SettingDNSNameserverDomain is the cluster setting naming the domain
// (dnsd_...) whose ns1, ns2, ... names the controller gives to servers with
// nameserver.enabled (v50; empty: every server's name is typed by hand).
const SettingDNSNameserverDomain = "dns.nameserver_domain"

// DNSNameserverList is GET /api/v1/dns/nameservers
// (eridian.dns_nameserver_list/v1): every approved server.
// NameserverDomainID and NameserverDomainName (v50) name the domain of
// automatic nameserver names, absent while they are off.
type DNSNameserverList struct {
	Schema               string          `json:"schema"`
	Items                []DNSNameserver `json:"items"`
	NameserverDomainID   string          `json:"nameserver_domain_id,omitempty"`
	NameserverDomainName string          `json:"nameserver_domain_name,omitempty"`
}

// ---- node settings ----

// Node settings of the nameserver (catalog section nameserver). They are
// node keys like any other (server -> group -> cluster -> built-in) but
// never travel in ClusterSnapshot.node_settings: builds before v48 refuse
// a snapshot with a node key they do not know. The controller strips them
// from node_settings (IsNameserverKey) and delivers the result in
// ClusterSnapshot.nameserver, to servers whose build has the nameserver.
// They join NodeSettingKeys in the same change that adds that stripping
// (card D2), never earlier.
const (
	NodeKeyNameserverEnabled    = "nameserver.enabled"
	NodeKeyNameserverPublicName = "nameserver.public_name"
	NodeKeyNameserverListen     = "nameserver.listen"
	SettingsSectionNameserver   = "nameserver"
	// DefaultNameserverListen is UDP and TCP port 53 on every interface.
	DefaultNameserverListen = ":53"
)

// NameserverSettingKeys are the nameserver's node keys.
func NameserverSettingKeys() []SettingKey {
	node := func(k SettingKey) SettingKey {
		k.Scope, k.AppliesTo, k.Section = SettingsScopeNode, SettingsAppliesNodes, SettingsSectionNameserver
		return k
	}
	return []SettingKey{
		node(SettingKey{Key: NodeKeyNameserverEnabled, Title: "Nameserver",
			Help: "Answer DNS queries for the hosted domains this server is assigned to (UDP and TCP).",
			Type: SettingBool, Default: json.RawMessage(`false`)}),
		node(SettingKey{Key: NodeKeyNameserverPublicName, Title: "Nameserver name",
			Help: "The name registrars and NS records use for this server, such as ns1.example.com. Set it per server; it must resolve to the server's public address. Not set: the automatic name (ns1, ns2, ... in the cluster setting dns.nameserver_domain), if that is on.",
			Type: SettingString, Default: json.RawMessage(`""`), MaxLen: MaxDNSNameLen}),
		node(SettingKey{Key: NodeKeyNameserverListen, Title: "Nameserver listener",
			Help: "host:port the nameserver listens on, UDP and TCP. Public nameservers must be reached on port 53.",
			Type: SettingString, Default: json.RawMessage(`":53"`), MaxLen: 255}),
	}
}

// NameserverSettingSection is the console section of the keys.
func NameserverSettingSection() SettingSection {
	return SettingSection{ID: SettingsSectionNameserver, Title: "Nameserver",
		Description: "Whether each server answers DNS for hosted domains, under which name and on which address."}
}

// IsNameserverKey reports whether key is a nameserver node key.
func IsNameserverKey(key string) bool { return strings.HasPrefix(key, "nameserver.") }

// CheckNameserverValue validates and canonicalizes one nameserver value.
func CheckNameserverValue(key string, raw json.RawMessage) (json.RawMessage, error) {
	var k *SettingKey
	for _, c := range NameserverSettingKeys() {
		if c.Key == key {
			k = &c
			break
		}
	}
	if k == nil {
		return nil, Errorf(CodeInvalidArgument, "unknown nameserver setting %q", key).WithField("values." + key)
	}
	c, err := k.CheckValue(raw)
	if err != nil {
		return nil, err
	}
	var s string
	switch key {
	case NodeKeyNameserverPublicName:
		_ = json.Unmarshal(c, &s)
		if s == "" {
			return c, nil
		}
		n, err := NormalizeDNSName(s, NameHost)
		if err != nil || !strings.Contains(n, ".") {
			return nil, NewError(CodeInvalidArgument, "must be a host name such as ns1.example.com").WithField("values." + key)
		}
		b, _ := json.Marshal(n)
		return b, nil
	case NodeKeyNameserverListen:
		_ = json.Unmarshal(c, &s)
		if err := ValidateListenAddress(s, false); err != nil {
			return nil, NewError(CodeInvalidArgument, "must be host:port").WithField("values." + key)
		}
	}
	return c, nil
}

// ---- delivery to nodes ----

// Nameserver features a build reports in Heartbeat.nameserver.features.
const (
	// FeatureNameserver: authoritative UDP and TCP answers for delivered
	// domains (A, AAAA, CNAME, MX, TXT, NS, SRV, CAA, SOA, delegations
	// with glue, wildcards, EDNS, truncation).
	FeatureNameserver = "nameserver"
	// FeatureDNSAlias: ALIAS at the apex answered with the target's
	// addresses. Domains with an ALIAS go only to servers that have it.
	FeatureDNSAlias = "alias"
)

// NodeNameserver is ClusterSnapshot.nameserver: present when the server's
// nameserver is enabled and its build has the nameserver.
type NodeNameserver struct {
	Listen     string `json:"listen"`
	PublicName string `json:"public_name,omitempty"`
	// Domains are those the server answers for, sorted by ID.
	Domains []NodeDNSDomain `json:"domains,omitempty"`
}

// NodeDNSDomain names one domain's content: the server fetches GET
// /node/v1/dns/zones/{id}/{sha256} (a NameserverZone of Size bytes) and
// checks the digest. Never the content itself: snapshots stay small.
type NodeDNSDomain struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Serial uint32 `json:"serial"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Validate checks NodeNameserver invariants.
func (n *NodeNameserver) Validate() error {
	if err := ValidateListenAddress(n.Listen, false); err != nil {
		return err.(*Error).WithField("nameserver.listen")
	}
	if n.PublicName != "" {
		if err := ValidateDNSName(n.PublicName, NameHost); err != nil {
			return err.(*Error).WithField("nameserver.public_name")
		}
	}
	if len(n.Domains) > MaxDNSDomains {
		return Errorf(CodeInvalidArgument, "at most %d domains", MaxDNSDomains).WithField("nameserver.domains")
	}
	for i, d := range n.Domains {
		f := indexed("nameserver.domains", i)
		if err := ValidateID(d.ID, PrefixDNSDomain); err != nil || (i > 0 && n.Domains[i-1].ID >= d.ID) {
			return NewError(CodeInvalidArgument, "invalid, duplicate or unsorted domain id").WithField(f + ".id")
		}
		if err := ValidateDNSName(d.Name, NameHost); err != nil {
			return err.(*Error).WithField(f + ".name")
		}
		if !ValidSHA256Hex(d.SHA256) {
			return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField(f + ".sha256")
		}
		if d.Size <= 0 || d.Size > MaxNameserverZoneSize {
			return Errorf(CodeInvalidArgument, "size must be 1..%d bytes", MaxNameserverZoneSize).WithField(f + ".size")
		}
	}
	return nil
}

// NameserverRecordSet is one set as a nameserver answers it: TTL resolved.
type NameserverRecordSet struct {
	Name   string     `json:"name"`
	Type   RecordType `json:"type"`
	TTL    int        `json:"ttl"`
	Values []string   `json:"values"`
}

// NameserverZone is a domain's content as nameservers fetch it
// (eridian.nameserver_zone/v1). Its digest (NameserverZoneDigest of the
// exact bytes served) is NodeDNSDomain.sha256. SOA is resolved
// (EffectiveSOA); Nameservers are the apex NS names in order.
type NameserverZone struct {
	Schema      string                `json:"schema"`
	DomainID    string                `json:"domain_id"`
	Name        string                `json:"name"`
	Serial      uint32                `json:"serial"`
	SOA         DNSSOA                `json:"soa"`
	Nameservers []string              `json:"nameservers"`
	RecordSets  []NameserverRecordSet `json:"record_sets"`
	GeneratedAt time.Time             `json:"generated_at"`
}

// Validate checks a NameserverZone fully: a server must never answer from
// content it would not accept from the API.
func (z *NameserverZone) Validate() error {
	if err := CheckSchema(z.Schema, SchemaNameserverZone); err != nil {
		return err
	}
	if err := ValidateID(z.DomainID, PrefixDNSDomain); err != nil {
		return err.(*Error).WithField("domain_id")
	}
	if err := ValidateDNSName(z.Name, NameHost); err != nil {
		return err.(*Error).WithField("name")
	}
	if z.Serial == 0 {
		return NewError(CodeInvalidArgument, "serial starts at 1").WithField("serial")
	}
	soa := z.SOA
	if err := soa.validate(); err != nil {
		return err
	}
	if soa != z.SOA || z.SOA.PrimaryNS == "" || z.SOA.Contact == "" || z.SOA.Refresh == 0 || z.SOA.Retry == 0 || z.SOA.Expire == 0 || z.SOA.NegativeTTL == 0 {
		return NewError(CodeInvalidArgument, "soa must be resolved and canonical").WithField("soa")
	}
	if len(z.Nameservers) == 0 || len(z.Nameservers) > MaxDomainNameservers {
		return Errorf(CodeInvalidArgument, "1-%d nameservers", MaxDomainNameservers).WithField("nameservers")
	}
	for i, n := range z.Nameservers {
		if ValidateDNSName(n, NameHost) != nil || slices.Contains(z.Nameservers[:i], n) {
			return NewError(CodeInvalidArgument, "invalid or duplicate nameserver").WithField(indexed("nameservers", i))
		}
	}
	sets := make([]DNSRecordSet, len(z.RecordSets))
	for i, r := range z.RecordSets {
		f := indexed("record_sets", i)
		if r.TTL < MinRecordTTL || r.TTL > MaxRecordTTL {
			return Errorf(CodeInvalidArgument, "ttl must be %d to %d", MinRecordTTL, MaxRecordTTL).WithField(f + ".ttl")
		}
		rs := DNSRecordSet{Name: r.Name, Type: r.Type, TTL: r.TTL, Values: slices.Clone(r.Values)}
		if err := NormalizeRecordSet(&rs, z.Name, true); err != nil {
			e := err.(*Error)
			return e.WithField(f + "." + e.Field)
		}
		if rs.Name != r.Name || !slices.Equal(rs.Values, r.Values) {
			return NewError(CodeInvalidArgument, "record set is not in canonical form").WithField(f)
		}
		sets[i] = rs
	}
	return CheckRecordSets(sets, true)
}

// NameserverZoneDigest is the digest of a NameserverZone's bytes.
func NameserverZoneDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ---- heartbeat report ----

// NameserverCounters are cumulative since the agent started (BootID).
type NameserverCounters struct {
	Queries   uint64 `json:"queries"`
	NoError   uint64 `json:"noerror"`
	NXDomain  uint64 `json:"nxdomain"`
	Refused   uint64 `json:"refused"`
	ServFail  uint64 `json:"servfail"`
	Truncated uint64 `json:"truncated"`
	TCP       uint64 `json:"tcp"`
	Dropped   uint64 `json:"dropped,omitempty"` // malformed or over the rate limit
}

// NameserverDomainReport is a server's state for one delivered domain.
type NameserverDomainReport struct {
	ID       string                `json:"id"`
	Serial   uint32                `json:"serial,omitempty"` // being answered (0: none)
	SHA256   string                `json:"sha256,omitempty"`
	State    NameserverDomainState `json:"state"`
	Error    string                `json:"error,omitempty"`
	LoadedAt *time.Time            `json:"loaded_at,omitempty"`
}

// NameserverReport is Heartbeat.nameserver: sent by every build with the
// nameserver, also while it is off, so the controller knows the server can
// be one. Builds before v48 send none.
type NameserverReport struct {
	Features []string `json:"features"`
	// Listening: the UDP and TCP sockets of Listen are open.
	Listening bool                     `json:"listening"`
	Listen    string                   `json:"listen,omitempty"`
	Domains   []NameserverDomainReport `json:"domains,omitempty"`
	Counters  NameserverCounters       `json:"counters"`
	// LastError is the last listener or load failure.
	LastError   string     `json:"last_error,omitempty"`
	LastErrorAt *time.Time `json:"last_error_at,omitempty"`
}

// Has reports whether r lists feature f.
func (r *NameserverReport) Has(f string) bool { return r != nil && slices.Contains(r.Features, f) }

func (r *NameserverReport) validate() error {
	if len(r.Features) > maxFeatureNames {
		return Errorf(CodeInvalidArgument, "at most %d features", maxFeatureNames).WithField("nameserver.features")
	}
	for i, f := range r.Features {
		if !featureNameRe.MatchString(f) || slices.Contains(r.Features[:i], f) {
			return Errorf(CodeInvalidArgument, "invalid or duplicate feature %q", f).WithField(indexed("nameserver.features", i))
		}
	}
	if r.Listen != "" {
		if err := ValidateListenAddress(r.Listen, false); err != nil {
			return err.(*Error).WithField("nameserver.listen")
		}
	}
	if len(r.Domains) > MaxDNSDomains {
		return Errorf(CodeInvalidArgument, "at most %d domains", MaxDNSDomains).WithField("nameserver.domains")
	}
	for i, d := range r.Domains {
		f := indexed("nameserver.domains", i)
		if ValidateID(d.ID, PrefixDNSDomain) != nil || slices.ContainsFunc(r.Domains[:i], func(o NameserverDomainReport) bool { return o.ID == d.ID }) {
			return NewError(CodeInvalidArgument, "invalid or duplicate domain id").WithField(f + ".id")
		}
		if d.SHA256 != "" && !ValidSHA256Hex(d.SHA256) {
			return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField(f + ".sha256")
		}
		if !featureNameRe.MatchString(string(d.State)) {
			return NewError(CodeInvalidArgument, "malformed state").WithField(f + ".state")
		}
		if !validText(d.Error, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "error must be at most %d printable bytes", maxMessageLen).WithField(f + ".error")
		}
	}
	if !validText(r.LastError, maxMessageLen) {
		return Errorf(CodeInvalidArgument, "last_error must be at most %d printable bytes", maxMessageLen).WithField("nameserver.last_error")
	}
	return nil
}

// ---- alerts and audit ----

// Alert kinds of the DNS editor (ops inbox; source AlertSourceDNS, subject
// the domain or the server, key "<kind>:<id>").
const (
	AlertDNSNameserverDown  = "dns_nameserver_down" // an assigned server does not serve the current serial for 5 minutes
	AlertDNSDelegation      = "dns_delegation"      // the last delegation check is not ok
	AlertDNSProviderError   = "dns_provider_error"  // a provider domain cannot be read
	AlertSourceDNS          = "dns"
	AuditDNSRecordsChanged  = "dns.records_changed"
	AuditDNSRecordsImported = "dns.records_imported"
	AuditDNSChangeUndone    = "dns.change_undone"
	AuditDNSDelegationCheck = "dns.delegation_checked"
	// AuditDNSNameserverTakeOver (v50): an operator let Eridian replace the
	// records found at a nameserver's name (subject the server).
	AuditDNSNameserverTakeOver = "dns.nameserver_records_taken_over"
	// AuditDNSNameserverNumber (v50): a server got, lost or changed its
	// automatic nameserver number (subject the server).
	AuditDNSNameserverNumber = "dns.nameserver_number_changed"
)

// String helps logs and errors name a domain.
func (d *DNSDomain) String() string { return fmt.Sprintf("%s (%s)", d.Name, d.ID) }
