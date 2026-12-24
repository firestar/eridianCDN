package v1

import (
	"fmt"
	"time"
)

// Service revisions and staged rollout (card 28).
//
// A draft (eridian.service_draft/v1, resource "service_draft") is a
// proposed spec for a new or existing service. Drafts are stored as typed,
// even when not yet valid; the preview (eridian.service_preview/v1) lists
// every validation problem and how each node's placement would change.
//
// A rollout (eridian.service_rollout/v1, resource "service_rollout", ID =
// service ID, holding the service's latest rollout) activates a valid draft:
// the service resource takes the new spec at once, but each node in the
// rollout keeps receiving the previous spec until its stage is released.
// Stages release cumulatively; a stage is complete when every released node
// acknowledged a snapshot carrying the expected service revision (per-node
// apply acknowledgments from the control stream). Failures pause the
// rollout; rollback restores the previous spec on every node at once.

const (
	// PrefixDraft identifies service drafts.
	PrefixDraft = "sdr"
	// PrefixRollout identifies rollouts.
	PrefixRollout = "rol"

	ResourceServiceDraft   ResourceKind = "service_draft"
	ResourceServiceRollout ResourceKind = "service_rollout"

	SchemaServiceDraft        = "eridian.service_draft/v1"
	SchemaServiceDraftRequest = "eridian.service_draft_request/v1"
	SchemaServicePreview      = "eridian.service_preview/v1"
	SchemaServiceRollout      = "eridian.service_rollout/v1"
	SchemaRolloutRequest      = "eridian.rollout_request/v1"
	SchemaServiceDrift        = "eridian.service_drift/v1"
	SchemaRolloutPlan         = "eridian.rollout_plan/v1"

	MaxRolloutStages      = 10
	MaxRolloutNodes       = 5000
	MaxRolloutBake        = 24 * 3600
	MinStageTimeout       = 30
	MaxStageTimeout       = 24 * 3600
	DefaultStageTimeout   = 900
	DefaultDriftGraceSecs = 120
)

// ServiceDraft is a proposed service spec.
type ServiceDraft struct {
	Schema string `json:"schema"`
	ID     string `json:"id"` // sdr_...
	// ServiceID is the service the draft changes, or the ID reserved for a
	// new service (BaseRevision 0).
	ServiceID string `json:"service_id"`
	// BaseRevision is the service revision the draft was written against
	// (0: new service). A rollout needs it to still be current.
	BaseRevision uint64         `json:"base_revision"`
	Spec         ServiceRequest `json:"spec"`
	CreatedBy    Actor          `json:"created_by"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
	Revision     uint64         `json:"revision"`
	// UnknownFields are the JSON paths of the last write that this
	// controller does not know (contract v47); the preview warns about them.
	UnknownFields []string `json:"unknown_fields,omitempty"`
}

// Validate checks ServiceDraft invariants (not the spec: drafts may be
// invalid; see ServicePreview).
func (d *ServiceDraft) Validate() error {
	if err := CheckSchema(d.Schema, SchemaServiceDraft); err != nil {
		return err
	}
	if err := ValidateID(d.ID, PrefixDraft); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(d.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	return d.Spec.checkShape()
}

// ServiceDraftRequest creates or replaces a draft. On create, service_id
// selects the service to change (empty: a new service) and spec defaults
// to the service's current spec. On replace, service_id must be empty or
// unchanged; base_revision > 0 rebases the draft onto that (current)
// revision.
type ServiceDraftRequest struct {
	Schema       string          `json:"schema"`
	ServiceID    string          `json:"service_id,omitempty"`
	BaseRevision uint64          `json:"base_revision,omitempty"`
	Spec         *ServiceRequest `json:"spec,omitempty"`
	// UnknownFields are the request's fields this build does not know, set
	// by the controller when it reads a request; never on the wire.
	UnknownFields []string `json:"-"`
}

// Validate checks ServiceDraftRequest invariants.
func (r *ServiceDraftRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaServiceDraftRequest); err != nil {
		return err
	}
	if r.ServiceID != "" {
		if err := ValidateID(r.ServiceID, PrefixService); err != nil {
			return err.(*Error).WithField("service_id")
		}
	}
	if r.Spec != nil {
		if err := r.Spec.checkShape(); err != nil {
			return err
		}
	}
	return nil
}

// checkShape checks the parts of a draft spec that must hold even while
// it is being edited: the schema and size bounds.
func (r *ServiceRequest) checkShape() error {
	if r.Schema != SchemaServiceRequest {
		return Errorf(CodeInvalidArgument, "spec.schema must be %q", SchemaServiceRequest).WithField("spec.schema")
	}
	if len(r.Domains) > 4*MaxServiceDomains {
		return NewError(CodeInvalidArgument, "too many domains").WithField("spec.domains")
	}
	// Storing the draft would drop the empty list, and with it the mistake.
	if err := r.Access.emptyAllow(); err != nil {
		e := err.(*Error)
		return e.WithField("spec." + e.Field)
	}
	t := r.Targets
	if len(t.SiteIDs)+len(t.GroupIDs) > 4*MaxServiceSelectors || len(t.NodeIDs)+len(t.ExcludeNodeIDs) > 4*MaxServiceNodes {
		return NewError(CodeInvalidArgument, "too many targets").WithField("spec.targets")
	}
	return nil
}

// ProblemSeverity grades a validation problem: errors block activation.
type ProblemSeverity string

const (
	SeverityError   ProblemSeverity = "error"
	SeverityWarning ProblemSeverity = "warning"
)

// ValidationProblem is one reason a draft cannot (error) or should not
// casually (warning) be activated.
type ValidationProblem struct {
	Severity ProblemSeverity   `json:"severity"`
	Code     Code              `json:"code"`
	Field    string            `json:"field,omitempty"`
	Message  string            `json:"message"`
	Details  map[string]string `json:"details,omitempty"`
}

// PreviewChange says what activating a draft does to one node.
type PreviewChange string

const (
	ChangeAdd       PreviewChange = "add"       // starts receiving the service
	ChangeRemove    PreviewChange = "remove"    // stops receiving it
	ChangeUpdate    PreviewChange = "update"    // receives the new spec
	ChangeUnchanged PreviewChange = "unchanged" // receives an identical binding
	ChangeNone      PreviewChange = "none"      // selected, but receives it neither before nor after
)

// PreviewTarget is one node selected before or after the change.
type PreviewTarget struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	SiteID string `json:"site_id,omitempty"`
	// Before/After are the placement states (empty: not selected).
	Before TargetState   `json:"before,omitempty"`
	After  TargetState   `json:"after,omitempty"`
	Change PreviewChange `json:"change"`
}

// PreviewSummary counts PreviewTarget changes.
type PreviewSummary struct {
	Add          int `json:"add"`
	Remove       int `json:"remove"`
	Update       int `json:"update"`
	Unchanged    int `json:"unchanged"`
	ServingAfter int `json:"serving_after"`
}

// ServicePreview validates a draft and previews its targets
// (eridian.service_preview/v1).
type ServicePreview struct {
	Schema          string `json:"schema"`
	DraftID         string `json:"draft_id"`
	ServiceID       string `json:"service_id"`
	BaseRevision    uint64 `json:"base_revision"`
	CurrentRevision uint64 `json:"current_revision"`
	// Stale: the service changed since the draft was based on it.
	Stale    bool                `json:"stale,omitempty"`
	Valid    bool                `json:"valid"`
	Problems []ValidationProblem `json:"problems"`
	// Changes are the spec's top-level fields that differ from the current
	// service (every set field for a new service).
	Changes []string        `json:"changes"`
	Targets []PreviewTarget `json:"targets"`
	Summary PreviewSummary  `json:"summary"`
	// Protection is what the change adds to or takes from the service's
	// protection (contract v47; nil: nothing).
	Protection *ProtectionChange `json:"protection,omitempty"`
}

// ProtectionChange names the settings that protect a service and were added
// or removed, as JSON paths. An added protection is complete only when every
// server has the new version of the service.
type ProtectionChange struct {
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

// DisconnectedPolicy says how a stage treats released nodes that are not
// connected to the controller.
type DisconnectedPolicy string

const (
	// DisconnectedSkip: they do not hold the stage back; they apply the
	// new spec when they reconnect (drift reconciliation).
	DisconnectedSkip DisconnectedPolicy = "skip"
	// DisconnectedWait: they hold the stage until they apply it or the
	// stage times out (then they count as failed).
	DisconnectedWait DisconnectedPolicy = "wait"
)

// RolloutStage releases nodes cumulatively: the first Percent of the
// rollout's nodes (rounded up) plus NodeIDs, which are placed first.
type RolloutStage struct {
	Percent int      `json:"percent"`
	NodeIDs []string `json:"node_ids,omitempty"`
}

// RolloutStrategy controls how a rollout proceeds. Empty Stages: one stage
// of 100%.
type RolloutStrategy struct {
	Stages []RolloutStage `json:"stages,omitempty"`
	// Manual: stages advance only on request; otherwise a complete stage
	// advances after BakeSeconds.
	Manual      bool `json:"manual,omitempty"`
	BakeSeconds int  `json:"bake_seconds,omitempty"`
	// StageTimeoutSeconds bounds how long released nodes may take to apply
	// (0: DefaultStageTimeout); late nodes count as failed.
	StageTimeoutSeconds int `json:"stage_timeout_seconds,omitempty"`
	// MaxFailedNodes failed nodes are tolerated before the rollout pauses.
	MaxFailedNodes int                `json:"max_failed_nodes,omitempty"`
	Disconnected   DisconnectedPolicy `json:"disconnected,omitempty"`
}

// Normalize fills defaults: one 100% stage, the default timeout, skip.
func (s *RolloutStrategy) Normalize() {
	if len(s.Stages) == 0 {
		s.Stages = []RolloutStage{{Percent: 100}}
	}
	if s.StageTimeoutSeconds == 0 {
		s.StageTimeoutSeconds = DefaultStageTimeout
	}
	if s.Disconnected == "" {
		s.Disconnected = DisconnectedSkip
	}
}

// Validate checks a normalized strategy: 1-10 stages with increasing
// percentages ending at 100.
func (s *RolloutStrategy) Validate() error {
	if len(s.Stages) == 0 || len(s.Stages) > MaxRolloutStages {
		return Errorf(CodeInvalidArgument, "1-%d stages required", MaxRolloutStages).WithField("strategy.stages")
	}
	prev := 0
	seen := map[string]bool{}
	for i, st := range s.Stages {
		f := fmt.Sprintf("strategy.stages[%d]", i)
		if st.Percent < 0 || st.Percent > 100 || (st.Percent <= prev && !(st.Percent == 0 && prev == 0)) {
			return NewError(CodeInvalidArgument, "stage percentages must increase, between 0 and 100").WithField(f + ".percent")
		}
		if st.Percent == 0 && len(st.NodeIDs) == 0 {
			return NewError(CodeInvalidArgument, "a stage needs a percentage or node IDs").WithField(f)
		}
		if err := validateIDList(st.NodeIDs, PrefixNode, f+".node_ids", MaxServiceNodes); err != nil {
			return err
		}
		for _, id := range st.NodeIDs {
			if seen[id] {
				return Errorf(CodeInvalidArgument, "node %s is in two stages", id).WithField(f + ".node_ids")
			}
			seen[id] = true
		}
		prev = st.Percent
	}
	if prev != 100 {
		return NewError(CodeInvalidArgument, "the last stage must be 100 percent").WithField(fmt.Sprintf("strategy.stages[%d].percent", len(s.Stages)-1))
	}
	if s.BakeSeconds < 0 || s.BakeSeconds > MaxRolloutBake {
		return Errorf(CodeInvalidArgument, "bake_seconds must be 0-%d", MaxRolloutBake).WithField("strategy.bake_seconds")
	}
	if s.StageTimeoutSeconds < MinStageTimeout || s.StageTimeoutSeconds > MaxStageTimeout {
		return Errorf(CodeInvalidArgument, "stage_timeout_seconds must be %d-%d", MinStageTimeout, MaxStageTimeout).WithField("strategy.stage_timeout_seconds")
	}
	if s.MaxFailedNodes < 0 || s.MaxFailedNodes > MaxRolloutNodes {
		return NewError(CodeInvalidArgument, "max_failed_nodes must not be negative").WithField("strategy.max_failed_nodes")
	}
	if s.Disconnected != DisconnectedSkip && s.Disconnected != DisconnectedWait {
		return Errorf(CodeInvalidArgument, "disconnected must be %q or %q", DisconnectedSkip, DisconnectedWait).WithField("strategy.disconnected")
	}
	return nil
}

// RolloutRequest activates a draft (eridian.rollout_request/v1).
type RolloutRequest struct {
	Schema   string          `json:"schema"`
	Strategy RolloutStrategy `json:"strategy"`
}

// Validate checks RolloutRequest invariants.
func (r *RolloutRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaRolloutRequest); err != nil {
		return err
	}
	s := r.Strategy
	s.Normalize()
	return s.Validate()
}

// RolloutPlanNode is one node of a rollout plan dry run, in plan order.
type RolloutPlanNode struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name,omitempty"`
	SiteID string `json:"site_id,omitempty"`
	// Stage is the 0-based stage that releases the node.
	Stage int `json:"stage"`
	// Named: the node is listed in a stage's node_ids (a canary).
	Named bool `json:"named,omitempty"`
}

// RolloutPlanStage counts one stage of a rollout plan dry run.
type RolloutPlanStage struct {
	Percent int `json:"percent"`
	// Nodes the stage releases; Cumulative nodes released once it is.
	Nodes      int `json:"nodes"`
	Cumulative int `json:"cumulative"`
}

// RolloutPlan is a dry run of POST /api/v1/drafts/{id}/rollout
// (eridian.rollout_plan/v1): the frozen node plan the rollout would get
// with the same draft, fleet and strategy, computed by the same planner.
// Nothing is stored. Blocked holds the first reason the rollout would be
// refused (an error problem of the draft preview, or too many nodes).
type RolloutPlan struct {
	Schema        string `json:"schema"`
	DraftID       string `json:"draft_id"`
	DraftRevision uint64 `json:"draft_revision"`
	ServiceID     string `json:"service_id"`
	FromRevision  uint64 `json:"from_revision"`
	ToRevision    uint64 `json:"to_revision"`
	// Strategy is the request strategy with defaults filled.
	Strategy RolloutStrategy    `json:"strategy"`
	Valid    bool               `json:"valid"`
	Blocked  string             `json:"blocked,omitempty"`
	Stages   []RolloutPlanStage `json:"stages"`
	Nodes    []RolloutPlanNode  `json:"nodes"`
	// Warnings are about the plan itself (contract v47), such as a
	// protection released in stages.
	Warnings []string `json:"warnings,omitempty"`
}

// Validate checks RolloutPlan invariants.
func (p *RolloutPlan) Validate() error {
	if err := CheckSchema(p.Schema, SchemaRolloutPlan); err != nil {
		return err
	}
	if len(p.Stages) != len(p.Strategy.Stages) {
		return NewError(CodeInvalidArgument, "one stage count per strategy stage").WithField("stages")
	}
	for i, n := range p.Nodes {
		if n.Stage < 0 || n.Stage >= len(p.Stages) {
			return NewError(CodeInvalidArgument, "stage out of range").WithField(fmt.Sprintf("nodes[%d].stage", i))
		}
	}
	return nil
}

// RolloutState is a rollout's lifecycle state.
type RolloutState string

const (
	RolloutRunning    RolloutState = "running"
	RolloutPaused     RolloutState = "paused"
	RolloutCompleted  RolloutState = "completed"
	RolloutRolledBack RolloutState = "rolled_back"
	// RolloutSuperseded: the service changed outside the rollout (e.g. a
	// restored controller); every node gets the current spec.
	RolloutSuperseded RolloutState = "superseded"
)

// Active reports whether nodes are still split between specs.
func (s RolloutState) Active() bool { return s == RolloutRunning || s == RolloutPaused }

// RolloutNodeStatus is one node's progress.
type RolloutNodeStatus string

const (
	NodePending      RolloutNodeStatus = "pending"      // stage not released yet
	NodeApplying     RolloutNodeStatus = "applying"     // released, not acknowledged yet
	NodeApplied      RolloutNodeStatus = "applied"      // acknowledged the expected revision
	NodeFailed       RolloutNodeStatus = "failed"       // rejected the snapshot or timed out
	NodeDisconnected RolloutNodeStatus = "disconnected" // released, not connected
	NodeSkipped      RolloutNodeStatus = "skipped"      // no longer an approved edge
	// NodeUnsupported: released, but the server runs a version without a
	// protecting feature of the service and does not get it (contract v47).
	NodeUnsupported RolloutNodeStatus = "unsupported"
)

// RolloutNode is one node of a rollout plan with its live status.
type RolloutNode struct {
	NodeID string `json:"node_id"`
	Stage  int    `json:"stage"`
	// Status, AppliedRevision and Error are computed on read.
	Status RolloutNodeStatus `json:"status,omitempty"`
	// ExpectedRevision is the service revision the node should apply (0:
	// the service is withdrawn from it).
	ExpectedRevision uint64 `json:"expected_revision"`
	AppliedRevision  uint64 `json:"applied_revision"`
	Error            string `json:"error,omitempty"`
}

// RolloutProgress counts node statuses.
type RolloutProgress struct {
	Pending      int `json:"pending"`
	Applying     int `json:"applying"`
	Applied      int `json:"applied"`
	Failed       int `json:"failed"`
	Disconnected int `json:"disconnected"`
	Skipped      int `json:"skipped"`
	Unsupported  int `json:"unsupported,omitempty"`
}

// ServiceRollout is a service's latest rollout (eridian.service_rollout/v1).
type ServiceRollout struct {
	Schema    string `json:"schema"`
	ID        string `json:"id"` // rol_...
	ServiceID string `json:"service_id"`
	DraftID   string `json:"draft_id,omitempty"`
	// FromRevision is the service revision before (0: new service);
	// Previous is that spec, served to nodes not yet released.
	FromRevision uint64   `json:"from_revision"`
	ToRevision   uint64   `json:"to_revision"`
	Previous     *Service `json:"previous,omitempty"`
	// RollbackRevision is the revision that restored Previous (0 with
	// state rolled_back: the new service was unpublished).
	RollbackRevision uint64          `json:"rollback_revision,omitempty"`
	Strategy         RolloutStrategy `json:"strategy"`
	State            RolloutState    `json:"state"`
	// Stage is the highest released stage (0-based).
	Stage int `json:"stage"`
	// Message explains a pause or the last transition.
	Message        string          `json:"message,omitempty"`
	Nodes          []RolloutNode   `json:"nodes"`
	Progress       RolloutProgress `json:"progress"`
	CreatedBy      Actor           `json:"created_by"`
	CreatedAt      time.Time       `json:"created_at"`
	StageStartedAt time.Time       `json:"stage_started_at"`
	// StageCompleteAt is when every released node of the current stage
	// was accounted for (baking starts then).
	StageCompleteAt *time.Time `json:"stage_complete_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	Revision        uint64     `json:"revision"`
}

// Target is the service revision released nodes should end up on.
func (r *ServiceRollout) Target() uint64 {
	if r.State == RolloutRolledBack {
		return r.RollbackRevision
	}
	return r.ToRevision
}

// Released reports whether nodes of stage get the new spec.
func (r *ServiceRollout) Released(stage int) bool {
	return !r.State.Active() || stage <= r.Stage
}

// Validate checks ServiceRollout invariants.
func (r *ServiceRollout) Validate() error {
	if err := CheckSchema(r.Schema, SchemaServiceRollout); err != nil {
		return err
	}
	if err := ValidateID(r.ID, PrefixRollout); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(r.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	switch r.State {
	case RolloutRunning, RolloutPaused, RolloutCompleted, RolloutRolledBack, RolloutSuperseded:
	default:
		return Errorf(CodeInvalidArgument, "unknown rollout state %q", r.State).WithField("state")
	}
	if err := r.Strategy.Validate(); err != nil {
		return err
	}
	if r.Stage < 0 || r.Stage >= len(r.Strategy.Stages) {
		return NewError(CodeInvalidArgument, "stage out of range").WithField("stage")
	}
	if r.ToRevision == 0 || r.ToRevision <= r.FromRevision {
		return NewError(CodeInvalidArgument, "to_revision must follow from_revision").WithField("to_revision")
	}
	if (r.FromRevision == 0) != (r.Previous == nil) {
		return NewError(CodeInvalidArgument, "previous is the from_revision spec").WithField("previous")
	}
	if len(r.Nodes) > MaxRolloutNodes {
		return Errorf(CodeInvalidArgument, "at most %d nodes", MaxRolloutNodes).WithField("nodes")
	}
	return nil
}

// DriftState is one node's agreement with the controller on a service.
type DriftState string

const (
	DriftInSync       DriftState = "in_sync"      // applied what the controller wants
	DriftPending      DriftState = "pending"      // new snapshot not acknowledged yet (within grace)
	DriftDrifted      DriftState = "drifted"      // connected, no error, still not applied after grace
	DriftFailed       DriftState = "failed"       // rejected its snapshot
	DriftDisconnected DriftState = "disconnected" // not connected; heals on reconnect
)

// NodeDrift is one node's desired and applied revision of a service.
type NodeDrift struct {
	NodeID          string       `json:"node_id"`
	State           DriftState   `json:"state"`
	DesiredRevision uint64       `json:"desired_revision"`
	AppliedRevision uint64       `json:"applied_revision"`
	Connectivity    Connectivity `json:"connectivity"`
	Error           string       `json:"error,omitempty"`
	// Since is when the node's desired snapshot last changed.
	Since time.Time `json:"since"`
}

// ServiceDrift lists the nodes that should have, or still have, a service
// (eridian.service_drift/v1). Redelivered lists nodes a reconcile request
// re-sent their snapshot to.
type ServiceDrift struct {
	Schema      string      `json:"schema"`
	ServiceID   string      `json:"service_id"`
	Revision    uint64      `json:"revision"`
	Nodes       []NodeDrift `json:"nodes"`
	InSync      int         `json:"in_sync"`
	Drifted     int         `json:"drifted"`
	Redelivered []string    `json:"redelivered,omitempty"`
}
