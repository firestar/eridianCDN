package v1

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Link policies (card 42c): operator settings for the replication link
// between two nodes, both directions. A policy names its two nodes in the
// order the operator entered them (from, to); "forward" is data flowing
// from -> to (to pulls from from), "reverse" the other way. At most one
// policy exists per node pair, in either order. Every approved node of the
// pair gets the policy in its ClusterSnapshot (link_policies, seen from its
// side as the receiving end) and enforces it when pulling from the peer:
// a disabled link is neither polled nor used as a transfer source, the
// receive cap limits the bytes taken from the peer, and max_attempts
// bounds the attempts per chunk against the peer before the transfer moves
// to another source. The controller judges a link with a slow_ms threshold
// as degraded when its mean latency reaches it (instead of the fleet
// default). Removing the policy restores the defaults in both directions.

// Link policy schemas.
const (
	SchemaLinkPolicy        = "meridian.link_policy/v1"         // GET /api/v1/link-policies/{id}, write responses
	SchemaLinkPolicyRequest = "meridian.link_policy_request/v1" // POST /api/v1/link-policies, PUT /api/v1/link-policies/{id}
	SchemaLinkPolicyPage    = "meridian.link_policy_page/v1"    // GET /api/v1/link-policies
)

// ResourceLinkPolicy is the link policy resource (ID lnk_...).
const ResourceLinkPolicy ResourceKind = "link_policy"

// PrefixLinkPolicy identifies link policies.
const PrefixLinkPolicy = "lnk"

// Link policy bounds and defaults.
const (
	// MaxLinkPolicies bounds the policies a cluster holds.
	MaxLinkPolicies = 4096
	// MaxLinkBytesPerSecond bounds a direction's cap (100 GiB/s).
	MaxLinkBytesPerSecond = 100 << 30
	// MaxLinkSlowMs bounds slow_ms (1 minute).
	MaxLinkSlowMs = 60_000
	// MaxLinkAttempts bounds max_attempts.
	MaxLinkAttempts = 20
	// DefaultLinkAttempts is the per-chunk attempt bound against one peer
	// when max_attempts is 0 (the replicator's built-in value).
	DefaultLinkAttempts = 3
)

// LinkPolicySpec is what the operator sets.
type LinkPolicySpec struct {
	FromNodeID string `json:"from_node_id"`
	ToNodeID   string `json:"to_node_id"`
	// Enabled false stops replication over the link in both directions.
	Enabled bool `json:"enabled"`
	// ForwardBytesPerSecond caps data from -> to; ReverseBytesPerSecond
	// to -> from. 0: no link cap (share bandwidth policies still apply).
	ForwardBytesPerSecond uint64 `json:"forward_bytes_per_second"`
	ReverseBytesPerSecond uint64 `json:"reverse_bytes_per_second"`
	// SlowMs judges the link degraded at or above this mean latency
	// (time to response headers), both directions. 0: fleet default.
	SlowMs int `json:"slow_ms"`
	// MaxAttempts bounds the attempts per chunk against this peer before
	// the transfer moves on to another source (both directions). 0:
	// DefaultLinkAttempts.
	MaxAttempts int    `json:"max_attempts"`
	Note        string `json:"note,omitempty"`
}

// Validate checks LinkPolicySpec invariants.
func (s *LinkPolicySpec) Validate() error {
	if err := ValidateID(s.FromNodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("from_node_id")
	}
	if err := ValidateID(s.ToNodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("to_node_id")
	}
	if s.FromNodeID == s.ToNodeID {
		return NewError(CodeInvalidArgument, "a link joins two different nodes").WithField("to_node_id")
	}
	for f, v := range map[string]uint64{"forward_bytes_per_second": s.ForwardBytesPerSecond, "reverse_bytes_per_second": s.ReverseBytesPerSecond} {
		if v > MaxLinkBytesPerSecond {
			return Errorf(CodeInvalidArgument, "%s must be at most %d", f, uint64(MaxLinkBytesPerSecond)).WithField(f)
		}
	}
	if s.SlowMs < 0 || s.SlowMs > MaxLinkSlowMs {
		return Errorf(CodeInvalidArgument, "slow_ms must be 0-%d", MaxLinkSlowMs).WithField("slow_ms")
	}
	if s.MaxAttempts < 0 || s.MaxAttempts > MaxLinkAttempts {
		return Errorf(CodeInvalidArgument, "max_attempts must be 0-%d", MaxLinkAttempts).WithField("max_attempts")
	}
	if !validText(s.Note, 256) {
		return NewError(CodeInvalidArgument, "note must be at most 256 printable characters").WithField("note")
	}
	return nil
}

// Joins reports whether the spec's link joins a and b (either order).
func (s *LinkPolicySpec) Joins(a, b string) bool {
	return (s.FromNodeID == a && s.ToNodeID == b) || (s.FromNodeID == b && s.ToNodeID == a)
}

// Summary renders the spec for revision summaries and audit events.
func (s *LinkPolicySpec) Summary() string {
	parts := []string{s.FromNodeID + " <-> " + s.ToNodeID}
	if !s.Enabled {
		parts = append(parts, "disabled")
	}
	rate := func(v uint64) string {
		if v == 0 {
			return "uncapped"
		}
		return fmt.Sprintf("%d B/s", v)
	}
	parts = append(parts, "forward "+rate(s.ForwardBytesPerSecond), "reverse "+rate(s.ReverseBytesPerSecond))
	if s.SlowMs > 0 {
		parts = append(parts, fmt.Sprintf("slow %d ms", s.SlowMs))
	}
	if s.MaxAttempts > 0 {
		parts = append(parts, fmt.Sprintf("%d attempts", s.MaxAttempts))
	}
	return strings.Join(parts, ", ")
}

// LinkPolicyRequest creates or replaces a policy
// (meridian.link_policy_request/v1). A replacement must keep the policy's
// two nodes (in either order).
type LinkPolicyRequest struct {
	Schema string `json:"schema"`
	LinkPolicySpec
}

// Validate checks LinkPolicyRequest invariants.
func (r *LinkPolicyRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaLinkPolicyRequest); err != nil {
		return err
	}
	return r.LinkPolicySpec.Validate()
}

// LinkPolicy is a stored policy (meridian.link_policy/v1).
type LinkPolicy struct {
	Schema   string `json:"schema"`
	ID       string `json:"id"` // lnk_...
	Revision uint64 `json:"revision"`
	LinkPolicySpec
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"` // actor ID
}

// Validate checks LinkPolicy invariants.
func (p *LinkPolicy) Validate() error {
	if err := CheckSchema(p.Schema, SchemaLinkPolicy); err != nil {
		return err
	}
	if err := ValidateID(p.ID, PrefixLinkPolicy); err != nil {
		return err.(*Error).WithField("id")
	}
	return p.LinkPolicySpec.Validate()
}

// For returns the policy as node sees it (nil when node is neither end):
// the peer, and the caps of the directions into and out of node.
func (p *LinkPolicy) For(node string) *NodeLinkPolicy {
	out := &NodeLinkPolicy{PolicyID: p.ID, Revision: p.Revision, Enabled: p.Enabled, SlowMs: p.SlowMs, MaxAttempts: p.MaxAttempts}
	switch node {
	case p.ToNodeID:
		out.PeerID, out.ReceiveBytesPerSecond, out.SendBytesPerSecond = p.FromNodeID, p.ForwardBytesPerSecond, p.ReverseBytesPerSecond
	case p.FromNodeID:
		out.PeerID, out.ReceiveBytesPerSecond, out.SendBytesPerSecond = p.ToNodeID, p.ReverseBytesPerSecond, p.ForwardBytesPerSecond
	default:
		return nil
	}
	return out
}

// LinkPolicyPage lists policies in ID order (meridian.link_policy_page/v1);
// next_cursor continues.
type LinkPolicyPage struct {
	Schema     string       `json:"schema"`
	Items      []LinkPolicy `json:"items"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

// NodeLinkPolicy is one link policy as delivered to one of its nodes
// (ClusterSnapshot.link_policies): PeerID is the other end.
// ReceiveBytesPerSecond caps bytes this node pulls from the peer (the
// direction the node enforces); SendBytesPerSecond is the peer's cap
// pulling from this node, for diagnostics.
type NodeLinkPolicy struct {
	PolicyID              string `json:"policy_id"`
	Revision              uint64 `json:"revision"`
	PeerID                string `json:"peer_id"`
	Enabled               bool   `json:"enabled"`
	ReceiveBytesPerSecond uint64 `json:"receive_bytes_per_second"`
	SendBytesPerSecond    uint64 `json:"send_bytes_per_second"`
	SlowMs                int    `json:"slow_ms"`
	MaxAttempts           int    `json:"max_attempts"`
}

// LinkPoliciesByNode indexes policies by node: every node of a policy gets
// it seen from its side, in peer ID order, one per peer (the first in ps
// wins should a pair ever hold two).
func LinkPoliciesByNode(ps []LinkPolicy) map[string][]NodeLinkPolicy {
	out := map[string][]NodeLinkPolicy{}
	for i := range ps {
		for _, n := range [2]string{ps[i].FromNodeID, ps[i].ToNodeID} {
			out[n] = append(out[n], *ps[i].For(n))
		}
	}
	for n, l := range out {
		slices.SortStableFunc(l, func(a, b NodeLinkPolicy) int { return strings.Compare(a.PeerID, b.PeerID) })
		out[n] = slices.CompactFunc(l, func(a, b NodeLinkPolicy) bool { return a.PeerID == b.PeerID })
	}
	return out
}

// Attempts is the effective per-chunk attempt bound.
func (p *NodeLinkPolicy) Attempts() int {
	if p.MaxAttempts <= 0 {
		return DefaultLinkAttempts
	}
	return p.MaxAttempts
}

// validateNodeLinkPolicies checks a snapshot's link policies: valid
// fields, one per peer, never the node itself.
func validateNodeLinkPolicies(ps []NodeLinkPolicy, self string) error {
	if len(ps) > MaxLinkPolicies {
		return Errorf(CodeInvalidArgument, "at most %d link policies", MaxLinkPolicies).WithField("link_policies")
	}
	seen := make(map[string]bool, len(ps))
	for i, p := range ps {
		f := fmt.Sprintf("link_policies[%d]", i)
		if err := ValidateID(p.PolicyID, PrefixLinkPolicy); err != nil {
			return err.(*Error).WithField(f + ".policy_id")
		}
		if err := ValidateID(p.PeerID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".peer_id")
		}
		if p.PeerID == self || seen[p.PeerID] {
			return NewError(CodeInvalidArgument, "peer is this node or repeated").WithField(f + ".peer_id")
		}
		seen[p.PeerID] = true
		if p.ReceiveBytesPerSecond > MaxLinkBytesPerSecond || p.SendBytesPerSecond > MaxLinkBytesPerSecond {
			return NewError(CodeInvalidArgument, "cap out of range").WithField(f + ".receive_bytes_per_second")
		}
		if p.SlowMs < 0 || p.SlowMs > MaxLinkSlowMs {
			return NewError(CodeInvalidArgument, "slow_ms out of range").WithField(f + ".slow_ms")
		}
		if p.MaxAttempts < 0 || p.MaxAttempts > MaxLinkAttempts {
			return NewError(CodeInvalidArgument, "max_attempts out of range").WithField(f + ".max_attempts")
		}
	}
	return nil
}
