package v1

import "time"

// Additive to contract v48 (card D2, docs/dns-contract.md section 7.8):
// the move check, the alerts the controller raises besides those of
// section 8.5, and the kind of an applied change set.

// SchemaDNSMoveCheck is POST /api/v1/dns/domains/{id}/move-check.
const SchemaDNSMoveCheck = "eridian.dns_move_check/v1"

func init() { Schemas = append(Schemas, SchemaDNSMoveCheck) }

// DNSMoveState compares one record set at the current provider with the
// assigned Eridian nameservers.
type DNSMoveState string

const (
	MoveSame        DNSMoveState = "same"         // both answer the same values
	MoveDifferent   DNSMoveState = "different"    // both answer, values differ
	MoveOnlyCurrent DNSMoveState = "only_current" // the current provider has it, Eridian does not
	MoveOnlyEridian DNSMoveState = "only_eridian" // Eridian has it, the current provider does not
	MoveError       DNSMoveState = "error"        // a server did not answer
)

// DNSMoveRecord is one set in a move check. Values are canonical
// (NormalizeRecordValue); TXT values are data from the internet.
type DNSMoveRecord struct {
	Name    string       `json:"name"`
	Type    RecordType   `json:"type"`
	State   DNSMoveState `json:"state"`
	Current []string     `json:"current,omitempty"`
	Eridian []string     `json:"eridian,omitempty"`
	Error   string       `json:"error,omitempty"`
}

// DNSMoveCheck (eridian.dns_move_check/v1) answers, before the
// registrar's nameservers are changed, whether the assigned Eridian
// nameservers answer every record set the domain's current nameservers
// (those the parent zone lists now) answer. The record names asked are
// the domain's own sets plus Names (extra names to compare, such as ones
// only the old provider has); types are every editable type.
type DNSMoveCheck struct {
	Schema    string    `json:"schema"`
	DomainID  string    `json:"domain_id"`
	Domain    string    `json:"domain"`
	CheckedAt time.Time `json:"checked_at"`
	// CurrentNS are the nameservers asked as the current provider;
	// EridianNS the assigned server asked (first one answering).
	CurrentNS []string        `json:"current_ns"`
	EridianNS string          `json:"eridian_ns,omitempty"`
	Records   []DNSMoveRecord `json:"records"`
	Same      int             `json:"same"`
	Differing int             `json:"differing"`
	// Ready: every compared set is the same (moving changes no answer).
	Ready   bool   `json:"ready"`
	Message string `json:"message,omitempty"`
}

// More DNS alert kinds (source AlertSourceDNS). Each is raised only after
// a grace period and resolved automatically when clean.
const (
	// AlertDNSCopyStale: an assigned server answers an older serial than
	// the current one (its copy is out of date) for 10 minutes.
	AlertDNSCopyStale = "dns_copy_stale"
	// AlertDNSNameserverAddress: the public address of an assigned
	// nameserver changed while the parent still has the old glue (or the
	// registrar must be told); resolved by a delegation check that finds
	// the glue current, or after 7 days.
	AlertDNSNameserverAddress = "dns_nameserver_address"
	// AlertDNSNameserverClash (v50, subject the server): other records hold
	// the server's nameserver name in the nameserver domain; resolved when
	// they are taken over or gone.
	AlertDNSNameserverClash = "dns_nameserver_clash"
	// AlertDNSNameserverRecord (v50, subject the server): the address
	// records of the server's nameserver name cannot be kept (record_state
	// error: no public address, provider failure, name used twice).
	AlertDNSNameserverRecord = "dns_nameserver_record"
)

// Change set kinds (DNSChangeSet.Kind): what the history entry of an
// applied change set says.
const (
	ChangeKindEdit   = ""       // a change (history kind change, or undo with undo_of)
	ChangeKindImport = "import" // from POST .../import (history kind import)
)
