package mcpfleet

import (
	"context"
	"net/http"
	"net/url"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

const (
	rulesPath     = "/api/v1/automation/rules"
	approvalsPath = "/api/v1/automation/approvals"
)

type AutomationRulesInput struct {
	Action string                    `json:"action,omitempty" jsonschema:"Defaults to get with rule_id or list without it."`
	RuleID string                    `json:"rule_id,omitempty"`
	Rule   *apiv1.AutomationRuleSpec `json:"rule,omitempty" jsonschema:"Unsaved rule for dry_run_draft only. Empty scope covers the fleet."`
	Cursor string                    `json:"cursor,omitempty"`
	Limit  int                       `json:"limit,omitempty"`
}

type AutomationRulesOutput struct {
	mcpserver.Page[apiv1.AutomationRule]
	DryRun *apiv1.AutomationDryRun `json:"dry_run,omitempty"`
}

type RuleChangeInput struct {
	Action       string                    `json:"action"`
	RuleID       string                    `json:"rule_id,omitempty"`
	Rule         *apiv1.AutomationRuleSpec `json:"rule,omitempty" jsonschema:"Full rule for create or update. Empty scope covers the fleet. Omitted settings take controller defaults."`
	Mode         string                    `json:"mode,omitempty"`
	Confirmation string                    `json:"confirmation,omitempty"`
}

type RuleImpact struct {
	Action   string                    `json:"action"`
	Current  *apiv1.AutomationRule     `json:"current,omitempty"`
	Proposed *apiv1.AutomationRuleSpec `json:"proposed,omitempty"`
}

type ApprovalsInput struct {
	State  string `json:"state,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type ApprovalChangeInput struct {
	Action       string `json:"action"`
	ApprovalID   string `json:"approval_id"`
	Note         string `json:"note,omitempty"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
}

type ApprovalImpact struct {
	Decision           string                   `json:"decision"`
	Note               string                   `json:"note,omitempty"`
	Approval           apiv1.AutomationApproval `json:"approval"`
	RuleRevision       uint64                   `json:"rule_revision,omitempty"`
	DurationSeconds    int                      `json:"duration_seconds,omitempty"`
	RateBytesPerSecond uint64                   `json:"rate_bytes_per_second,omitempty"`
}

func ruleSchema(in *jsonschema.Schema) {
	maxLen(in, 64, "rule_id")
	spec := in.Properties["rule"]
	// Normalize fills the remaining fields. Require an explicit scope
	// and enabled flag so a fleet-wide change is visible to the caller.
	spec.Required = []string{"name", "enabled", "condition", "action", "scope"}
	enum(spec, "mode", string(apiv1.ModeEnforce), string(apiv1.ModeDryRun))
	enum(spec, "target", string(apiv1.TargetFrom), string(apiv1.TargetTo))
	enum(spec, "delivery", string(apiv1.DeliveryInApp), string(apiv1.DeliveryEmail), string(apiv1.DeliveryDisabled))
	for _, v := range apiv1.AutomationConditions {
		p := spec.Properties["condition"]
		p.Enum = append(p.Enum, string(v))
	}
	for _, v := range apiv1.AutomationActions {
		p := spec.Properties["action"]
		p.Enum = append(p.Enum, string(v))
	}
}

func (m *module) automation(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_automation_rules", Title: "Inspect or simulate automation rules", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List automation rules, get one by rule_id, dry_run a stored rule against live state, or dry_run_draft an unsaved rule. Simulations never write or notify.",
		Schema: func(in *jsonschema.Schema) {
			ruleSchema(in)
			mcpserver.PageSchema(in)
			enum(in, "action", "list", "get", "dry_run", "dry_run_draft")
		},
	}, automationRules)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_automation_rule_change", Title: "Change an automation rule", Group: mcpserver.GroupFleet, Permissions: writePerms, Destructive: true,
		Description: "Create, fully replace or delete a rule. Preview shows the current and proposed settings including defaults. Confirm before applying. Simulate with eridian_automation_rules.",
		Schema: func(in *jsonschema.Schema) {
			ruleSchema(in)
			modeSchema(in)
			enum(in, "action", "create", "update", "delete")
		},
	}, m.ruleChange)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_automation_approvals", Title: "List automation approvals", Group: mcpserver.GroupFleet, Permissions: readPerms, ReadOnly: true,
		Description: "List automation actions awaiting a decision or already decided, newest first. Filter by state.",
		Schema: func(in *jsonschema.Schema) {
			mcpserver.PageSchema(in)
			enum(in, "state", apiv1.ApprovalPending, apiv1.ApprovalApproved, apiv1.ApprovalRejected, apiv1.ApprovalExpired)
		},
	}, automationApprovals)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_automation_approval_change", Title: "Decide an automation approval", Group: mcpserver.GroupFleet, Permissions: writePerms, Destructive: true,
		Description: "Approve to queue the real action on the indicated node or reject to close without running it. Review the action, target, peer and any timing and rate limits with the user before confirming.",
		Schema: func(in *jsonschema.Schema) {
			modeSchema(in)
			enum(in, "action", "approve", "reject")
			maxLen(in, 64, "approval_id")
			maxLen(in, 256, "note")
		},
	}, m.approvalChange)
}

func readRule(ctx context.Context, c *mcpserver.Call, id string) (apiv1.AutomationRule, error) {
	var rule apiv1.AutomationRule
	if err := checkID(id, apiv1.PrefixAutomationRule, "rule_id"); err != nil {
		return rule, err
	}
	err := get(ctx, c, rulesPath+"/"+esc(id), nil, &rule)
	return rule, err
}

func ruleRequest(spec *apiv1.AutomationRuleSpec) (apiv1.AutomationRuleRequest, error) {
	req := apiv1.AutomationRuleRequest{Schema: apiv1.SchemaAutomationRuleRequest}
	if spec == nil {
		return req, apiv1.NewError(apiv1.CodeInvalidArgument, "rule is required").WithField("rule")
	}
	req.AutomationRuleSpec = *spec
	req.Normalize()
	return req, req.Validate()
}

func automationRules(ctx context.Context, c *mcpserver.Call, in AutomationRulesInput) (AutomationRulesOutput, error) {
	out := AutomationRulesOutput{}
	out.Items = []apiv1.AutomationRule{}
	if in.Action == "" {
		in.Action = "list"
		if in.RuleID != "" {
			in.Action = "get"
		}
	}
	if in.Action != "list" && (in.Cursor != "" || in.Limit != 0) {
		return out, apiv1.NewError(apiv1.CodeInvalidArgument, "only list accepts cursor and limit")
	}
	if in.Action != "dry_run_draft" && in.Rule != nil {
		return out, apiv1.NewError(apiv1.CodeInvalidArgument, "only dry_run_draft accepts rule").WithField("rule")
	}
	if (in.Action == "list" || in.Action == "dry_run_draft") && in.RuleID != "" {
		return out, apiv1.NewError(apiv1.CodeInvalidArgument, "only get and dry_run accept rule_id").WithField("rule_id")
	}
	switch in.Action {
	case "list":
		var p apiv1.Page[apiv1.AutomationRule]
		if err := get(ctx, c, rulesPath, nil, &p); err != nil {
			return out, err
		}
		page, err := mcpserver.PaginateSlice(p.Items, in.Cursor, in.Limit)
		out.Page = page
		return out, err
	case "get":
		rule, err := readRule(ctx, c, in.RuleID)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, rule)
		return out, nil
	case "dry_run":
		if err := checkID(in.RuleID, apiv1.PrefixAutomationRule, "rule_id"); err != nil {
			return out, err
		}
		out.DryRun = new(apiv1.AutomationDryRun)
		err := send(ctx, c, http.MethodPost, rulesPath+"/"+esc(in.RuleID)+"/dry-run", 0, nil, out.DryRun)
		return out, err
	case "dry_run_draft":
		req, err := ruleRequest(in.Rule)
		if err != nil {
			return out, err
		}
		out.DryRun = new(apiv1.AutomationDryRun)
		err = send(ctx, c, http.MethodPost, "/api/v1/automation/dry-run", 0, req, out.DryRun)
		return out, err
	}
	return out, apiv1.NewError(apiv1.CodeInvalidArgument, "invalid rule action").WithField("action")
}

// confirmOperation gates writes that always require review. The caller
// supplies the request without mode or confirmation and uses the returned
// grant's revisions for the controller's atomic checks.
func confirmOperation[I, R any](m *module, c *mcpserver.Call, tool string, key any, mode, token, reason string, impact I, revs map[string]uint64) (ChangeResult[I, R], *grant, error) {
	out := ChangeResult[I, R]{Mode: mode, Impact: impact, Disruptive: true, DisruptiveReasons: []string{reason}, RequiresConfirmation: true}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, revs, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(true)
		return out, nil, nil
	}
	if token == "" {
		return out, nil, errNeedConfirmation(out.DisruptiveReasons)
	}
	g, err := m.conf.redeem(c, tool, token, key)
	return out, g, err
}

func (m *module) ruleChange(ctx context.Context, c *mcpserver.Call, in RuleChangeInput) (ChangeResult[RuleImpact, apiv1.AutomationRule], error) {
	type R = ChangeResult[RuleImpact, apiv1.AutomationRule]
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	impact := RuleImpact{Action: in.Action}
	method, path := http.MethodPost, rulesPath
	revs := map[string]uint64{}
	reason := "an enabled rule can notify users or automatically change node behavior"
	switch in.Action {
	case "create":
		if in.RuleID != "" {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "create takes no rule_id").WithField("rule_id")
		}
	case "update", "delete":
		cur, err := readRule(ctx, c, in.RuleID)
		if err != nil {
			return R{}, err
		}
		impact.Current = &cur
		revs[in.RuleID] = cur.Revision
		method, path = http.MethodPut, path+"/"+esc(in.RuleID)
	default:
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "invalid rule change").WithField("action")
	}
	var body any
	if in.Action == "delete" {
		if in.Rule != nil {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "delete takes no rule").WithField("rule")
		}
		method = http.MethodDelete
		reason = "deletion stops evaluation, resolves open alerts and closes pending approvals"
	} else {
		req, err := ruleRequest(in.Rule)
		if err != nil {
			return R{}, err
		}
		body = req
		impact.Proposed = &req.AutomationRuleSpec
	}
	key := in
	key.Mode, key.Confirmation = "", ""
	out, g, err := confirmOperation[RuleImpact, apiv1.AutomationRule](m, c, "eridian_automation_rule_change", key, mode, in.Confirmation, reason, impact, revs)
	if err != nil || g == nil {
		return out, err
	}
	var result any
	if method != http.MethodDelete {
		out.Result = new(apiv1.AutomationRule)
		result = out.Result
	}
	if err := send(ctx, c, method, path, g.revs[in.RuleID], body, result); err != nil {
		return R{}, err
	}
	out.Applied = true
	return out, nil
}

func automationApprovals(ctx context.Context, c *mcpserver.Call, in ApprovalsInput) (mcpserver.Page[apiv1.AutomationApproval], error) {
	q := url.Values{}
	setIf(q, "state", in.State)
	var page mcpserver.Page[apiv1.AutomationApproval]
	if err := pageQuery(q, "before", in.Cursor, in.Limit); err != nil {
		return page, err
	}
	if err := get(ctx, c, approvalsPath, q, &page); err != nil {
		return page, err
	}
	page.HasMore = page.NextCursor != ""
	return page, nil
}

// The API lists approvals but has no single-approval endpoint.
func pendingApproval(ctx context.Context, c *mcpserver.Call, id string) (apiv1.AutomationApproval, error) {
	if err := checkID(id, apiv1.PrefixApproval, "approval_id"); err != nil {
		return apiv1.AutomationApproval{}, err
	}
	q := ApprovalsInput{State: apiv1.ApprovalPending, Limit: mcpserver.MaxPageLimit}
	for {
		page, err := automationApprovals(ctx, c, q)
		if err != nil {
			return apiv1.AutomationApproval{}, err
		}
		for _, a := range page.Items {
			if a.ID == id {
				return a, nil
			}
		}
		if !page.HasMore || page.NextCursor == q.Cursor {
			break
		}
		q.Cursor = page.NextCursor
	}
	return apiv1.AutomationApproval{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "no pending approval %s", id).WithField("approval_id")
}

func (m *module) approvalChange(ctx context.Context, c *mcpserver.Call, in ApprovalChangeInput) (ChangeResult[ApprovalImpact, apiv1.AutomationApproval], error) {
	type R = ChangeResult[ApprovalImpact, apiv1.AutomationApproval]
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if in.Action != "approve" && in.Action != "reject" {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "expected approve or reject").WithField("action")
	}
	req := apiv1.ApprovalDecision{Schema: apiv1.SchemaApprovalDecision, Note: in.Note}
	if err := req.Validate(); err != nil {
		return R{}, err
	}
	a, err := pendingApproval(ctx, c, in.ApprovalID)
	if err != nil {
		return R{}, err
	}
	if !m.conf.now().Before(a.ExpiresAt) {
		return R{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "approval expired").WithField("approval_id")
	}
	impact := ApprovalImpact{Decision: in.Action, Note: in.Note, Approval: a}
	reason := "reject closes the request without running the action"
	if in.Action == "approve" {
		reason = "approve queues " + string(a.Action) + " on " + a.NodeID
		if a.Action.NodeKind().Timed() {
			rule, err := readRule(ctx, c, a.RuleID)
			if err != nil {
				return R{}, err
			}
			impact.RuleRevision = rule.Revision
			// Match ops.actionPayload.params: a rule that now specifies
			// another action supplies no parameters to this approval.
			spec := rule.AutomationRuleSpec
			if spec.Action != a.Action {
				spec = apiv1.AutomationRuleSpec{Action: a.Action}
			}
			spec.Normalize()
			impact.DurationSeconds = spec.DurationSeconds
			impact.RateBytesPerSecond = spec.ThrottleBytesPerSecond
		}
	}
	key := in
	key.Mode, key.Confirmation = "", ""
	out, g, err := confirmOperation[ApprovalImpact, apiv1.AutomationApproval](m, c, "eridian_automation_approval_change", key, mode, in.Confirmation, reason, impact, map[string]uint64{a.RuleID: impact.RuleRevision})
	if err != nil || g == nil {
		return out, err
	}
	req.RuleRevision = g.revs[a.RuleID]
	var result apiv1.AutomationApproval
	if err := send(ctx, c, http.MethodPost, approvalsPath+"/"+esc(a.ID)+"/"+in.Action, 0, req, &result); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &result
	return out, nil
}
