package v1

import (
	"encoding/json"
	"testing"
	"time"
)

func sampleRuleSpec() AutomationRuleSpec {
	s := AutomationRuleSpec{Name: "Drain senders on failing links", Enabled: true, Condition: CondLinkFailing, Action: ActionDrain,
		Scope:           AutomationScope{SiteIDs: []string{fixedID(PrefixSite, 1)}, Links: []LinkRef{{FromNodeID: fixedID(PrefixNode, 1), ToNodeID: fixedID(PrefixNode, 2)}}},
		RequireApproval: true, Delivery: DeliveryEmail}
	s.Normalize()
	return s
}

func TestOpsGolden(t *testing.T) {
	at := t0.Add(time.Hour)
	rule := &AutomationRule{Schema: SchemaAutomationRule, ID: fixedID(PrefixAutomationRule, 1), Revision: 2, AutomationRuleSpec: sampleRuleSpec(),
		CreatedAt: t0, UpdatedAt: at, UpdatedBy: fixedID(PrefixUser, 1)}
	checkGolden(t, "automation_rule.json", SchemaAutomationRule, rule, func() any { return &AutomationRule{} })
	checkGolden(t, "automation_rule_request.json", SchemaAutomationRuleRequest,
		&AutomationRuleRequest{Schema: SchemaAutomationRuleRequest, AutomationRuleSpec: sampleRuleSpec()}, func() any { return &AutomationRuleRequest{} })

	dry := &AutomationDryRun{Schema: SchemaAutomationDryRun, RuleID: rule.ID, Rule: rule.AutomationRuleSpec, EvaluatedAt: at, Candidates: 12,
		Matches: []AutomationMatch{{NodeID: fixedID(PrefixNode, 1), FromNodeID: fixedID(PrefixNode, 1), ToNodeID: fixedID(PrefixNode, 2),
			Detail: "90 of 100 requests failed", Outcome: OutcomeNeedsApproval, Samples: 2}}, ActionsLeftThisHour: 9}
	checkGolden(t, "automation_dry_run.json", SchemaAutomationDryRun, dry, func() any { return &AutomationDryRun{} })

	settings := DefaultOpsSettings()
	settings.Revision, settings.UpdatedAt, settings.UpdatedBy, settings.EmailConfigured = 3, &at, fixedID(PrefixUser, 1), true
	settings.Heartbeat.Delivery, settings.Heartbeat.OverdueSeconds = DeliveryEmail, 90
	checkGolden(t, "ops_settings.json", SchemaOpsSettings, &settings, func() any { return &OpsSettings{} })

	resolved := at.Add(10 * time.Minute)
	alert := Alert{Schema: SchemaAlert, ID: fixedID(PrefixAlert, 1), Key: "rule:" + rule.ID + ":" + fixedID(PrefixNode, 1) + ">" + fixedID(PrefixNode, 2),
		Source: AlertSourceRule, RuleID: rule.ID, Condition: CondLinkFailing, Severity: AlertCritical, State: AlertResolved,
		Subject: Subject{Kind: ResourceNode, ID: fixedID(PrefixNode, 1)}, FromNodeID: fixedID(PrefixNode, 1), ToNodeID: fixedID(PrefixNode, 2),
		Message: "90 of 100 requests failed", OpenedAt: at, LastSeenAt: at.Add(5 * time.Minute), ResolvedAt: &resolved, Occurrences: 10,
		Actions: 1, AcknowledgedAt: &at, AcknowledgedBy: fixedID(PrefixUser, 1)}
	checkGolden(t, "alert_page.json", SchemaAlertPage, &AlertPage{Schema: SchemaAlertPage, Items: []Alert{alert},
		Counts: AlertCounts{Open: 3, Resolved: 1}, NextCursor: "1766059200000000000." + alert.ID}, func() any { return &AlertPage{} })

	decided := at.Add(time.Minute)
	checkGolden(t, "automation_approval.json", SchemaAutomationApproval, &AutomationApproval{Schema: SchemaAutomationApproval,
		ID: fixedID(PrefixApproval, 1), RuleID: rule.ID, AlertID: alert.ID, Action: ActionDrain, NodeID: fixedID(PrefixNode, 1),
		Reason: "automation \"Drain senders\": 90 of 100 requests failed", State: ApprovalApproved, RequestedAt: at,
		ExpiresAt: at.Add(time.Hour), DecidedAt: &decided, DecidedBy: fixedID(PrefixUser, 1), Note: "confirmed with NYC",
		JobID: fixedID(PrefixJob, 1)}, func() any { return &AutomationApproval{} })

	checkGolden(t, "notification_inbox.json", SchemaNotificationInbox, &NotificationInbox{Schema: SchemaNotificationInbox,
		Items: []Notification{{Schema: SchemaNotification, ID: fixedID(PrefixNotification, 1), Kind: NotifyAlertOpened, Severity: AlertWarning,
			Title: "Heartbeat overdue: sfo-edge-01", Body: "no heartbeat for 1m30s", AlertID: alert.ID,
			Subject: &Subject{Kind: ResourceNode, ID: fixedID(PrefixNode, 1)}, Email: EmailSent, CreatedAt: at}},
		Unread: 1, NextCursor: "41"}, func() any { return &NotificationInbox{} })

	job := Job{Schema: SchemaJob, ID: fixedID(PrefixJob, 1), Type: "ops.action", State: JobFailed, Attempts: 5, MaxAttempts: 5, RunAfter: at,
		LastError: "control busy", Payload: json.RawMessage(`{"action":"drain","node_id":"` + fixedID(PrefixNode, 1) + `"}`),
		Subject: &Subject{Kind: ResourceNode, ID: fixedID(PrefixNode, 1)}, Retryable: true, CreatedAt: t0, UpdatedAt: at}
	checkGolden(t, "job_page.json", SchemaJobPage, &JobPage{Schema: SchemaJobPage, Items: []Job{job},
		Counts: JobCounts{Queued: 1, Running: 0, Succeeded: 40, Failed: 1, Canceled: 2}, NextCursor: "1766053800000000000." + job.ID},
		func() any { return &JobPage{} })

	checkGolden(t, "alert_preferences.json", SchemaAlertPreferences, &AlertPreferences{Schema: SchemaAlertPreferences, Email: true,
		MinSeverity: AlertCritical, UpdatedAt: &at}, func() any { return &AlertPreferences{} })
	checkGolden(t, "notification_read.json", SchemaNotificationRead, &NotificationRead{Schema: SchemaNotificationRead,
		IDs: []string{fixedID(PrefixNotification, 1)}}, func() any { return &NotificationRead{} })
	checkGolden(t, "approval_decision.json", SchemaApprovalDecision, &ApprovalDecision{Schema: SchemaApprovalDecision, Note: "ok"},
		func() any { return &ApprovalDecision{} })
}

func TestAutomationRuleValidation(t *testing.T) {
	ok := sampleRuleSpec()
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	node := AutomationRuleSpec{Name: "overdue", Condition: CondNodeHeartbeatOverdue, Action: ActionMaintenance}
	node.Normalize()
	if node.ThresholdSeconds != 300 || node.Target != "" || node.Consecutive != 2 || node.Budget != 3 || node.Validate() != nil {
		t.Fatalf("node defaults: %+v %v", node, node.Validate())
	}
	for name, c := range map[string]struct {
		mut   func(*AutomationRuleSpec)
		field string
	}{
		"name":      {func(s *AutomationRuleSpec) { s.Name = "" }, "name"},
		"mode":      {func(s *AutomationRuleSpec) { s.Mode = "maybe" }, "mode"},
		"condition": {func(s *AutomationRuleSpec) { s.Condition = "link_flaps" }, "condition"},
		"action":    {func(s *AutomationRuleSpec) { s.Action = "reboot" }, "action"},
		// Card 37b: link actions run on the receiving node only.
		"redial from":   {func(s *AutomationRuleSpec) { s.Action, s.RequireApproval = ActionRedial, false }, "target"},
		"throttle node": {func(s *AutomationRuleSpec) { s.Condition, s.Target, s.Action = CondNodeFailing, "", ActionThrottle }, "target"},
		"throttle rate": {func(s *AutomationRuleSpec) {
			s.Action, s.Target, s.ThrottleBytesPerSecond, s.DurationSeconds = ActionThrottle, TargetTo, 1000, 900
		}, "throttle_bytes_per_second"},
		"throttle duration": {func(s *AutomationRuleSpec) {
			s.Action, s.Target, s.ThrottleBytesPerSecond, s.DurationSeconds = ActionThrottle, TargetTo, DefaultThrottleRate, 30
		}, "duration_seconds"},
		"rate on drain":     {func(s *AutomationRuleSpec) { s.ThrottleBytesPerSecond = DefaultThrottleRate }, "throttle_bytes_per_second"},
		"duration on drain": {func(s *AutomationRuleSpec) { s.DurationSeconds = 900 }, "duration_seconds"},
		"target":            {func(s *AutomationRuleSpec) { s.Target = "both" }, "target"},
		"threshold_ms":      {func(s *AutomationRuleSpec) { s.ThresholdMs = 10 }, "threshold_ms"},
		"consecutive":       {func(s *AutomationRuleSpec) { s.Consecutive = 61 }, "consecutive"},
		"recovery":          {func(s *AutomationRuleSpec) { s.Recovery = -1 }, "recovery"},
		"cooldown":          {func(s *AutomationRuleSpec) { s.CooldownSeconds = 86401 }, "cooldown_seconds"},
		"rate":              {func(s *AutomationRuleSpec) { s.MaxActionsPerHour = 1001 }, "max_actions_per_hour"},
		"approval":          {func(s *AutomationRuleSpec) { s.Action = ActionAlert }, "require_approval"},
		"delivery":          {func(s *AutomationRuleSpec) { s.Delivery = "pager" }, "delivery"},
		"site id":           {func(s *AutomationRuleSpec) { s.Scope.SiteIDs = []string{"site_x"} }, "scope.site_ids[0]"},
		"dup group": {func(s *AutomationRuleSpec) {
			s.Scope.GroupIDs = []string{fixedID(PrefixGroup, 1), fixedID(PrefixGroup, 1)}
		}, "scope.group_ids[1]"},
		"self link":     {func(s *AutomationRuleSpec) { s.Scope.Links[0].ToNodeID = s.Scope.Links[0].FromNodeID }, "scope.links[0]"},
		"link node id":  {func(s *AutomationRuleSpec) { s.Scope.Links[0].FromNodeID = "x" }, "scope.links[0].from_node_id"},
		"control chars": {func(s *AutomationRuleSpec) { s.Name = "a\nb" }, "name"},
	} {
		s := sampleRuleSpec()
		s.Scope.Links = append([]LinkRef(nil), s.Scope.Links...)
		c.mut(&s)
		err := s.Validate()
		if CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != c.field {
			t.Errorf("%s: %v", name, err)
		}
	}
	if (&AutomationRuleRequest{Schema: "meridian.automation_rule_request/v2", AutomationRuleSpec: ok}).Validate() == nil {
		t.Fatal("v2 accepted")
	}
	if !CondLinkUnknown.Link() || CondNodeFailing.Link() || !(AutomationScope{}).Fleet() {
		t.Fatal("helpers")
	}
}

func TestOpsSettingsAndBodies(t *testing.T) {
	s := DefaultOpsSettings()
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		mut   func(*OpsSettings)
		field string
	}{
		"overdue":  {func(s *OpsSettings) { s.Heartbeat.OverdueSeconds = 9 }, "heartbeat.overdue_seconds"},
		"delivery": {func(s *OpsSettings) { s.Heartbeat.Delivery = "" }, "heartbeat.delivery"},
		"actions":  {func(s *OpsSettings) { s.MaxActionsPerHour = 0 }, "max_actions_per_hour"},
		"emails":   {func(s *OpsSettings) { s.MaxEmailsPerHour = 10001 }, "max_emails_per_hour"},
		"ttl":      {func(s *OpsSettings) { s.ApprovalTTLSeconds = 60 }, "approval_ttl_seconds"},
	} {
		x := DefaultOpsSettings()
		c.mut(&x)
		if err := x.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != c.field {
			t.Errorf("%s: %v", name, err)
		}
	}
	if (&NotificationRead{Schema: SchemaNotificationRead}).Validate() == nil ||
		(&NotificationRead{Schema: SchemaNotificationRead, All: true, IDs: []string{fixedID(PrefixNotification, 1)}}).Validate() == nil ||
		(&NotificationRead{Schema: SchemaNotificationRead, All: true}).Validate() != nil {
		t.Fatal("notification read validation")
	}
	if (&AlertPreferences{Schema: SchemaAlertPreferences, MinSeverity: "info"}).Validate() == nil {
		t.Fatal("severity accepted")
	}
}
