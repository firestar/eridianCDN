package v1

import (
	"fmt"
	"time"
)

// Card 37b: agent-side automation actions. The controller delivers node
// actions in the target node's ClusterSnapshot (Actions) until the node
// reports an outcome in a heartbeat (Heartbeat.ActionResults), exactly
// like share actions (card 24). Agents advertise CapabilityNodeActions;
// the controller refuses to queue actions for nodes that did not.

// Schema identifiers (card 37b).
const (
	SchemaNodeAction     = "meridian.node_action/v1"
	SchemaNodeActionList = "meridian.node_action_list/v1"
)

// ResourceNodeAction is one action delivered to a node (nact_...).
const ResourceNodeAction ResourceKind = "node_action"

// PrefixNodeAction identifies node actions.
const PrefixNodeAction = "nact"

func init() { idPrefixes[PrefixNodeAction] = true }

// CapabilityNodeActions: the agent runs ClusterSnapshot.Actions and
// reports Heartbeat.ActionResults.
const CapabilityNodeActions = "node_actions"

// NodeActionKind is what a node action does on the node running it.
type NodeActionKind string

const (
	// NodeRedial drops the node's connections to a peer and retries its
	// inventory polls at once (fresh dial, backoff cleared).
	NodeRedial NodeActionKind = "redial"
	// NodeAlternatePath prefers every other source over a peer for
	// DurationSeconds: transfers route around the link while another
	// member holds the version (the peer stays the last resort).
	NodeAlternatePath NodeActionKind = "alternate_path"
	// NodeThrottle caps the bytes the node receives from a peer at
	// RateBytesPerSecond for DurationSeconds.
	NodeThrottle NodeActionKind = "throttle"
	// NodeRescan starts a full inventory rescan of the node's shares.
	NodeRescan NodeActionKind = "rescan"
)

// NodeActionKinds lists every kind.
var NodeActionKinds = []NodeActionKind{NodeRedial, NodeAlternatePath, NodeThrottle, NodeRescan}

// Valid reports whether k is known.
func (k NodeActionKind) Valid() bool {
	return k == NodeRedial || k == NodeAlternatePath || k == NodeThrottle || k == NodeRescan
}

// PeerScoped reports whether k acts on one peer link (PeerNodeID).
func (k NodeActionKind) PeerScoped() bool {
	return k == NodeRedial || k == NodeAlternatePath || k == NodeThrottle
}

// Timed reports whether k's effect lasts DurationSeconds.
func (k NodeActionKind) Timed() bool { return k == NodeAlternatePath || k == NodeThrottle }

// Bounds of the card 37b contracts.
const (
	// MaxNodeActions bounds the pending actions delivered to one node and
	// the results one heartbeat reports.
	MaxNodeActions = 16
	// MinThrottleRate and MaxThrottleRate bound a throttle's cap (bytes/s).
	MinThrottleRate uint64 = 64 << 10
	MaxThrottleRate uint64 = 10_000_000_000
	// DefaultThrottleRate is the preview's "Throttle to 5 MB/s".
	DefaultThrottleRate uint64 = 5_000_000
	// MinActionDuration, MaxActionDuration and DefaultActionDuration bound
	// how long a timed action lasts (seconds).
	MinActionDuration     = 60
	MaxActionDuration     = 86400
	DefaultActionDuration = 900
	// NodeActionTTL is how long a node may take to pick an action up;
	// later it is not run (reported failed: expired).
	NodeActionTTL = time.Hour
)

// NodeAction is one action as delivered to the node running it
// (ClusterSnapshot.Actions).
type NodeAction struct {
	ID   string         `json:"id"` // nact_...
	Kind NodeActionKind `json:"kind"`
	// PeerNodeID is the link's other end for peer-scoped kinds: the
	// sending peer this node pulls from.
	PeerNodeID string `json:"peer_node_id,omitempty"`
	// RateBytesPerSecond is a throttle's cap.
	RateBytesPerSecond uint64 `json:"rate_bytes_per_second,omitempty"`
	// DurationSeconds is how long a timed kind lasts once applied.
	DurationSeconds int       `json:"duration_seconds,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	IssuedAt        time.Time `json:"issued_at"`
	// ExpiresAt: a node that sees the action later reports it failed
	// instead of running it.
	ExpiresAt time.Time `json:"expires_at"`
}

// Validate checks NodeAction invariants.
func (a *NodeAction) Validate() error {
	if err := ValidateID(a.ID, PrefixNodeAction); err != nil {
		return err.(*Error).WithField("id")
	}
	if !a.Kind.Valid() {
		return Errorf(CodeInvalidArgument, "unknown node action kind %q", a.Kind).WithField("kind")
	}
	if a.Kind.PeerScoped() {
		if err := ValidateID(a.PeerNodeID, PrefixNode); err != nil {
			return err.(*Error).WithField("peer_node_id")
		}
	} else if a.PeerNodeID != "" {
		return NewError(CodeInvalidArgument, "peer_node_id applies to redial, alternate_path and throttle only").WithField("peer_node_id")
	}
	if a.Kind == NodeThrottle {
		if a.RateBytesPerSecond < MinThrottleRate || a.RateBytesPerSecond > MaxThrottleRate {
			return Errorf(CodeInvalidArgument, "rate_bytes_per_second must be between %d and %d", MinThrottleRate, MaxThrottleRate).WithField("rate_bytes_per_second")
		}
	} else if a.RateBytesPerSecond != 0 {
		return NewError(CodeInvalidArgument, "rate_bytes_per_second applies to throttle only").WithField("rate_bytes_per_second")
	}
	if a.Kind.Timed() {
		if err := inRange("duration_seconds", a.DurationSeconds, MinActionDuration, MaxActionDuration); err != nil {
			return err
		}
	} else if a.DurationSeconds != 0 {
		return NewError(CodeInvalidArgument, "duration_seconds applies to alternate_path and throttle only").WithField("duration_seconds")
	}
	if !validText(a.Reason, maxReasonLen) {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes", maxReasonLen).WithField("reason")
	}
	if a.IssuedAt.IsZero() || !a.ExpiresAt.After(a.IssuedAt) {
		return NewError(CodeInvalidArgument, "issued_at required and expires_at after it").WithField("expires_at")
	}
	return nil
}

// NodeActionResult is a node's outcome for one action, sent in every
// heartbeat until the action leaves the snapshot.
type NodeActionResult struct {
	ID      string           `json:"id"`
	State   ShareActionState `json:"state"` // done or failed
	Message string           `json:"message,omitempty"`
	At      time.Time        `json:"at"`
}

func validateNodeActions(as []NodeAction) error {
	if len(as) > MaxNodeActions {
		return Errorf(CodeInvalidArgument, "at most %d node actions", MaxNodeActions).WithField("actions")
	}
	seen := map[string]bool{}
	for i := range as {
		if err := as[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("actions[%d].%s", i, e.Field))
		}
		if seen[as[i].ID] {
			return NewError(CodeInvalidArgument, "duplicate node action").WithField(fmt.Sprintf("actions[%d].id", i))
		}
		seen[as[i].ID] = true
	}
	return nil
}

func validateNodeActionResults(rs []NodeActionResult) error {
	if len(rs) > MaxReportedActionResults {
		return Errorf(CodeInvalidArgument, "at most %d action results", MaxReportedActionResults).WithField("action_results")
	}
	for i, r := range rs {
		f := fmt.Sprintf("action_results[%d]", i)
		if err := ValidateID(r.ID, PrefixNodeAction); err != nil {
			return err.(*Error).WithField(f + ".id")
		}
		if r.State != ActionDone && r.State != ActionFailed {
			return NewError(CodeInvalidArgument, "state must be done or failed").WithField(f + ".state")
		}
		if !validText(r.Message, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "message must be at most %d printable bytes", maxMessageLen).WithField(f + ".message")
		}
	}
	return nil
}

// NodeActionRecord is a stored node action and its outcome
// (meridian.node_action/v1, resource "node_action").
type NodeActionRecord struct {
	Schema     string           `json:"schema"`
	NodeID     string           `json:"node_id"`
	Action     NodeAction       `json:"action"`
	State      ShareActionState `json:"state"` // pending, done or failed
	Message    string           `json:"message,omitempty"`
	CreatedAt  time.Time        `json:"created_at"`
	FinishedAt *time.Time       `json:"finished_at,omitempty"`
	Actor      Actor            `json:"actor"`
	// RuleID is the automation rule that requested it, if any.
	RuleID   string `json:"rule_id,omitempty"`
	Revision uint64 `json:"revision"`
}

// Validate checks NodeActionRecord invariants.
func (r *NodeActionRecord) Validate() error {
	if err := CheckSchema(r.Schema, SchemaNodeAction); err != nil {
		return err
	}
	if err := ValidateID(r.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if r.Action.PeerNodeID == r.NodeID && r.NodeID != "" {
		return NewError(CodeInvalidArgument, "peer_node_id must be another node").WithField("action.peer_node_id")
	}
	switch r.State {
	case ActionPending, ActionDone, ActionFailed:
	default:
		return Errorf(CodeInvalidArgument, "unknown state %q", r.State).WithField("state")
	}
	if err := r.Action.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("action." + e.Field)
	}
	return nil
}

// NodeActionList lists a node's actions, newest first
// (meridian.node_action_list/v1).
type NodeActionList struct {
	Schema string             `json:"schema"`
	NodeID string             `json:"node_id"`
	Items  []NodeActionRecord `json:"items"`
}
