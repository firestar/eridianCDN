package v1

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Peer transport settings (card 36): the cluster-wide knobs of the
// node-to-node replication transport (card 10). The controller keeps one
// versioned document (resource "transport", ID TransportResourceID) with
// a bounded history; every approved node gets the current settings in its
// ClusterSnapshot and applies them to its replicator and peer client.
// Changes are validated before they are stored, and rolling back writes
// an earlier version again as a new revision.

// Transport document schemas.
const (
	SchemaTransportSettings   = "meridian.transport_settings/v1"   // PUT /api/v1/transport, ClusterSnapshot.transport
	SchemaTransport           = "meridian.transport/v1"            // GET /api/v1/transport
	SchemaTransportValidation = "meridian.transport_validation/v1" // POST /api/v1/transport/validate
	SchemaTransportRollback   = "meridian.transport_rollback/v1"   // POST /api/v1/transport/rollback
)

// ResourceTransport is the transport settings resource; there is one, ID
// TransportResourceID.
const (
	ResourceTransport   ResourceKind = "transport"
	TransportResourceID              = "cluster"
	// MaxTransportHistory bounds the earlier versions kept for rollback.
	MaxTransportHistory = 20
)

// TransportSettings are the peer transport knobs
// (meridian.transport_settings/v1). Revision is the resource revision that
// stored them (0: built-in defaults, never changed).
type TransportSettings struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"`
	// Concurrency bounds file transfers one node runs at once.
	Concurrency int `json:"concurrency"`
	// PollIntervalSeconds is how often a receiver checks each sending
	// peer's inventory (jittered).
	PollIntervalSeconds int `json:"poll_interval_seconds"`
	// HandshakeTimeoutSeconds bounds the mutual-TLS handshake with a peer.
	HandshakeTimeoutSeconds int `json:"handshake_timeout_seconds"`
	// ResponseTimeoutSeconds bounds the wait for a peer's response headers.
	ResponseTimeoutSeconds int `json:"response_timeout_seconds"`
	// IdleTimeoutSeconds closes pooled peer connections unused this long.
	IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
	// MaxIdlePerPeer bounds pooled idle connections per peer.
	MaxIdlePerPeer int `json:"max_idle_per_peer"`
	// Note says why the change was made (optional, recorded in history).
	Note      string     `json:"note,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"` // actor ID
}

// transportField is one numeric knob with its bounds.
type transportField struct {
	name     string
	min, max int
	get      func(*TransportSettings) *int
}

var transportFields = []transportField{
	{"concurrency", 1, 64, func(t *TransportSettings) *int { return &t.Concurrency }},
	{"poll_interval_seconds", 2, 3600, func(t *TransportSettings) *int { return &t.PollIntervalSeconds }},
	{"handshake_timeout_seconds", 1, 120, func(t *TransportSettings) *int { return &t.HandshakeTimeoutSeconds }},
	{"response_timeout_seconds", 5, 600, func(t *TransportSettings) *int { return &t.ResponseTimeoutSeconds }},
	{"idle_timeout_seconds", 5, 3600, func(t *TransportSettings) *int { return &t.IdleTimeoutSeconds }},
	{"max_idle_per_peer", 1, 64, func(t *TransportSettings) *int { return &t.MaxIdlePerPeer }},
}

// DefaultTransportSettings are the built-in values (the replicator's and
// peer client's own defaults).
func DefaultTransportSettings() TransportSettings {
	return TransportSettings{Schema: SchemaTransportSettings, Concurrency: 4, PollIntervalSeconds: 10,
		HandshakeTimeoutSeconds: 15, ResponseTimeoutSeconds: 60, IdleTimeoutSeconds: 90, MaxIdlePerPeer: 4}
}

// TransportProblem is one validation finding about a field ("" for the
// document as a whole).
type TransportProblem struct {
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

// Problems returns every error (the settings are refused) and warning
// (accepted, but likely not what the operator wants).
func (t *TransportSettings) Problems() (errs, warns []TransportProblem) {
	for _, f := range transportFields {
		if v := *f.get(t); v < f.min || v > f.max {
			errs = append(errs, TransportProblem{f.name, fmt.Sprintf("must be %d-%d", f.min, f.max)})
		}
	}
	if !validText(t.Note, 256) {
		errs = append(errs, TransportProblem{"note", "must be at most 256 printable characters"})
	}
	if len(errs) > 0 {
		return errs, nil
	}
	if t.ResponseTimeoutSeconds <= t.HandshakeTimeoutSeconds {
		warns = append(warns, TransportProblem{"response_timeout_seconds",
			"not above the handshake timeout: a slow handshake leaves no time for the answer"})
	}
	if t.IdleTimeoutSeconds < t.PollIntervalSeconds {
		warns = append(warns, TransportProblem{"idle_timeout_seconds",
			"below the poll interval: connections close between polls and every poll repeats the TLS handshake"})
	}
	if t.MaxIdlePerPeer > t.Concurrency+1 {
		warns = append(warns, TransportProblem{"max_idle_per_peer",
			"above concurrency + 1: the extra idle connections are never reused"})
	}
	if t.Concurrency > 16 {
		warns = append(warns, TransportProblem{"concurrency",
			"more than 16 transfers per node can saturate small links and disks"})
	}
	if t.PollIntervalSeconds > 300 {
		warns = append(warns, TransportProblem{"poll_interval_seconds",
			fmt.Sprintf("receivers may learn of changes up to %d s late", t.PollIntervalSeconds)})
	}
	return nil, warns
}

// Validate checks TransportSettings invariants (the first error).
func (t *TransportSettings) Validate() error {
	if err := CheckSchema(t.Schema, SchemaTransportSettings); err != nil {
		return err
	}
	if errs, _ := t.Problems(); len(errs) > 0 {
		return NewError(CodeInvalidArgument, errs[0].Field+" "+errs[0].Message).WithField(errs[0].Field)
	}
	return nil
}

// SameValues reports whether t and o set the same knobs (ignoring
// revision, note and authorship).
func (t *TransportSettings) SameValues(o *TransportSettings) bool {
	for _, f := range transportFields {
		if *f.get(t) != *f.get(o) {
			return false
		}
	}
	return true
}

// TransportChange is one knob a change sets differently.
type TransportChange struct {
	Field string `json:"field"`
	From  int    `json:"from"`
	To    int    `json:"to"`
}

// Diff lists the knobs next changes from t.
func (t *TransportSettings) Diff(next *TransportSettings) []TransportChange {
	out := []TransportChange{}
	for _, f := range transportFields {
		if a, b := *f.get(t), *f.get(next); a != b {
			out = append(out, TransportChange{Field: f.name, From: a, To: b})
		}
	}
	return out
}

// Summary renders changes for revision summaries and audit events.
func TransportSummary(changes []TransportChange) string {
	if len(changes) == 0 {
		return "no value changes"
	}
	parts := make([]string, len(changes))
	for i, c := range changes {
		parts[i] = c.Field + " " + strconv.Itoa(c.From) + "→" + strconv.Itoa(c.To)
	}
	return strings.Join(parts, ", ")
}

// TransportValidation is the answer to a proposed change
// (meridian.transport_validation/v1). Nothing is stored. Targets are the
// approved nodes that will receive the settings; Offline of them are not
// connected now and apply when they reconnect.
type TransportValidation struct {
	Schema   string             `json:"schema"`
	Valid    bool               `json:"valid"`
	Errors   []TransportProblem `json:"errors"`
	Warnings []TransportProblem `json:"warnings"`
	Changes  []TransportChange  `json:"changes"`
	// BaseRevision is the current revision the change was compared with
	// (send it as If-Match to apply).
	BaseRevision uint64 `json:"base_revision"`
	Targets      int    `json:"targets"`
	Offline      int    `json:"offline"`
}

// TransportRollback re-applies an earlier version
// (meridian.transport_rollback/v1) as a new revision.
type TransportRollback struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"` // the version to restore (0: built-in defaults)
	Note     string `json:"note,omitempty"`
}

// Validate checks TransportRollback invariants.
func (r *TransportRollback) Validate() error {
	if err := CheckSchema(r.Schema, SchemaTransportRollback); err != nil {
		return err
	}
	if !validText(r.Note, 256) {
		return NewError(CodeInvalidArgument, "note must be at most 256 printable characters").WithField("note")
	}
	return nil
}

// TransportNodeState is how far one approved node is with the current
// settings.
type TransportNodeState string

const (
	TransportApplied TransportNodeState = "applied" // acknowledged the snapshot carrying them
	TransportPending TransportNodeState = "pending" // connected, not acknowledged yet
	TransportOffline TransportNodeState = "offline" // not connected; applies on reconnect
	TransportFailed  TransportNodeState = "failed"  // reported an apply error
)

// TransportNode is one approved node's progress.
type TransportNode struct {
	NodeID   string             `json:"node_id"`
	Hostname string             `json:"hostname,omitempty"`
	SiteID   string             `json:"site_id,omitempty"`
	Conn     Connectivity       `json:"conn"`
	State    TransportNodeState `json:"state"`
	// AppliedRevision is the transport revision of the last snapshot the
	// node acknowledged; AppliedKnown false when the controller no longer
	// knows which (e.g. after its restart).
	AppliedRevision uint64 `json:"applied_revision"`
	AppliedKnown    bool   `json:"applied_known"`
	Error           string `json:"error,omitempty"`
}

// TransportCounts counts nodes per state.
type TransportCounts struct {
	Applied int `json:"applied"`
	Pending int `json:"pending"`
	Offline int `json:"offline"`
	Failed  int `json:"failed"`
}

// Transport is the settings view (meridian.transport/v1): current
// settings, the built-in defaults, earlier versions newest first and every
// approved node's progress with the current revision.
type Transport struct {
	Schema   string              `json:"schema"`
	Current  TransportSettings   `json:"current"`
	Defaults TransportSettings   `json:"defaults"`
	History  []TransportSettings `json:"history"`
	Counts   TransportCounts     `json:"counts"`
	Nodes    []TransportNode     `json:"nodes"`
}
