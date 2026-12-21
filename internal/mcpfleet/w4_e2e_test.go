package mcpfleet_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpserver"
)

// previewApply previews a write tool, checks nothing was applied, then
// applies the same arguments with the confirmation.
func previewApply[T any](t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) T {
	t.Helper()
	pv := call[map[string]any](t, cs, tool, args)
	conf, _ := pv["confirmation"].(string)
	if pv["applied"] == true || conf == "" {
		t.Fatalf("%s preview: %+v", tool, pv)
	}
	a := map[string]any{"mode": "apply", "confirmation": conf}
	for k, v := range args {
		a[k] = v
	}
	return call[T](t, cs, tool, a)
}

// TestSitesGroupsTool (card W4): sites and groups through the generic
// read/change tools; updates are partial (unspecified fields kept, null
// clears) and eridian_site_exposure keeps working.
func TestSitesGroupsTool(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)

	cr := previewApply[resChange](t, ed, "eridian_site_change", map[string]any{"action": "create",
		"fields": map[string]any{"name": "SFO", "description": "San Francisco", "city": "SF", "latitude": 37.6, "longitude": -122.4}})
	id, _ := (*cr.Result)["id"].(string)
	if !strings.HasPrefix(id, apiv1.PrefixSite+"_") || (*cr.Result)["location_source"] != "override" {
		t.Fatalf("create site %+v", cr.Result)
	}
	pv := call[resChange](t, ed, "eridian_site_change", map[string]any{"action": "update", "id": id, "fields": map[string]any{"name": "SFO-2"}})
	if pv.Impact.Proposed["description"] != "San Francisco" || pv.Impact.Proposed["city"] != "SF" || pv.Impact.Proposed["name"] != "SFO-2" {
		t.Fatalf("partial update preview %+v", pv.Impact.Proposed)
	}
	up := previewApply[resChange](t, ed, "eridian_site_change", map[string]any{"action": "update", "id": id, "fields": map[string]any{"name": "SFO-2"}})
	if r := *up.Result; r["name"] != "SFO-2" || r["description"] != "San Francisco" || r["latitude"] != 37.6 || r["revision"] != float64(2) {
		t.Fatalf("partial update %+v", r)
	}
	// Exposure through the dedicated tool, then a rename keeps it.
	previewApply[map[string]any](t, ed, "eridian_site_exposure", map[string]any{"site_id": id, "exposure": "internal"})
	up = previewApply[resChange](t, ed, "eridian_site_change", map[string]any{"action": "update", "id": id,
		"fields": map[string]any{"name": "SFO-3", "description": nil}})
	if r := *up.Result; r["exposure"] != "internal" || r["description"] != nil || r["name"] != "SFO-3" {
		t.Fatalf("update keeping exposure, clearing description %+v", r)
	}
	if l := call[mcpfleet.ResourceReadOutput](t, ed, "eridian_sites", map[string]any{}); len(l.Items) != 1 || l.Items[0]["name"] != "SFO-3" {
		t.Fatalf("sites %+v", l)
	}
	// Deleting is refused while a node is in the site.
	n := f.enroll("site-node")
	previewApply[map[string]any](t, ed, "eridian_fleet_action", map[string]any{"action": "set_site", "site_id": id,
		"nodes": []any{map[string]any{"id": n.ID}}})
	if f.node(n.ID).SiteID != id {
		t.Fatal("set_site not applied")
	}
	dp := call[resChange](t, ed, "eridian_site_change", map[string]any{"action": "delete", "id": id})
	if !dp.Disruptive {
		t.Fatalf("delete preview %+v", dp)
	}
	if e := callErr(t, ed, "eridian_site_change", map[string]any{"action": "delete", "id": id, "mode": "apply", "confirmation": dp.Confirmation}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("delete used site %+v", e)
	}

	// Groups.
	gc := previewApply[resChange](t, ed, "eridian_group_change", map[string]any{"action": "create", "fields": map[string]any{"name": "edge-eu", "description": "EU"}})
	gid, _ := (*gc.Result)["id"].(string)
	gu := previewApply[resChange](t, ed, "eridian_group_change", map[string]any{"action": "update", "id": gid, "fields": map[string]any{"name": "edge-eu-2"}})
	if r := *gu.Result; r["name"] != "edge-eu-2" || r["description"] != "EU" {
		t.Fatalf("group update %+v", r)
	}
	if g := call[mcpfleet.ResourceReadOutput](t, ed, "eridian_groups", map[string]any{"id": gid}); g.Item["name"] != "edge-eu-2" {
		t.Fatalf("group get %+v", g)
	}
	previewApply[resChange](t, ed, "eridian_group_change", map[string]any{"action": "delete", "id": gid})
	if e := callErr(t, ed, "eridian_groups", map[string]any{"id": gid}); e.Code != apiv1.CodeNotFound {
		t.Fatalf("deleted group %+v", e)
	}
}

type renameChange = change[mcpfleet.NodeRenameImpact, apiv1.NodeIdentity]

// TestNodeRenameTool (card W4): preview shows the edge label move; apply
// is conditional on the previewed revision; duplicates are refused.
func TestNodeRenameTool(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	n1, n2 := f.enroll("edge-01"), f.enroll("edge-02")

	args := map[string]any{"node_id": n1.ID, "name": "sfo-edge-1"}
	pv := call[renameChange](t, ed, "eridian_node_rename", args)
	if pv.Applied || pv.Disruptive || !pv.Impact.Edge || pv.Impact.EdgeLabelFrom != "edge-01" || pv.Impact.EdgeLabelTo != "sfo-edge-1" {
		t.Fatalf("rename preview %+v", pv)
	}
	if e := callErr(t, ed, "eridian_node_rename", map[string]any{"node_id": n1.ID, "name": "sfo-edge-1", "mode": "apply"}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("apply without confirmation %+v", e)
	}
	r := previewApply[renameChange](t, ed, "eridian_node_rename", args)
	if !r.Applied || r.Result.Name != "sfo-edge-1" || f.node(n1.ID).Name != "sfo-edge-1" {
		t.Fatalf("rename %+v", r)
	}
	// Another server's name (any case) is refused by the controller.
	if e := callErr(t, ed, "eridian_node_rename", map[string]any{"node_id": n1.ID, "name": "EDGE-02", "mode": "apply",
		"confirmation": call[renameChange](t, ed, "eridian_node_rename", map[string]any{"node_id": n1.ID, "name": "EDGE-02"}).Confirmation}); e.Code != apiv1.CodeAlreadyExists {
		t.Fatalf("duplicate %+v", e)
	}
	// A change between preview and apply is caught.
	stale := call[renameChange](t, ed, "eridian_node_rename", map[string]any{"node_id": n2.ID, "name": "lax-edge-1"})
	// Without If-Match the controller refuses the write.
	if res, body := f.do("PUT", "/api/v1/nodes/"+n2.ID+"/name", apiv1.NodeRename{Schema: apiv1.SchemaNodeRename, Name: "other"}, ""); res.StatusCode != 422 {
		t.Fatalf("rename without If-Match: %d %s", res.StatusCode, body)
	}
	previewApply[renameChange](t, ed, "eridian_node_rename", map[string]any{"node_id": n2.ID, "name": "other"})
	if e := callErr(t, ed, "eridian_node_rename", map[string]any{"node_id": n2.ID, "name": "lax-edge-1", "mode": "apply",
		"confirmation": stale.Confirmation}); e.Code != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale rename %+v", e)
	}
}

// TestInvitationTools (card W4): create returns the token once, lists
// never show it, the token enrolls, revoke stops an unused one and a used
// one is refused.
func TestInvitationTools(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	used := f.enroll("used-node")

	args := map[string]any{"action": "create", "label": "sfo-edge-03", "expires_in_seconds": 7200}
	_, praw := callRaw(t, ed, "eridian_invitation_change", args)
	pv := call[change[mcpfleet.InvitationImpact, apiv1.Invitation]](t, ed, "eridian_invitation_change", args)
	if pv.Impact.ExpiresInSeconds != 7200 || strings.Contains(praw, `"token"`) {
		t.Fatalf("create preview %s", praw)
	}
	cr := previewApply[change[mcpfleet.InvitationImpact, apiv1.Invitation]](t, ed, "eridian_invitation_change", args)
	tok := cr.Result.Token
	if !cr.Applied || tok == "" || cr.Result.State != apiv1.InvitationActive || cr.Result.Label != "sfo-edge-03" {
		t.Fatalf("create %+v", cr)
	}
	_, lraw := callRaw(t, ed, "eridian_invitations", map[string]any{})
	if strings.Contains(lraw, tok) || !strings.Contains(lraw, cr.Result.ID) {
		t.Fatalf("list leaks the token or lacks the invitation: %s", lraw)
	}
	if e := callErr(t, ed, "eridian_invitation_change", map[string]any{"action": "create", "expires_in_seconds": 10}); e.Field != "expires_in_seconds" {
		t.Fatalf("short ttl %+v", e)
	}

	// Revoke: the token stops working.
	rv := previewApply[change[mcpfleet.InvitationImpact, apiv1.Invitation]](t, ed, "eridian_invitation_change",
		map[string]any{"action": "revoke", "invitation_id": cr.Result.ID})
	if rv.Result.State != apiv1.InvitationRevoked || rv.Result.Token != "" {
		t.Fatalf("revoke %+v", rv)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if _, _, err := f.en.Enroll(f.ctx, key.Public(), apiv1.EnrollRequest{Schema: apiv1.SchemaEnrollRequest, Token: tok, Hostname: "late",
		Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "1.0.0"}, "127.0.0.1"); err == nil {
		t.Fatal("revoked token enrolled")
	}
	// A used invitation is refused in the preview.
	l := call[mcpserver.Page[apiv1.Invitation]](t, ed, "eridian_invitations", map[string]any{})
	var usedID string
	for _, inv := range l.Items {
		if inv.NodeID == used.ID {
			usedID = inv.ID
		}
	}
	if e := callErr(t, ed, "eridian_invitation_change", map[string]any{"action": "revoke", "invitation_id": usedID}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("revoke used %+v (%s)", e, usedID)
	}
}

type shareChange = change[mcpfleet.ShareChangeImpact, mcpfleet.ShareChangeResult]

// TestShareLifecycleTools (card W4): create, batch assign (create,
// replace, remove), restore/resolve actions, delete.
func TestShareLifecycleTools(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}
	n1, n2 := f.enroll("sh-01"), f.enroll("sh-02")
	for _, n := range []apiv1.NodeIdentity{n1, n2} {
		if _, err := f.en.Approve(f.ctx, owner, n.ID, n.Revision, n.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	cr := previewApply[shareChange](t, ed, "eridian_share_change", map[string]any{"action": "create", "name": "media", "description": "Video"})
	if cr.Result.Share == nil || cr.Result.Share.Name != "media" || cr.Result.Share.Policy.Retention.Versions != 10 {
		t.Fatalf("create %+v", cr.Result)
	}
	sid := cr.Result.Share.ID

	assign := map[string]any{"action": "assign", "share_id": sid, "assign": []any{
		map[string]any{"node_id": n1.ID, "role": "read_write", "path": "/srv/a"},
		map[string]any{"node_id": n2.ID, "role": "receive_only", "path": "/srv/a"}}}
	pv := call[shareChange](t, ed, "eridian_share_change", assign)
	if pv.Disruptive || len(pv.Impact.Changes) != 2 || pv.Impact.Changes[0].Change != "create" {
		t.Fatalf("assign preview %+v", pv)
	}
	ar := previewApply[shareChange](t, ed, "eridian_share_change", assign)
	if ar.Result.Assignment == nil || len(ar.Result.Assignment.Members) != 2 {
		t.Fatalf("assign %+v", ar.Result)
	}

	// Actions: a receiving member restores a version; a sender cannot.
	if l := call[mcpfleet.ShareActionsOutput](t, ed, "eridian_share_actions", map[string]any{"share_id": sid}); len(l.Items) != 0 {
		t.Fatalf("actions %+v", l)
	}
	restore := map[string]any{"share_id": sid, "node_id": n2.ID, "kind": "restore", "path": "docs/a.txt", "version_id": "v1"}
	ap := call[change[mcpfleet.ShareActionImpact, apiv1.ShareActionRecord]](t, ed, "eridian_share_action", restore)
	if !ap.Disruptive || ap.Impact.Member.NodeID != n2.ID {
		t.Fatalf("action preview %+v", ap)
	}
	act := previewApply[change[mcpfleet.ShareActionImpact, apiv1.ShareActionRecord]](t, ed, "eridian_share_action", restore)
	if act.Result.State != apiv1.ActionPending || act.Result.Action.Kind != apiv1.ActionRestore {
		t.Fatalf("action %+v", act.Result)
	}
	if one := call[mcpfleet.ShareActionsOutput](t, ed, "eridian_share_actions", map[string]any{"share_id": sid, "action_id": act.Result.Action.ID}); one.Action == nil ||
		one.Action.NodeID != n2.ID {
		t.Fatalf("action get %+v", one)
	}
	if l := call[mcpfleet.ShareActionsOutput](t, ed, "eridian_share_actions", map[string]any{"share_id": sid}); len(l.Items) != 1 {
		t.Fatalf("actions after %+v", l)
	}
	resolve := map[string]any{"share_id": sid, "node_id": n1.ID, "kind": "resolve", "path": "docs/a.txt", "conflict_id": "0f3a9c1d2e4b5a6c",
		"resolution": "keep_copy"}
	// read_write members receive too: the request is accepted.
	previewApply[change[mcpfleet.ShareActionImpact, apiv1.ShareActionRecord]](t, ed, "eridian_share_action", resolve)

	// Replace one membership and remove the other: disruptive.
	re := map[string]any{"action": "assign", "share_id": sid, "assign": []any{map[string]any{"node_id": n2.ID, "role": "receive_only", "path": "/srv/b"}},
		"remove": []any{n1.ID}}
	rp := call[shareChange](t, ed, "eridian_share_change", re)
	if !rp.Disruptive || rp.Impact.Changes[0].Change != "replace" || rp.Impact.Changes[1].Change != "remove" {
		t.Fatalf("replace preview %+v", rp)
	}
	if e := callErr(t, ed, "eridian_share_change", map[string]any{"action": "assign", "share_id": sid, "assign": re["assign"], "remove": re["remove"],
		"mode": "apply"}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("disruptive assign without confirmation %+v", e)
	}
	rr := previewApply[shareChange](t, ed, "eridian_share_change", re)
	if len(rr.Result.Assignment.Removed) != 1 || rr.Result.Assignment.Removed[0] != n1.ID {
		t.Fatalf("replace %+v", rr.Result.Assignment)
	}

	// Delete: refused while a member remains, then done.
	dp := call[shareChange](t, ed, "eridian_share_change", map[string]any{"action": "delete", "share_id": sid})
	if !dp.Disruptive || dp.Impact.Members != 1 || len(dp.Warnings) == 0 {
		t.Fatalf("delete preview %+v", dp)
	}
	if e := callErr(t, ed, "eridian_share_change", map[string]any{"action": "delete", "share_id": sid, "mode": "apply", "confirmation": dp.Confirmation}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("delete with member %+v", e)
	}
	previewApply[shareChange](t, ed, "eridian_share_change", map[string]any{"action": "assign", "share_id": sid, "remove": []any{n2.ID}})
	if d := previewApply[shareChange](t, ed, "eridian_share_change", map[string]any{"action": "delete", "share_id": sid}); !d.Result.Deleted {
		t.Fatalf("delete %+v", d)
	}
	if e := callErr(t, ed, "eridian_share_change", map[string]any{"action": "create"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("create without name %+v", e)
	}
}

// TestInboxTestEmailAndLiveTelemetry (card W4): notifications, the SMTP
// test (refused without SMTP) and the live telemetry scopes.
func TestInboxTestEmailAndLiveTelemetry(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	if in := call[mcpfleet.NotificationListOutput](t, ed, "eridian_notifications", map[string]any{"unread": true}); in.Items == nil || in.Unread != 0 {
		t.Fatalf("inbox %+v", in)
	}
	if r := call[mcpfleet.NotificationReadOutput](t, ed, "eridian_notifications_mark_read", map[string]any{"all": true}); !r.All {
		t.Fatalf("mark read %+v", r)
	}
	if e := callErr(t, ed, "eridian_notifications_mark_read", map[string]any{}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("mark read nothing %+v", e)
	}
	if e := callErr(t, ed, "eridian_ops_test_email", map[string]any{}); e.Code != apiv1.CodeFailedPrecondition || !strings.Contains(e.Message, "email") {
		t.Fatalf("test email without SMTP %+v", e)
	}
	if o := call[mcpfleet.TelemetryOutput](t, ed, "eridian_telemetry", map[string]any{"scope": "services"}); o.ServiceRates == nil || o.ServiceRates.Items == nil {
		t.Fatalf("services %+v", o)
	}
	if o := call[mcpfleet.TelemetryOutput](t, ed, "eridian_telemetry", map[string]any{"scope": "shares"}); o.ShareRates == nil {
		t.Fatalf("shares %+v", o)
	}
	if o := call[mcpfleet.TelemetryOutput](t, ed, "eridian_telemetry", map[string]any{"scope": "events", "limit": 5}); o.Events == nil || o.Events.Items == nil {
		t.Fatalf("events %+v", o)
	}
	if e := callErr(t, ed, "eridian_telemetry", map[string]any{"scope": "services", "node_id": apiv1.NewID(apiv1.PrefixNode)}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("services with node %+v", e)
	}
	if e := callErr(t, ed, "eridian_telemetry", map[string]any{"scope": "fleet", "limit": 5}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("fleet with limit %+v", e)
	}
}
