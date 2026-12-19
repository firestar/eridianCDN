package controller

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/config"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/httpapi"
	"meridian/internal/ops"
	"meridian/internal/ops/smtptest"
)

// TestOpsEndToEnd wires ops like Services over the real control stream:
// an approved agent stops heartbeating, the built-in overdue alert opens
// once, the in-app inbox and a local mail sink receive it, and the agent
// coming back resolves it. Rules, dry runs, settings and preferences go
// through the HTTP API with permissions (viewer reads, cannot change) and
// If-Match revisions.
func TestOpsEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: 200 * time.Millisecond})
	sink, err := smtptest.Start(smtptest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	cfg := &config.Config{Controller: &config.Controller{PublicURL: "https://meridian.example.com",
		SMTP: &config.SMTP{Host: "127.0.0.1", Port: sink.Port(), Security: config.SMTPNone, From: "Meridian <alerts@example.com>"}}}
	opts := OpsOptions(cfg, ctl, nil, slog.New(slog.DiscardHandler))
	opts.Links, opts.Interval, opts.Poll = nil, 100*time.Millisecond, 50*time.Millisecond
	svc := ops.New(auth.Static(st), opts)
	cctx, cstop := context.WithCancel(ctx)
	cdone, odone := make(chan struct{}), make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	<-ctl.Ready()
	go func() { svc.Run(cctx); close(odone) }()
	defer func() { cstop(); <-odone; <-cdone }()

	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		svc.Routes(mux, a)
	}))
	defer srv.Close()
	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", TLSConfig: en.ServerTLSConfig(),
		Handler: NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(ctl, en)), OnShutdown: ctl.BeginShutdown}
	nctx, nstop := context.WithCancel(ctx)
	ndone := make(chan error, 1)
	go func() { ndone <- nodes.Run(nctx) }()
	defer func() { nstop(); <-ndone }()
	var addr net.Addr
	for addr == nil {
		time.Sleep(time.Millisecond)
		addr = nodes.BoundAddr()
	}

	anon := &apiCall{t: t, base: srv.URL}
	anon.do("GET", "/api/v1/alerts", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}
	r = owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "viewer@example.com", Role: apiv1.UserViewer}, nil)
	var inv apiv1.TeamInvitation
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaTeamInvitation, &inv) != nil {
		t.Fatalf("invite: %d %s", r.status, r.body)
	}
	r = anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: inv.Token, Password: "viewer password 12"}, nil)
	if r.status != 201 {
		t.Fatalf("accept: %d %s", r.status, r.body)
	}
	viewer := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	decode := func(r reply, schema string, v any) {
		t.Helper()
		if (r.status != 200 && r.status != 201 && r.status != 202) || apiv1.Decode([]byte(r.body), schema, v) != nil {
			t.Fatalf("%s: %d %s", schema, r.status, r.body)
		}
	}

	// Settings: viewers read, cannot change; first write needs no If-Match.
	var set apiv1.OpsSettings
	decode(viewer.do("GET", "/api/v1/ops/settings", nil, nil), apiv1.SchemaOpsSettings, &set)
	if set.Revision != 0 || !set.EmailConfigured || set.Heartbeat.OverdueSeconds != 60 {
		t.Fatalf("default settings %+v", set)
	}
	set.Heartbeat.OverdueSeconds, set.Heartbeat.Delivery = 10, apiv1.DeliveryEmail
	viewer.do("PUT", "/api/v1/ops/settings", set, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	if r := owner.do("PUT", "/api/v1/ops/settings", set, nil); r.status != 200 || r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("put settings: %d %s", r.status, r.body)
	}
	owner.do("PUT", "/api/v1/ops/settings", set, map[string]string{"If-Match": `"7"`}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	var prefs apiv1.AlertPreferences
	decode(owner.do("PUT", "/api/v1/me/alert-preferences", apiv1.AlertPreferences{Schema: apiv1.SchemaAlertPreferences, Email: true,
		MinSeverity: apiv1.AlertWarning}, nil), apiv1.SchemaAlertPreferences, &prefs)
	decode(owner.do("GET", "/api/v1/me/alert-preferences", nil, nil), apiv1.SchemaAlertPreferences, &prefs)
	if !prefs.Email || prefs.UpdatedAt == nil {
		t.Fatalf("prefs %+v", prefs)
	}

	// One approved agent on the real control stream.
	invN, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "ops-01")
	client := enroll.NewClient(filepath.Join(data, enroll.IdentityDir), "https://"+addr.String(), nil)
	roles := []apiv1.Role{apiv1.RoleAgent}
	e, err := client.Enroll(ctx, invN.Token, enroll.EnrollInfo{Hostname: "ops-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: roles, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	startAgent := func() context.CancelFunc {
		ag := control.NewAgent(client, filepath.Join(data, control.Dir), "test", roles, nil)
		ag.MaxBackoff = 200 * time.Millisecond
		actx, astop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { ag.Run(actx); close(done) }()
		return func() { astop(); <-done }
	}
	stopAgent := startAgent()
	defer func() { stopAgent() }()
	waitFor := func(what string, limit time.Duration, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(limit); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	waitFor("agent online", 10*time.Second, func() bool {
		h, err := ctl.Health(ctx, e.NodeID)
		return err == nil && h.Connectivity == apiv1.ConnOnline
	})

	// Rules over HTTP: create, read with ETag, conditional update, dry run.
	req := apiv1.AutomationRuleRequest{Schema: apiv1.SchemaAutomationRuleRequest, AutomationRuleSpec: apiv1.AutomationRuleSpec{
		Name: "Silent nodes to maintenance", Enabled: true, Condition: apiv1.CondNodeHeartbeatOverdue, ThresholdSeconds: 3600,
		Action: apiv1.ActionMaintenance, RequireApproval: true}}
	viewer.do("POST", "/api/v1/automation/rules", req, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	var rule apiv1.AutomationRule
	decode(owner.do("POST", "/api/v1/automation/rules", req, nil), apiv1.SchemaAutomationRule, &rule)
	if rule.Revision != 1 || rule.Consecutive != 2 {
		t.Fatalf("rule %+v", rule)
	}
	bad := req
	bad.Condition = "link_flaps"
	owner.do("POST", "/api/v1/automation/rules", bad, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	req.Name = "Silent nodes (gated)"
	owner.do("PUT", "/api/v1/automation/rules/"+rule.ID, req, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if r := owner.do("PUT", "/api/v1/automation/rules/"+rule.ID, req, map[string]string{"If-Match": `"1"`}); r.status != 200 || r.res.Header.Get("ETag") != `"2"` {
		t.Fatalf("update rule: %d %s", r.status, r.body)
	}
	if r := viewer.do("GET", "/api/v1/automation/rules", nil, nil); r.status != 200 || !strings.Contains(r.body, "Silent nodes (gated)") {
		t.Fatalf("list rules: %d %s", r.status, r.body)
	}
	var dry apiv1.AutomationDryRun
	draft := req
	draft.ThresholdSeconds = 10
	decode(viewer.do("POST", "/api/v1/automation/dry-run", draft, nil), apiv1.SchemaAutomationDryRun, &dry)
	if dry.Candidates != 1 || len(dry.Matches) != 0 {
		t.Fatalf("dry run while online: %+v", dry)
	}
	decode(viewer.do("POST", "/api/v1/automation/rules/"+rule.ID+"/dry-run", nil, nil), apiv1.SchemaAutomationDryRun, &dry)
	if dry.RuleID != rule.ID || dry.Rule.Name != "Silent nodes (gated)" {
		t.Fatalf("stored dry run: %+v", dry)
	}

	// The agent stops: one alert, one inbox entry, one email.
	stopAgent()
	alerts := func(q string) apiv1.AlertPage {
		var p apiv1.AlertPage
		decode(viewer.do("GET", "/api/v1/alerts"+q, nil, nil), apiv1.SchemaAlertPage, &p)
		return p
	}
	waitFor("overdue alert", 25*time.Second, func() bool { return alerts("?state=open").Counts.Open == 1 })
	open := alerts("?state=open&node=" + e.NodeID)
	if len(open.Items) != 1 || open.Items[0].Source != apiv1.AlertSourceHeartbeat || open.Items[0].Subject.ID != e.NodeID {
		t.Fatalf("open alerts %+v", open.Items)
	}
	msgs := sink.Wait(1, 10*time.Second)
	if len(msgs) != 1 || msgs[0].To[0] != "owner@example.com" || !strings.Contains(msgs[0].Data, "Subject: [Meridian] Heartbeat overdue: ops-01") {
		t.Fatalf("emails %+v", msgs)
	}
	time.Sleep(300 * time.Millisecond) // more samples: still one alert, one email
	if p := alerts(""); p.Counts.Open != 1 || p.Counts.Resolved != 0 || len(sink.Messages()) != 1 {
		t.Fatalf("dedupe: %+v, %d emails", p.Counts, len(sink.Messages()))
	}
	var in apiv1.NotificationInbox
	decode(viewer.do("GET", "/api/v1/notifications?unread=true", nil, nil), apiv1.SchemaNotificationInbox, &in)
	if in.Unread != 1 || len(in.Items) != 1 || in.Items[0].Email != apiv1.EmailSent {
		t.Fatalf("viewer inbox %+v", in)
	}
	if r := viewer.do("POST", "/api/v1/notifications/read", apiv1.NotificationRead{Schema: apiv1.SchemaNotificationRead, All: true}, nil); r.status != 204 {
		t.Fatalf("read all: %d %s", r.status, r.body)
	}
	decode(viewer.do("GET", "/api/v1/notifications", nil, nil), apiv1.SchemaNotificationInbox, &in)
	if in.Unread != 0 || !in.Items[0].Read {
		t.Fatalf("after read all %+v", in)
	}
	viewer.do("POST", "/api/v1/alerts/"+open.Items[0].ID+"/acknowledge", nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	var acked apiv1.Alert
	decode(owner.do("POST", "/api/v1/alerts/"+open.Items[0].ID+"/acknowledge", nil, nil), apiv1.SchemaAlert, &acked)
	if acked.AcknowledgedBy != ownerActor.ID {
		t.Fatalf("ack %+v", acked)
	}

	// Job history: the email job with its timeline.
	var jobs apiv1.JobPage
	decode(viewer.do("GET", "/api/v1/jobs?type=ops.email", nil, nil), apiv1.SchemaJobPage, &jobs)
	if len(jobs.Items) != 1 || jobs.Counts.Succeeded != 1 || jobs.Items[0].Subject == nil || jobs.Items[0].Subject.Kind != apiv1.ResourceNotification {
		t.Fatalf("jobs %+v", jobs)
	}
	var job apiv1.Job
	decode(viewer.do("GET", "/api/v1/jobs/"+jobs.Items[0].ID, nil, nil), apiv1.SchemaJob, &job)
	if len(job.Timeline) < 2 || job.Timeline[0].Type != "job.queued" {
		t.Fatalf("job timeline %+v", job.Timeline)
	}
	viewer.do("POST", "/api/v1/jobs/"+job.ID+"/retry", nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	owner.do("POST", "/api/v1/jobs/"+job.ID+"/retry", nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	viewer.do("GET", "/api/v1/jobs?state=bogus", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	// The agent returns: resolved, recovery email.
	stopAgent = startAgent()
	waitFor("alert resolved", 15*time.Second, func() bool { p := alerts(""); return p.Counts.Open == 0 && p.Counts.Resolved == 1 })
	if msgs := sink.Wait(2, 10*time.Second); len(msgs) != 2 || !strings.Contains(msgs[1].Data, "Heartbeat resumed: ops-01") {
		t.Fatalf("recovery email missing: %d", len(msgs))
	}

	// Delete the rule with its revision.
	owner.do("DELETE", "/api/v1/automation/rules/"+rule.ID, nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if r := owner.do("DELETE", "/api/v1/automation/rules/"+rule.ID, nil, map[string]string{"If-Match": `"2"`}); r.status != 204 {
		t.Fatalf("delete rule: %d %s", r.status, r.body)
	}
	viewer.do("GET", "/api/v1/automation/rules/"+rule.ID, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	if r := viewer.do("GET", "/api/v1/events?type=alert.", nil, nil); r.status != 200 || !strings.Contains(r.body, "alert.opened") ||
		!strings.Contains(r.body, "alert.resolved") || !strings.Contains(r.body, "alert.acknowledged") {
		t.Fatalf("audit: %d %s", r.status, r.body)
	}
}
