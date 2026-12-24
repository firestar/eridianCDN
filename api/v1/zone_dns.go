package v1

import (
	"slices"
	"time"
)

// Managed zone DNS records (v41). A zone route may name a DNS provider
// (the same dns_provider resources ACME DNS-01 uses, acme_dns.go); the
// controller then keeps the zone's address records correct through the
// provider's API:
//
//   - the zone hostname (ZoneRoute.Hostname) -> the public addresses of
//     the zone's lookup nodes (role "zone");
//   - <edge label>.<edge domain> (EdgeHost) -> the public address of each
//     edge that may serve the zone: edges of the zone's site (role
//     "edge") and of its fallback site (role "fallback_edge").
//
// Only approved, non-decommissioned nodes with a known public address
// count; held or draining edges keep their record. The controller changes
// only records it created (ownership is tracked on the controller); a
// record that already exists with other values is a conflict and is left
// alone unless Adopt is set or an operator adopts that one record. Records
// it created are removed when nothing wants them any more (node removed,
// zone deleted, DNS management turned off). Reconciliation runs on every
// relevant change and at least every ZoneDNSInterval.

// Zone DNS schemas.
const (
	SchemaZoneDNSStatus = "eridian.zone_dns_status/v1"
	SchemaZoneDNSAdopt  = "eridian.zone_dns_adopt/v1"
)

// ZoneDNSInterval bounds the time between two reconcile passes of a zone.
const ZoneDNSInterval = 5 * time.Minute

// DefaultZoneDNSTTL is the TTL of managed address records (seconds).
const DefaultZoneDNSTTL = 300

// Address families of managed records.
const (
	DNSFamiliesIPv4 = "ipv4" // A records only
	DNSFamiliesDual = "dual" // A and AAAA when an IPv6 address is known (default)
)

// ZoneDNS turns on managed DNS records for a zone route (ZoneRoute.DNS,
// ZoneRouteRequest.DNS; nil: the operator manages DNS).
type ZoneDNS struct {
	// ProviderID is the DNS provider (dnsp_...); its zones must cover the
	// zone hostname and the edge domain.
	ProviderID string `json:"provider_id"`
	// TTL of the records in seconds (0: DefaultZoneDNSTTL; MinDNSTTL to
	// MaxDNSTTL; the console offers 60, 300, 3600).
	TTL int `json:"ttl,omitempty"`
	// Adopt replaces records that already exist with other values (take
	// over). Off: they are reported as conflicts and left alone. With a
	// provider of kind eridian, turning it on (or moving the names of a zone
	// that has it on) needs dns.edit (contract v48 section 21 revision 3).
	Adopt bool `json:"adopt,omitempty"`
	// Families is DNSFamiliesDual (default, "") or DNSFamiliesIPv4.
	Families string `json:"families,omitempty"`
}

// EffectiveTTL is TTL with the default applied.
func (d *ZoneDNS) EffectiveTTL() int {
	if d == nil || d.TTL == 0 {
		return DefaultZoneDNSTTL
	}
	return d.TTL
}

// Validate checks ZoneDNS field formats (whether the provider exists and
// covers the names is checked by the controller).
func (d *ZoneDNS) Validate() error {
	if d == nil {
		return nil
	}
	if err := ValidateID(d.ProviderID, PrefixDNSProvider); err != nil {
		return err.(*Error).WithField("dns.provider_id")
	}
	if d.TTL != 0 && (d.TTL < MinDNSTTL || d.TTL > MaxDNSTTL) {
		return Errorf(CodeInvalidArgument, "dns.ttl must be between %d and %d seconds", MinDNSTTL, MaxDNSTTL).WithField("dns.ttl")
	}
	if d.Families != "" && d.Families != DNSFamiliesIPv4 && d.Families != DNSFamiliesDual {
		return Errorf(CodeInvalidArgument, "dns.families must be %q or %q", DNSFamiliesDual, DNSFamiliesIPv4).WithField("dns.families")
	}
	return nil
}

// ZoneDNSRole says why a record is wanted.
type ZoneDNSRole string

const (
	ZoneDNSRoleZone         ZoneDNSRole = "zone"          // zone hostname -> lookups
	ZoneDNSRoleEdge         ZoneDNSRole = "edge"          // edge host of the zone's site
	ZoneDNSRoleFallbackEdge ZoneDNSRole = "fallback_edge" // edge host of the fallback site
	ZoneDNSRoleStale        ZoneDNSRole = "stale"         // created by Eridian, no longer wanted
)

// ZoneDNSState is the state of one managed record.
type ZoneDNSState string

const (
	ZoneDNSInSync   ZoneDNSState = "in_sync"
	ZoneDNSPending  ZoneDNSState = "pending" // not checked yet
	ZoneDNSCreating ZoneDNSState = "creating"
	ZoneDNSUpdating ZoneDNSState = "updating"
	ZoneDNSRemoving ZoneDNSState = "removing"
	// ZoneDNSConflict: the name already has other values that Eridian did
	// not create and may not replace (Adopt off).
	ZoneDNSConflict ZoneDNSState = "conflict"
	// ZoneDNSError: the provider refused or failed; retried with backoff.
	ZoneDNSError ZoneDNSState = "error"
	// ZoneDNSNoAddress: a wanted name has no node with a public address
	// of the family yet (nothing is written).
	ZoneDNSNoAddress ZoneDNSState = "no_address"
)

// ZoneDNSRecord is one managed name and type of a zone.
type ZoneDNSRecord struct {
	Name string      `json:"name"` // fully qualified, lowercase, no trailing dot
	Type string      `json:"type"` // "A" or "AAAA"
	Role ZoneDNSRole `json:"role"`
	// NodeIDs/NodeNames are the nodes whose addresses are wanted.
	NodeIDs   []string `json:"node_ids,omitempty"`
	NodeNames []string `json:"node_names,omitempty"`
	// Wanted are the values Eridian wants (sorted); empty for stale.
	Wanted []string `json:"wanted"`
	// Found are the values the provider returned on the last check.
	Found []string     `json:"found"`
	State ZoneDNSState `json:"state"`
	// Reason explains conflict, error and no_address states.
	Reason string `json:"reason,omitempty"`
	// Managed: Eridian created or adopted the record and may change it.
	Managed   bool       `json:"managed"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	ChangedAt *time.Time `json:"changed_at,omitempty"`
}

// ZoneDNSStatus is GET /api/v1/zones/{id}/dns (eridian.zone_dns_status/v1).
type ZoneDNSStatus struct {
	Schema string `json:"schema"`
	ZoneID string `json:"zone_id"`
	// DNS is the zone's setting (nil: not managed; Records then lists
	// only stale records still being removed).
	DNS          *ZoneDNS        `json:"dns,omitempty"`
	ProviderName string          `json:"provider_name,omitempty"`
	ProviderKind DNSProviderKind `json:"provider_kind,omitempty"`
	Records      []ZoneDNSRecord `json:"records"`
	// Counts by state.
	InSync    int `json:"in_sync"`
	Conflicts int `json:"conflicts"`
	Errors    int `json:"errors"`
	Pending   int `json:"pending"` // pending, creating, updating, removing, no_address
	// LastSync is the end of the last reconcile pass; NextSync the latest
	// time of the next one.
	LastSync  *time.Time `json:"last_sync,omitempty"`
	NextSync  *time.Time `json:"next_sync,omitempty"`
	LastError string     `json:"last_error,omitempty"` // provider-level failure of the last pass
}

// Count fills the state counters from Records.
func (s *ZoneDNSStatus) Count() {
	s.InSync, s.Conflicts, s.Errors, s.Pending = 0, 0, 0, 0
	for _, r := range s.Records {
		switch r.State {
		case ZoneDNSInSync:
			s.InSync++
		case ZoneDNSConflict:
			s.Conflicts++
		case ZoneDNSError:
			s.Errors++
		default:
			s.Pending++
		}
	}
}

// ZoneDNSAdopt takes over one conflicting record (POST
// /api/v1/zones/{id}/dns/adopt, eridian.zone_dns_adopt/v1): its values
// are replaced by the wanted ones and Eridian manages it from then on.
type ZoneDNSAdopt struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Type   string `json:"type"`
}

// Validate checks ZoneDNSAdopt invariants.
func (r *ZoneDNSAdopt) Validate() error {
	if err := CheckSchema(r.Schema, SchemaZoneDNSAdopt); err != nil {
		return err
	}
	if err := ValidateDomain(r.Name); err != nil {
		return err.(*Error).WithField("name")
	}
	if !slices.Contains([]string{"A", "AAAA"}, r.Type) {
		return NewError(CodeInvalidArgument, `type must be "A" or "AAAA"`).WithField("type")
	}
	return nil
}

// Alert kinds raised by the zone DNS reconciler (ops inbox): the alerts'
// condition; their source is AlertSourceZoneDNS, their subject the zone
// and their key "<kind>:<zone ID>".
const (
	AlertZoneDNSConflict = "zone_dns_conflict"
	AlertZoneDNSError    = "zone_dns_error"
)

// AlertSourceZoneDNS is the Alert.Source of zone DNS alerts.
const AlertSourceZoneDNS = "zone_dns"
