package mcpfleet_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/agentsettings"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/dnshost"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpserver"
	"eridian/internal/store"
)

type dnsViews map[string]control.NameserverView

func (v dnsViews) Nameserver(id string) control.NameserverView { return v[id] }

// dnsFixture is the fleet fixture behind the controller's nameserver
// removal guard (card D2) with a hosted domain whose nameserver is ns.
// extra wraps more routes inside the guard (they see the hosted domains).
func dnsFixture(t *testing.T, extra ...func(a *auth.Service, st *store.Store, hosted *dnshost.Service, next http.Handler) http.Handler) (*fixture, apiv1.NodeIdentity) {
	t.Helper()
	views := dnsViews{}
	var nsID string
	var svc *dnshost.Service
	f := newFixtureWrap(t, func(a *auth.Service, st *store.Store, next http.Handler) http.Handler {
		svc = dnshost.New(auth.Static(st), dnshost.Options{Nodes: views, AgentSettings: agentsettings.Read,
			AgentSettingsHistory: agentsettings.ReadHistory,
			Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) {
				return map[string]apiv1.NodeReach{nsID: {Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: nsID,
					Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleDNS, Public: "203.0.113.1:53"}}}}, nil
			}})
		h := next
		for _, x := range extra {
			h = x(a, st, svc, h)
		}
		return svc.Guard(a, h)
	})
	f.cset.SetNameserverCheck(svc.NameserverDomainWarning)
	ns := f.enroll("ns-a")
	nsID = ns.ID
	views[ns.ID] = control.NameserverView{Report: &apiv1.NameserverReport{Features: []string{apiv1.FeatureNameserver}, Listening: true},
		Conn: apiv1.ConnOnline}
	if res, body := f.do("POST", "/api/v1/fleet/actions", apiv1.FleetAction{Schema: apiv1.SchemaFleetAction, Action: apiv1.FleetApprove,
		Nodes: []apiv1.FleetActionTarget{{ID: ns.ID, Revision: ns.Revision, Fingerprint: ns.Fingerprint}}}, ""); res.StatusCode != 200 {
		t.Fatalf("approve: %d %s", res.StatusCode, body)
	}
	if res, body := f.do("PUT", "/api/v1/nodes/"+ns.ID+"/agent-settings", apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings,
		Values: map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`),
			apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"ns1.example.net"`)}}, ""); res.StatusCode != 200 {
		t.Fatalf("nameserver on: %d %s", res.StatusCode, body)
	}
	if _, err := svc.Create(f.ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest,
		Name: "example.com", Backend: apiv1.DNSBackendEridian, NameserverNodeIDs: []string{ns.ID}}); err != nil {
		t.Fatal(err)
	}
	return f, f.node(ns.ID)
}

func applyArgs(args map[string]any, conf string) map[string]any {
	out := map[string]any{"mode": "apply", "confirmation": conf}
	for k, v := range args {
		out[k] = v
	}
	return out
}

func wantAssigned(t *testing.T, what string, e mcpserver.ErrorInfo) {
	t.Helper()
	if e.Code != apiv1.CodeFailedPrecondition || e.Details["reason"] != "nameserver_assigned" || e.Details["domains"] != "example.com" {
		t.Fatalf("%s: want nameserver_assigned, got %+v", what, e)
	}
}

// TestNameserverGuardThroughMCP (card D2 gap 1): MCP fleet and settings
// tools cannot take an assigned nameserver out of service unless the call
// carries confirm_nameserver, which the preview's confirmation binds.
func TestNameserverGuardThroughMCP(t *testing.T) {
	f, ns := dnsFixture(t)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)

	// Settings: switching the nameserver off on the server is refused.
	off := map[string]any{"document": "server", "node_id": ns.ID, "values": map[string]any{apiv1.NodeKeyNameserverEnabled: false}}
	pv := call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_set", off)
	wantAssigned(t, "settings off", callErr(t, cs, "eridian_settings_set", applyArgs(off, pv.Confirmation)))
	off["confirm_nameserver"] = true
	// The earlier confirmation does not cover confirm_nameserver.
	pv2 := call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_set", off)
	if e := callErr(t, cs, "eridian_settings_set", applyArgs(off, pv.Confirmation)); e.Code == apiv1.CodeFailedPrecondition && e.Details["reason"] == "nameserver_assigned" {
		t.Fatalf("stale confirmation reached the controller: %+v", e)
	}
	if done := call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_set", applyArgs(off, pv2.Confirmation)); !done.Applied {
		t.Fatalf("confirmed settings change: %+v", done)
	}
	if e := callErr(t, cs, "eridian_settings_set", map[string]any{"document": "cluster", "values": map[string]any{"x": 1},
		"confirm_nameserver": true}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("confirm_nameserver on the cluster document: %+v", e)
	}

	// Fleet actions: decommission (and drain/revoke) of the server.
	dec := map[string]any{"action": "decommission", "nodes": []any{map[string]any{"id": ns.ID}}}
	fp := call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", dec)
	if fp.Impact.WillChange != 1 || !slices.ContainsFunc(fp.Warnings, func(w string) bool { return strings.Contains(w, "confirm_nameserver") }) {
		t.Fatalf("decommission preview: %+v", fp)
	}
	wantAssigned(t, "decommission", callErr(t, cs, "eridian_fleet_action", applyArgs(dec, fp.Confirmation)))
	if n := f.node(ns.ID); n.Membership != apiv1.MembershipApproved {
		t.Fatalf("refused decommission changed the node: %s", n.Membership)
	}
	if e := callErr(t, cs, "eridian_fleet_action", map[string]any{"action": "hold", "nodes": []any{map[string]any{"id": ns.ID}},
		"confirm_nameserver": true}); e.Code != apiv1.CodeInvalidArgument || e.Field != "confirm_nameserver" {
		t.Fatalf("confirm_nameserver on hold: %+v", e)
	}
	dec["confirm_nameserver"] = true
	fp = call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", dec)
	done := call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", applyArgs(dec, fp.Confirmation))
	if done.Result == nil || done.Result.Succeeded != 1 || f.node(ns.ID).Membership != apiv1.MembershipDecommissioned {
		t.Fatalf("confirmed decommission: %+v", done)
	}
}

// TestNameserverGuardRollbackThroughMCP (D2 gaps follow-up): restoring a
// version that turns the nameserver off on an assigned server is refused
// (nameserver_assigned) unless eridian_settings_rollback carries
// confirm_nameserver, which the preview's confirmation binds.
func TestNameserverGuardRollbackThroughMCP(t *testing.T) {
	f, ns := dnsFixture(t)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	set := func(enabled bool, confirm bool) {
		t.Helper()
		args := map[string]any{"document": "server", "node_id": ns.ID, "values": map[string]any{apiv1.NodeKeyNameserverEnabled: enabled}}
		if confirm {
			args["confirm_nameserver"] = true
		}
		pv := call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_set", args)
		if done := call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_set", applyArgs(args, pv.Confirmation)); !done.Applied {
			t.Fatalf("set enabled=%v: %+v", enabled, done)
		}
	}
	set(false, true) // r2: off (confirmed)
	set(true, false) // r3: on again
	h := call[mcpfleet.SettingsHistoryOutput](t, cs, "eridian_settings_history", map[string]any{"document": "server", "node_id": ns.ID})
	if h.Revision != 3 || len(h.Versions) != 2 || h.Versions[0].Revision != 2 {
		t.Fatalf("history: %+v", h)
	}

	rb := map[string]any{"document": "server", "node_id": ns.ID, "revision": 2}
	pv := call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_rollback", rb)
	wantAssigned(t, "rollback to off", callErr(t, cs, "eridian_settings_rollback", applyArgs(rb, pv.Confirmation)))
	if h := call[mcpfleet.SettingsHistoryOutput](t, cs, "eridian_settings_history", map[string]any{"document": "server", "node_id": ns.ID}); h.Revision != 3 {
		t.Fatalf("refused rollback stored a revision: %d", h.Revision)
	}
	// Revision 0 (nothing set: nameserver off by default) is guarded too.
	rb0 := map[string]any{"document": "server", "node_id": ns.ID, "revision": 0}
	pv0 := call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_rollback", rb0)
	wantAssigned(t, "rollback to r0", callErr(t, cs, "eridian_settings_rollback", applyArgs(rb0, pv0.Confirmation)))

	rb["confirm_nameserver"] = true
	// The earlier confirmation does not cover confirm_nameserver.
	if e := callErr(t, cs, "eridian_settings_rollback", applyArgs(rb, pv.Confirmation)); e.Code == apiv1.CodeFailedPrecondition && e.Details["reason"] == "nameserver_assigned" {
		t.Fatalf("stale confirmation reached the controller: %+v", e)
	}
	pv = call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_rollback", rb)
	if done := call[change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]](t, cs, "eridian_settings_rollback", applyArgs(rb, pv.Confirmation)); !done.Applied {
		t.Fatalf("confirmed rollback: %+v", done)
	}
	if h := call[mcpfleet.SettingsHistoryOutput](t, cs, "eridian_settings_history", map[string]any{"document": "server", "node_id": ns.ID}); h.Revision != 4 {
		t.Fatalf("confirmed rollback revision: %d", h.Revision)
	}
	if e := callErr(t, cs, "eridian_settings_rollback", map[string]any{"document": "cluster", "revision": 0,
		"confirm_nameserver": true}); e.Code != apiv1.CodeInvalidArgument || e.Field != "confirm_nameserver" {
		t.Fatalf("confirm_nameserver on the cluster document: %+v", e)
	}
}

// TestDNSAlertSourceAndGroupPublicName: alerts with source dns can be
// filtered (API and MCP enum, card D2 gap 2), and nameserver.public_name
// is refused on group and cluster default records (gap 3).
func TestDNSAlertSourceAndGroupPublicName(t *testing.T) {
	f, ns := dnsFixture(t)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	if err := f.ops.RaiseAlert(f.ctx, apiv1.Alert{Key: apiv1.AlertDNSNameserverDown + ":" + ns.ID, Source: apiv1.AlertSourceDNS,
		Condition: apiv1.AutomationCondition(apiv1.AlertDNSNameserverDown), Severity: apiv1.AlertWarning,
		Subject: apiv1.Subject{Kind: apiv1.ResourceNode, ID: ns.ID}, Message: "ns-a does not serve example.com"}); err != nil {
		t.Fatal(err)
	}
	res, body := f.do("GET", "/api/v1/alerts?source=dns", nil, "")
	var page apiv1.AlertPage
	if res.StatusCode != 200 || json.Unmarshal(body, &page) != nil || len(page.Items) != 1 || page.Items[0].Source != apiv1.AlertSourceDNS {
		t.Fatalf("GET ?source=dns: %d %s", res.StatusCode, body)
	}
	if res, body := f.do("GET", "/api/v1/alerts?source=heartbeat", nil, ""); res.StatusCode != 200 || strings.Contains(string(body), apiv1.AlertDNSNameserverDown) {
		t.Fatalf("GET ?source=heartbeat: %d %s", res.StatusCode, body)
	}
	if res, _ := f.do("GET", "/api/v1/alerts?source=bogus", nil, ""); res.StatusCode != 400 {
		t.Fatalf("bogus source: %d", res.StatusCode)
	}
	al := call[mcpfleet.AlertListOutput](t, cs, "eridian_alert_list", map[string]any{"source": "dns"})
	if len(al.Items) != 1 || al.Items[0].Condition != apiv1.AutomationCondition(apiv1.AlertDNSNameserverDown) {
		t.Fatalf("eridian_alert_list source=dns: %+v", al)
	}
	tools, err := cs.ListTools(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "eridian_alert_list" {
			continue
		}
		b, _ := json.Marshal(tl.InputSchema)
		var s struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		_ = json.Unmarshal(b, &s)
		if !slices.Equal(s.Properties["source"].Enum, apiv1.AlertSources()) || !slices.Contains(s.Properties["source"].Enum, "dns") {
			t.Fatalf("source enum = %v", s.Properties["source"].Enum)
		}
	}

	// Gap 3: public_name on a group or the cluster default is a field error.
	g := apiv1.Group{Schema: apiv1.SchemaGroup, ID: apiv1.NewID(apiv1.PrefixGroup), Name: "dns"}
	gb, _ := json.Marshal(g)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceGroup, g.ID, gb, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pub := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
		apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"ns1.example.net"`)}}
	for _, path := range []string{"/api/v1/groups/" + g.ID + "/agent-settings", "/api/v1/settings/node"} {
		res, body := f.do("PUT", path, pub, "")
		var e apiv1.ErrorEnvelope
		_ = json.Unmarshal(body, &e)
		if res.StatusCode != 400 || e.Error.Code != apiv1.CodeInvalidArgument || e.Error.Field != "values."+apiv1.NodeKeyNameserverPublicName {
			t.Fatalf("PUT %s: %d %s", path, res.StatusCode, body)
		}
		res, body = f.do("POST", path+"/validate", pub, "")
		if res.StatusCode != 200 || !strings.Contains(string(body), `"valid":false`) || !strings.Contains(string(body), "values.nameserver.public_name") {
			t.Fatalf("validate %s: %d %s", path, res.StatusCode, body)
		}
	}
	// Still accepted on the server's own record (dnsFixture stored it).
	e := callErr(t, cs, "eridian_settings_set", map[string]any{"document": "group", "group_id": g.ID,
		"values": map[string]any{apiv1.NodeKeyNameserverPublicName: "ns2.example.net"}})
	if e.Code != apiv1.CodeInvalidArgument || e.Field != "values."+apiv1.NodeKeyNameserverPublicName {
		t.Fatalf("MCP group public_name: %+v", e)
	}
}
