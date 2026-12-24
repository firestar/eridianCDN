package v1

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Operations, automation and alerts (card 37). The controller keeps a
// durable job history (the store's jobs table), automation rules that act
// on node and directional-link conditions, alerts deduplicated by key, an
// in-app notification inbox and optional email delivery over SMTP.

// Schema identifiers.
const (
	SchemaJob                   = "eridian.job/v1"
	SchemaJobPage               = "eridian.job_page/v1"
	SchemaAutomationRule        = "eridian.automation_rule/v1"
	SchemaAutomationRuleRequest = "eridian.automation_rule_request/v1"
	SchemaAutomationDryRun      = "eridian.automation_dry_run/v1"
	SchemaAutomationApproval    = "eridian.automation_approval/v1"
	SchemaApprovalDecision      = "eridian.approval_decision/v1"
	SchemaOpsSettings           = "eridian.ops_settings/v1"
	SchemaAlert                 = "eridian.alert/v1"
	SchemaAlertPage             = "eridian.alert_page/v1"
	SchemaNotification          = "eridian.notification/v1"
	SchemaNotificationInbox     = "eridian.notification_inbox/v1"
	SchemaNotificationRead      = "eridian.notification_read/v1"
	SchemaAlertPreferences      = "eridian.alert_preferences/v1"
)

// Resource kinds and audit subjects.
const (
	// ResourceAutomationRule is a versioned automation rule (arule_...).
	ResourceAutomationRule ResourceKind = "automation_rule"
	// ResourceOpsSettings holds cluster-wide alert and automation settings;
	// there is one, ID OpsSettingsID.
	ResourceOpsSettings ResourceKind = "ops_settings"
	// ResourceAlert, ResourceApproval and ResourceNotification are audit
	// subjects; their rows live in the ops_* tables, not as resources.
	ResourceAlert        ResourceKind = "alert"
	ResourceApproval     ResourceKind = "automation_approval"
	ResourceNotification ResourceKind = "notification"
)

// OpsSettingsID is the ID of the only ops_settings resource.
const OpsSettingsID = "main"

// ID prefixes.
const (
	PrefixAutomationRule = "arule"
	PrefixAlert          = "alrt"
	PrefixApproval       = "appr"
	PrefixNotification   = "ntf"
)

// ---- Jobs ----------------------------------------------------------------

// JobState values mirror the store's job lifecycle.
const (
	JobQueued    = "queued"
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
	JobCanceled  = "canceled"
)

// Job is one durable background job (eridian.job/v1). Payload is shown
// redacted. Subject names the resource the job works on when it can be
// derived (navigation from the job to the affected resource). Retryable
// and Cancelable say whether POST .../retry and .../cancel apply here;
// jobs owned by another feature (cloud provisioning, remote enrollment)
// are retried and canceled through that resource instead, so its own
// state stays consistent. Timeline (GET /api/v1/jobs/{id} only) lists the
// job's audit events, oldest first.
type Job struct {
	Schema      string          `json:"schema"`
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	State       string          `json:"state"`
	Attempts    int             `json:"attempts"`
	MaxAttempts int             `json:"max_attempts"`
	RunAfter    time.Time       `json:"run_after"`
	LastError   string          `json:"last_error,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Subject     *Subject        `json:"subject,omitempty"`
	Retryable   bool            `json:"retryable"`
	Cancelable  bool            `json:"cancelable"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	Timeline    []Event         `json:"timeline,omitempty"`
}

// JobCounts counts jobs per state over every job matching the type filter.
type JobCounts struct {
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Canceled  int `json:"canceled"`
}

// JobPage lists jobs newest first (eridian.job_page/v1).
type JobPage struct {
	Schema     string    `json:"schema"`
	Items      []Job     `json:"items"`
	Counts     JobCounts `json:"counts"`
	NextCursor string    `json:"next_cursor,omitempty"`
}

// ---- Automation rules ------------------------------------------------------

// AutomationCondition is what a rule watches.
type AutomationCondition string

const (
	// Directional link conditions (telemetry link health, card 35). The
	// link's receiving node observes it.
	CondLinkFailing     AutomationCondition = "link_failing"      // state failing
	CondLinkDegraded    AutomationCondition = "link_degraded"     // state degraded or failing
	CondLinkHighLatency AutomationCondition = "link_high_latency" // mean latency >= threshold_ms
	CondLinkUnknown     AutomationCondition = "link_unknown"      // expected link missing: receiver silent
	// Node conditions (control stream health, card 08).
	CondNodeHeartbeatOverdue AutomationCondition = "node_heartbeat_overdue" // no heartbeat for threshold_seconds
	CondNodeFailing          AutomationCondition = "node_failing"           // node reports status failing
)

// AutomationConditions lists every condition in display order.
var AutomationConditions = []AutomationCondition{CondLinkFailing, CondLinkDegraded, CondLinkHighLatency,
	CondLinkUnknown, CondNodeHeartbeatOverdue, CondNodeFailing}

// Valid reports whether c is known.
func (c AutomationCondition) Valid() bool { return slices.Contains(AutomationConditions, c) }

// Link reports whether c watches directional links.
func (c AutomationCondition) Link() bool { return strings.HasPrefix(string(c), "link_") }

// AutomationAction is what a rule does when it triggers.
type AutomationAction string

const (
	ActionAlert       AutomationAction = "alert"       // open an alert and notify only
	ActionMaintenance AutomationAction = "maintenance" // put the target node into maintenance (lookups stop selecting it)
	ActionDrain       AutomationAction = "drain"       // drain an active target node's delivery
	// Agent-side actions (card 37b), delivered to the node as NodeAction
	// and acknowledged by it. Redial, alternate path and throttle act on
	// a link from its receiving node (target to), on the sending peer.
	ActionRedial        AutomationAction = "redial"         // reset the receiver's connections to the sender
	ActionAlternatePath AutomationAction = "alternate_path" // receiver prefers other sources for duration_seconds
	ActionThrottle      AutomationAction = "throttle"       // cap the link at throttle_bytes_per_second for duration_seconds
	ActionRescan        AutomationAction = "rescan"         // full inventory rescan on the target node
)

// AutomationActions lists every action.
var AutomationActions = []AutomationAction{ActionAlert, ActionMaintenance, ActionDrain,
	ActionRedial, ActionAlternatePath, ActionThrottle, ActionRescan}

// Valid reports whether a is known.
func (a AutomationAction) Valid() bool { return slices.Contains(AutomationActions, a) }

// NodeKind is the node action a runs on the agent (card 37b); "" for
// controller-side actions.
func (a AutomationAction) NodeKind() NodeActionKind {
	switch a {
	case ActionRedial:
		return NodeRedial
	case ActionAlternatePath:
		return NodeAlternatePath
	case ActionThrottle:
		return NodeThrottle
	case ActionRescan:
		return NodeRescan
	}
	return ""
}

// AutomationMode selects whether a rule acts.
type AutomationMode string

const (
	ModeEnforce AutomationMode = "enforce"
	// ModeDryRun evaluates continuously and records what the rule would
	// have done (alerts marked dry_run, audit automation.dry_run) without
	// acting or notifying.
	ModeDryRun AutomationMode = "dry_run"
)

// LinkTarget picks the node a node action applies to for link conditions.
type LinkTarget string

const (
	TargetFrom LinkTarget = "from" // the sending node
	TargetTo   LinkTarget = "to"   // the receiving node
)

// Delivery is how a notification reaches people.
type Delivery string

const (
	DeliveryInApp    Delivery = "in_app"   // console inbox
	DeliveryEmail    Delivery = "email"    // inbox plus email to opted-in users
	DeliveryDisabled Delivery = "disabled" // no notification (alerts still open)
)

// Valid reports whether d is known.
func (d Delivery) Valid() bool {
	return d == DeliveryInApp || d == DeliveryEmail || d == DeliveryDisabled
}

// LinkRef names one directional link.
type LinkRef struct {
	FromNodeID string `json:"from_node_id"`
	ToNodeID   string `json:"to_node_id"`
}

// AutomationScope limits what a rule watches. Empty = the whole fleet.
// A node is in scope when listed, in a listed site or in a listed group;
// a link when listed or when either end is a node in scope.
type AutomationScope struct {
	SiteIDs  []string  `json:"site_ids,omitempty"`
	GroupIDs []string  `json:"group_ids,omitempty"`
	NodeIDs  []string  `json:"node_ids,omitempty"`
	Links    []LinkRef `json:"links,omitempty"`
}

// Fleet reports an empty (fleet-wide) scope.
func (s AutomationScope) Fleet() bool {
	return len(s.SiteIDs)+len(s.GroupIDs)+len(s.NodeIDs)+len(s.Links) == 0
}

// Bounds.
const (
	MaxScopeEntries     = 256
	MaxActionsPerHour   = 1000
	MaxCooldownSeconds  = 86400
	MaxRuleSamples      = 60
	MaxRuleBudget       = 20
	MinOverdueSeconds   = 10
	MaxOverdueSeconds   = 86400
	MaxLatencyThreshold = 60000
)

// AutomationRuleSpec is the editable part of a rule.
type AutomationRuleSpec struct {
	Name      string              `json:"name"`
	Enabled   bool                `json:"enabled"`
	Mode      AutomationMode      `json:"mode"`
	Condition AutomationCondition `json:"condition"`
	Action    AutomationAction    `json:"action"`
	// Target is the node a node action applies to for link conditions
	// (default from: the sending side of a failing link; to for redial,
	// alternate_path and throttle, which only the receiving side runs).
	Target LinkTarget      `json:"target,omitempty"`
	Scope  AutomationScope `json:"scope"`
	// ThresholdMs is the latency limit for link_high_latency (1-60000).
	ThresholdMs int `json:"threshold_ms,omitempty"`
	// ThresholdSeconds is the silence limit for node_heartbeat_overdue
	// (10-86400).
	ThresholdSeconds int `json:"threshold_seconds,omitempty"`
	// Consecutive samples the condition must hold before the rule triggers
	// (1-60); Recovery consecutive clear samples resolve it (1-60).
	Consecutive int `json:"consecutive"`
	Recovery    int `json:"recovery"`
	// CooldownSeconds is the least time between two actions on the same
	// target (5-86400).
	CooldownSeconds int `json:"cooldown_seconds"`
	// Budget is the number of actions per target until it recovers (1-20).
	Budget int `json:"budget"`
	// MaxActionsPerHour bounds the rule's actions over every target
	// (1-1000, rate control).
	MaxActionsPerHour int `json:"max_actions_per_hour"`
	// RequireApproval turns each action into a pending approval an operator
	// approves or rejects (alerts still open at once).
	RequireApproval bool     `json:"require_approval"`
	Delivery        Delivery `json:"delivery"`
	// ThrottleBytesPerSecond is the throttle action's link cap (65536 -
	// 10^10, default 5000000: 5 MB/s).
	ThrottleBytesPerSecond uint64 `json:"throttle_bytes_per_second,omitempty"`
	// DurationSeconds is how long throttle and alternate_path last on the
	// node (60-86400, default 900).
	DurationSeconds int `json:"duration_seconds,omitempty"`
}

// AutomationRule is a stored rule (eridian.automation_rule/v1).
type AutomationRule struct {
	Schema   string `json:"schema"`
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
	AutomationRuleSpec
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

// AutomationRuleRequest creates or replaces a rule
// (eridian.automation_rule_request/v1). Zero numeric fields take the
// defaults (Normalize).
type AutomationRuleRequest struct {
	Schema string `json:"schema"`
	AutomationRuleSpec
}

// Normalize fills defaults: mode enforce, consecutive 2, recovery 2,
// cooldown 300 s, budget 3, 10 actions per hour, delivery in_app, target
// from, threshold 500 ms / 300 s for the conditions that need one.
func (s *AutomationRuleSpec) Normalize() {
	s.Name = strings.TrimSpace(s.Name)
	if s.Mode == "" {
		s.Mode = ModeEnforce
	}
	if s.Consecutive == 0 {
		s.Consecutive = 2
	}
	if s.Recovery == 0 {
		s.Recovery = 2
	}
	if s.CooldownSeconds == 0 {
		s.CooldownSeconds = 300
	}
	if s.Budget == 0 {
		s.Budget = 3
	}
	if s.MaxActionsPerHour == 0 {
		s.MaxActionsPerHour = 10
	}
	if s.Delivery == "" {
		s.Delivery = DeliveryInApp
	}
	if s.Condition.Link() && s.Target == "" {
		s.Target = TargetFrom
		if s.Action.NodeKind().PeerScoped() {
			s.Target = TargetTo
		}
	}
	if s.Action == ActionThrottle && s.ThrottleBytesPerSecond == 0 {
		s.ThrottleBytesPerSecond = DefaultThrottleRate
	}
	if s.Action.NodeKind().Timed() && s.DurationSeconds == 0 {
		s.DurationSeconds = DefaultActionDuration
	}
	if s.Condition == CondLinkHighLatency && s.ThresholdMs == 0 {
		s.ThresholdMs = 500
	}
	if s.Condition == CondNodeHeartbeatOverdue && s.ThresholdSeconds == 0 {
		s.ThresholdSeconds = 300
	}
}

func inRange(field string, v, lo, hi int) error {
	if v < lo || v > hi {
		return Errorf(CodeInvalidArgument, "%s must be between %d and %d", field, lo, hi).WithField(field)
	}
	return nil
}

func validIDs(field string, ids []string, prefix string) error {
	if len(ids) > MaxScopeEntries {
		return Errorf(CodeInvalidArgument, "%s: at most %d entries", field, MaxScopeEntries).WithField(field)
	}
	seen := map[string]bool{}
	for i, id := range ids {
		f := fmt.Sprintf("%s[%d]", field, i)
		if err := ValidateID(id, prefix); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[id] {
			return Errorf(CodeInvalidArgument, "duplicate %s", id).WithField(f)
		}
		seen[id] = true
	}
	return nil
}

// Validate checks the spec (after Normalize).
func (s *AutomationRuleSpec) Validate() error {
	if s.Name == "" || !validText(s.Name, 128) {
		return NewError(CodeInvalidArgument, "name must be 1-128 printable characters").WithField("name")
	}
	if s.Mode != ModeEnforce && s.Mode != ModeDryRun {
		return Errorf(CodeInvalidArgument, "mode must be enforce or dry_run").WithField("mode")
	}
	if !s.Condition.Valid() {
		return Errorf(CodeInvalidArgument, "unknown condition %q", s.Condition).WithField("condition")
	}
	if !s.Action.Valid() {
		return Errorf(CodeInvalidArgument, "unknown action %q", s.Action).WithField("action")
	}
	if s.Condition.Link() {
		if s.Target != TargetFrom && s.Target != TargetTo {
			return NewError(CodeInvalidArgument, "target must be from or to").WithField("target")
		}
	} else if s.Target != "" {
		return NewError(CodeInvalidArgument, "target applies to link conditions only").WithField("target")
	}
	if s.Condition == CondLinkHighLatency {
		if err := inRange("threshold_ms", s.ThresholdMs, 1, MaxLatencyThreshold); err != nil {
			return err
		}
	} else if s.ThresholdMs != 0 {
		return NewError(CodeInvalidArgument, "threshold_ms applies to link_high_latency only").WithField("threshold_ms")
	}
	if s.Condition == CondNodeHeartbeatOverdue {
		if err := inRange("threshold_seconds", s.ThresholdSeconds, MinOverdueSeconds, MaxOverdueSeconds); err != nil {
			return err
		}
	} else if s.ThresholdSeconds != 0 {
		return NewError(CodeInvalidArgument, "threshold_seconds applies to node_heartbeat_overdue only").WithField("threshold_seconds")
	}
	for _, c := range []struct {
		f          string
		v, lo, max int
	}{
		{"consecutive", s.Consecutive, 1, MaxRuleSamples}, {"recovery", s.Recovery, 1, MaxRuleSamples},
		{"cooldown_seconds", s.CooldownSeconds, 5, MaxCooldownSeconds}, {"budget", s.Budget, 1, MaxRuleBudget},
		{"max_actions_per_hour", s.MaxActionsPerHour, 1, MaxActionsPerHour},
	} {
		if err := inRange(c.f, c.v, c.lo, c.max); err != nil {
			return err
		}
	}
	if s.RequireApproval && s.Action == ActionAlert {
		return NewError(CodeInvalidArgument, "require_approval needs an action other than alert").WithField("require_approval")
	}
	if k := s.Action.NodeKind(); k.PeerScoped() && (!s.Condition.Link() || s.Target != TargetTo) {
		return Errorf(CodeInvalidArgument, "%s runs on a link's receiving node: it needs a link condition with target to", s.Action).WithField("target")
	}
	if s.Action == ActionThrottle {
		if s.ThrottleBytesPerSecond < MinThrottleRate || s.ThrottleBytesPerSecond > MaxThrottleRate {
			return Errorf(CodeInvalidArgument, "throttle_bytes_per_second must be between %d and %d", MinThrottleRate, MaxThrottleRate).WithField("throttle_bytes_per_second")
		}
	} else if s.ThrottleBytesPerSecond != 0 {
		return NewError(CodeInvalidArgument, "throttle_bytes_per_second applies to throttle only").WithField("throttle_bytes_per_second")
	}
	if s.Action.NodeKind().Timed() {
		if err := inRange("duration_seconds", s.DurationSeconds, MinActionDuration, MaxActionDuration); err != nil {
			return err
		}
	} else if s.DurationSeconds != 0 {
		return NewError(CodeInvalidArgument, "duration_seconds applies to throttle and alternate_path only").WithField("duration_seconds")
	}
	if !s.Delivery.Valid() {
		return NewError(CodeInvalidArgument, "delivery must be in_app, email or disabled").WithField("delivery")
	}
	if err := validIDs("scope.site_ids", s.Scope.SiteIDs, PrefixSite); err != nil {
		return err
	}
	if err := validIDs("scope.group_ids", s.Scope.GroupIDs, PrefixGroup); err != nil {
		return err
	}
	if err := validIDs("scope.node_ids", s.Scope.NodeIDs, PrefixNode); err != nil {
		return err
	}
	if len(s.Scope.Links) > MaxScopeEntries {
		return Errorf(CodeInvalidArgument, "scope.links: at most %d entries", MaxScopeEntries).WithField("scope.links")
	}
	if len(s.Scope.Links) > 0 && !s.Condition.Link() {
		return NewError(CodeInvalidArgument, "scope.links applies to link conditions only").WithField("scope.links")
	}
	seen := map[LinkRef]bool{}
	for i, l := range s.Scope.Links {
		f := fmt.Sprintf("scope.links[%d]", i)
		if err := ValidateID(l.FromNodeID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".from_node_id")
		}
		if err := ValidateID(l.ToNodeID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".to_node_id")
		}
		if l.FromNodeID == l.ToNodeID || seen[l] {
			return NewError(CodeInvalidArgument, "links must join two different nodes once").WithField(f)
		}
		seen[l] = true
	}
	return nil
}

// Validate checks the request; call Normalize first.
func (r *AutomationRuleRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaAutomationRuleRequest); err != nil {
		return err
	}
	return r.AutomationRuleSpec.Validate()
}

// ---- Dry run ---------------------------------------------------------------

// DryRunOutcome is what a rule would do for one matching target now.
type DryRunOutcome string

const (
	OutcomeWouldAct      DryRunOutcome = "would_act"      // action (or alert) would run now
	OutcomeNeedsApproval DryRunOutcome = "needs_approval" // an approval would be requested
	OutcomeWaiting       DryRunOutcome = "waiting"        // condition holds; fewer than consecutive samples so far
	OutcomeCooldown      DryRunOutcome = "cooldown"       // acted recently on this target
	OutcomeBudget        DryRunOutcome = "budget_exhausted"
	OutcomeRateLimited   DryRunOutcome = "rate_limited"
	OutcomePaused        DryRunOutcome = "paused"      // automation paused cluster-wide
	OutcomeNotActable    DryRunOutcome = "not_actable" // e.g. drain of a node that is not active
)

// AutomationMatch is one target matching a rule's condition now.
type AutomationMatch struct {
	NodeID     string        `json:"node_id"` // the node the action would apply to
	FromNodeID string        `json:"from_node_id,omitempty"`
	ToNodeID   string        `json:"to_node_id,omitempty"`
	Detail     string        `json:"detail"`
	Outcome    DryRunOutcome `json:"outcome"`
	Samples    int           `json:"samples,omitempty"` // consecutive matching samples so far (live rules)
}

// AutomationDryRun answers what a rule would do against the current fleet
// state (eridian.automation_dry_run/v1). Nothing is written.
type AutomationDryRun struct {
	Schema      string             `json:"schema"`
	RuleID      string             `json:"rule_id,omitempty"`
	Rule        AutomationRuleSpec `json:"rule"`
	EvaluatedAt time.Time          `json:"evaluated_at"`
	Candidates  int                `json:"candidates"` // targets in scope
	Matches     []AutomationMatch  `json:"matches"`
	Truncated   bool               `json:"truncated,omitempty"` // more than MaxDryRunMatches
	// ActionsLeftThisHour is the rule's (or the cluster's, whichever is
	// lower) remaining action allowance.
	ActionsLeftThisHour int `json:"actions_left_this_hour"`
}

// MaxDryRunMatches bounds AutomationDryRun.Matches.
const MaxDryRunMatches = 500

// ---- Approvals -------------------------------------------------------------

// ApprovalState values.
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalRejected = "rejected"
	ApprovalExpired  = "expired"
)

// AutomationApproval is an action waiting for (or decided by) an operator
// (eridian.automation_approval/v1).
type AutomationApproval struct {
	Schema  string           `json:"schema"`
	ID      string           `json:"id"`
	RuleID  string           `json:"rule_id"`
	AlertID string           `json:"alert_id,omitempty"`
	Action  AutomationAction `json:"action"`
	NodeID  string           `json:"node_id"`
	// PeerNodeID is the sending end of the link for redial,
	// alternate_path and throttle (card 37b).
	PeerNodeID  string     `json:"peer_node_id,omitempty"`
	Reason      string     `json:"reason"`
	State       string     `json:"state"`
	RequestedAt time.Time  `json:"requested_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	DecidedAt   *time.Time `json:"decided_at,omitempty"`
	DecidedBy   string     `json:"decided_by,omitempty"`
	Note        string     `json:"note,omitempty"`
	JobID       string     `json:"job_id,omitempty"`
}

// ApprovalDecision approves or rejects (eridian.approval_decision/v1).
type ApprovalDecision struct {
	Schema string `json:"schema"`
	Note   string `json:"note,omitempty"`
	// RuleRevision pins the timed action parameters shown at preview.
	RuleRevision uint64 `json:"rule_revision,omitempty"`
}

// Validate checks ApprovalDecision invariants.
func (d *ApprovalDecision) Validate() error {
	if err := CheckSchema(d.Schema, SchemaApprovalDecision); err != nil {
		return err
	}
	if !validText(d.Note, 256) {
		return NewError(CodeInvalidArgument, "note must be at most 256 printable characters").WithField("note")
	}
	return nil
}

// ---- Settings --------------------------------------------------------------

// HeartbeatAlerts configures the built-in overdue-heartbeat alert: an
// approved node silent for overdue_seconds opens one alert (deduplicated
// per node) that resolves when heartbeats resume.
type HeartbeatAlerts struct {
	Enabled            bool     `json:"enabled"`
	OverdueSeconds     int      `json:"overdue_seconds"` // 10-3600
	Delivery           Delivery `json:"delivery"`
	IncludeMaintenance bool     `json:"include_maintenance"`
}

// OpsSettings are the cluster-wide alert and automation settings
// (eridian.ops_settings/v1; resource ops_settings/main, revision 0 =
// defaults never changed).
type OpsSettings struct {
	Schema           string          `json:"schema"`
	Revision         uint64          `json:"revision"`
	AutomationPaused bool            `json:"automation_paused"`
	Heartbeat        HeartbeatAlerts `json:"heartbeat"`
	// MaxActionsPerHour bounds automated actions over every rule (1-1000).
	MaxActionsPerHour int `json:"max_actions_per_hour"`
	// MaxEmailsPerHour bounds emails sent (1-10000); beyond it
	// notifications stay in-app only (email "suppressed").
	MaxEmailsPerHour int `json:"max_emails_per_hour"`
	// ApprovalTTLSeconds is how long an approval stays pending (300-604800).
	ApprovalTTLSeconds int `json:"approval_ttl_seconds"`
	// Note says why this version was written (recorded in the version
	// history; never a setting).
	Note      string     `json:"note,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	// EmailConfigured (responses only) reports whether controller.smtp is
	// set in the configuration file.
	EmailConfigured bool `json:"email_configured"`
}

// DefaultOpsSettings returns the built-in settings.
func DefaultOpsSettings() OpsSettings {
	return OpsSettings{Schema: SchemaOpsSettings,
		Heartbeat:         HeartbeatAlerts{Enabled: true, OverdueSeconds: 60, Delivery: DeliveryInApp},
		MaxActionsPerHour: 30, MaxEmailsPerHour: 100, ApprovalTTLSeconds: 3600}
}

// Validate checks OpsSettings invariants.
func (s *OpsSettings) Validate() error {
	if err := CheckSchema(s.Schema, SchemaOpsSettings); err != nil {
		return err
	}
	if err := inRange("heartbeat.overdue_seconds", s.Heartbeat.OverdueSeconds, MinOverdueSeconds, 3600); err != nil {
		return err
	}
	if !s.Heartbeat.Delivery.Valid() {
		return NewError(CodeInvalidArgument, "heartbeat.delivery must be in_app, email or disabled").WithField("heartbeat.delivery")
	}
	if err := inRange("max_actions_per_hour", s.MaxActionsPerHour, 1, MaxActionsPerHour); err != nil {
		return err
	}
	if err := inRange("max_emails_per_hour", s.MaxEmailsPerHour, 1, 10000); err != nil {
		return err
	}
	if err := inRange("approval_ttl_seconds", s.ApprovalTTLSeconds, 300, 604800); err != nil {
		return err
	}
	return checkNote(s.Note)
}

// ---- Alerts ----------------------------------------------------------------

// Alert severities.
const (
	AlertWarning  = "warning"
	AlertCritical = "critical"
)

// Alert states.
const (
	AlertOpen     = "open"
	AlertResolved = "resolved"
)

// Alert sources.
const (
	AlertSourceHeartbeat = "heartbeat" // built-in overdue heartbeat alert
	AlertSourceRule      = "rule"      // an automation rule
)

// AlertSources lists every Alert.Source, in filter order: the values the
// alert list's source filter (GET /api/v1/alerts?source=) and the MCP
// alert tools accept.
func AlertSources() []string {
	return []string{AlertSourceHeartbeat, AlertSourceRule, AlertSourceZoneDNS, AlertSourceGeoIP, AlertSourceAccessLog, AlertSourceDNS}
}

// ValidAlertSource reports whether s is one of AlertSources.
func ValidAlertSource(s string) bool { return slices.Contains(AlertSources(), s) }

// Alert is one condition on one target (eridian.alert/v1). At most one
// alert per key is open: repeated detections raise occurrences and
// last_seen_at instead of new alerts or notifications (deduplication).
type Alert struct {
	Schema         string              `json:"schema"`
	ID             string              `json:"id"`
	Key            string              `json:"key"`
	Source         string              `json:"source"`
	RuleID         string              `json:"rule_id,omitempty"`
	Condition      AutomationCondition `json:"condition"`
	Severity       string              `json:"severity"`
	State          string              `json:"state"`
	Subject        Subject             `json:"subject"`
	FromNodeID     string              `json:"from_node_id,omitempty"`
	ToNodeID       string              `json:"to_node_id,omitempty"`
	Message        string              `json:"message"`
	DryRun         bool                `json:"dry_run,omitempty"`
	OpenedAt       time.Time           `json:"opened_at"`
	LastSeenAt     time.Time           `json:"last_seen_at"`
	ResolvedAt     *time.Time          `json:"resolved_at,omitempty"`
	Occurrences    int                 `json:"occurrences"`
	Actions        int                 `json:"actions"`
	AcknowledgedAt *time.Time          `json:"acknowledged_at,omitempty"`
	AcknowledgedBy string              `json:"acknowledged_by,omitempty"`
}

// AlertCounts counts alerts by state.
type AlertCounts struct {
	Open     int `json:"open"`
	Resolved int `json:"resolved"`
}

// AlertPage lists alerts newest first (eridian.alert_page/v1).
type AlertPage struct {
	Schema     string      `json:"schema"`
	Items      []Alert     `json:"items"`
	Counts     AlertCounts `json:"counts"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

// ---- Notifications -----------------------------------------------------------

// Notification kinds.
const (
	NotifyAlertOpened     = "alert_opened"
	NotifyAlertResolved   = "alert_resolved"
	NotifyActionFailed    = "action_failed"
	NotifyApprovalPending = "approval_pending"
)

// Email delivery states of a notification.
const (
	EmailNone       = "none"       // not emailed (in-app delivery or nobody opted in)
	EmailQueued     = "queued"     // jobs queued
	EmailSent       = "sent"       // every recipient accepted
	EmailFailed     = "failed"     // a recipient failed after retries
	EmailSuppressed = "suppressed" // hourly email limit reached
)

// Notification is one in-app inbox entry (eridian.notification/v1).
// Read is per signed-in user.
type Notification struct {
	Schema    string    `json:"schema"`
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Severity  string    `json:"severity"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	AlertID   string    `json:"alert_id,omitempty"`
	Subject   *Subject  `json:"subject,omitempty"`
	Email     string    `json:"email"`
	Read      bool      `json:"read"`
	CreatedAt time.Time `json:"created_at"`
}

// NotificationInbox is the caller's inbox, newest first
// (eridian.notification_inbox/v1).
type NotificationInbox struct {
	Schema     string         `json:"schema"`
	Items      []Notification `json:"items"`
	Unread     int            `json:"unread"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// NotificationRead marks notifications read for the caller
// (eridian.notification_read/v1): the listed IDs, or every one with all.
type NotificationRead struct {
	Schema string   `json:"schema"`
	IDs    []string `json:"ids,omitempty"`
	All    bool     `json:"all,omitempty"`
}

// Validate checks NotificationRead invariants.
func (n *NotificationRead) Validate() error {
	if err := CheckSchema(n.Schema, SchemaNotificationRead); err != nil {
		return err
	}
	if n.All == (len(n.IDs) > 0) {
		return NewError(CodeInvalidArgument, "give either ids or all").WithField("ids")
	}
	return validIDs("ids", n.IDs, PrefixNotification)
}

// AlertPreferences are the caller's own alert preferences
// (eridian.alert_preferences/v1): email opt-in and the lowest severity
// emailed.
type AlertPreferences struct {
	Schema      string     `json:"schema"`
	Email       bool       `json:"email"`
	MinSeverity string     `json:"min_severity"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
}

// Validate checks AlertPreferences invariants.
func (p *AlertPreferences) Validate() error {
	if err := CheckSchema(p.Schema, SchemaAlertPreferences); err != nil {
		return err
	}
	if p.MinSeverity != AlertWarning && p.MinSeverity != AlertCritical {
		return NewError(CodeInvalidArgument, "min_severity must be warning or critical").WithField("min_severity")
	}
	return nil
}
