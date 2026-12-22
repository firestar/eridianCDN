package mcpdelivery_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
	"eridian/internal/store"
)

// addSite stores another site and returns its ID.
func (f *fixture) addSite(name string) string {
	f.t.Helper()
	id := apiv1.NewID(apiv1.PrefixSite)
	b, _ := json.Marshal(apiv1.Site{Schema: apiv1.SchemaSite, ID: id, Name: name})
	must(f.t, f.st.Update(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceSite, id, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	}))
	return id
}

// addLookup stores another lookup node in site.
func (f *fixture) addLookup(name, site string) string {
	f.t.Helper()
	id := apiv1.NewID(apiv1.PrefixNode)
	b, _ := json.Marshal(apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: id, Name: name, Hostname: name,
		Fingerprint: "sha256:" + strings.Repeat("0a", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleLookup}, SiteID: site, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryHeld, Version: "test"})
	must(f.t, f.st.Update(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceNode, id, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	}))
	return id
}

// zone creates a site zone and returns it.
func (f *fixture) zone(ed *mcpc) apiv1.ZoneRoute {
	f.t.Helper()
	var created change
	ed.call("eridian_zone_save", map[string]any{"service_id": f.newService(ed), "site_id": f.site, "hostname": "sfo.cdn.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk)}, &created)
	var z apiv1.ZoneRoute
	must(f.t, json.Unmarshal(created.Result, &z))
	return z
}

func changed(t *testing.T, ch change) map[string]mcpdelivery.FieldChange {
	t.Helper()
	var pv struct {
		Changes []mcpdelivery.FieldChange `json:"changes"`
	}
	must(t, json.Unmarshal(ch.Preview, &pv))
	out := map[string]mcpdelivery.FieldChange{}
	for _, c := range pv.Changes {
		if _, dup := out[c.Field]; dup {
			t.Errorf("field %s listed twice", c.Field)
		}
		out[c.Field] = c
	}
	return out
}

// TestZoneSiteMove: a site change is in the change list the user approves,
// with a warning, and a site-only edit is a change.
func TestZoneSiteMove(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	z := f.zone(ed)
	lax := f.addSite("lax")
	args := map[string]any{"zone_id": z.ID, "site_id": lax}
	c := changed(t, ed.preview("eridian_zone_save", args))
	if len(c) != 1 || c["site_id"].From != f.site || c["site_id"].To != lax {
		t.Fatalf("site-only change list = %+v", c)
	}
	lk := f.addLookup("lax-lookup-01", lax)
	args["lookup_node_ids"] = ids(lk)
	pv := ed.preview("eridian_zone_save", args)
	if c := changed(t, pv); len(c) != 2 || c["site_id"].To != lax {
		t.Fatalf("move change list = %+v", c)
	}
	if !strings.Contains(strings.Join(pv.Impact.Summary, "\n"), "site_id: "+f.site+" -> "+lax) ||
		!strings.Contains(strings.Join(pv.Impact.Warnings, "\n"), "edges of site "+lax) {
		t.Fatalf("move impact = %+v", pv.Impact)
	}
	ed.confirm("eridian_zone_save", args, pv, &z)
	if z.SiteID != lax {
		t.Fatalf("moved zone = %s", jsonOf(z))
	}
}

// TestProvisionPreviewApproval: the preview says who approves the nodes.
func TestProvisionPreviewApproval(t *testing.T) {
	f := newFixture(t)
	var acc apiv1.CloudAccount
	f.owner.ok("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudFake,
		Name: "Sandbox", CredentialRef: "fake-main"}, nil, &acc)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	pa := map[string]any{"account_id": acc.ID, "region": "us-west-1", "image": "ubuntu-24.04", "size": "small", "network": "edge-net",
		"disk_gib": 64, "quantity": 1}
	const waits = "until an operator approves"
	if s := strings.Join(ed.preview("eridian_cloud_provision", pa).Impact.Summary, "\n"); !strings.Contains(s, waits) {
		t.Errorf("manual approval summary: %s", s)
	}
	s := strings.Join(ed.preview("eridian_cloud_provision", with(pa, "approval", "auto")).Impact.Summary, "\n")
	if strings.Contains(s, waits) || !strings.Contains(s, "approves each node automatically") || !strings.Contains(s, "delivery held") {
		t.Errorf("auto approval summary: %s", s)
	}
}

// TestDeliveryConfirmSpellings: delivery tools take the fleet spelling
// (mode, confirmation) too; mode preview never applies, mode apply never
// skips a needed confirmation, contradictions are refused.
func TestDeliveryConfirmSpellings(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	svc := f.newService(ed)
	create := map[string]any{"service_id": svc, "site_id": f.site, "hostname": "sfo.cdn.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk)}
	// A change that applies directly: mode preview only shows it.
	var ch change
	ed.call("eridian_zone_save", with(create, "mode", "preview"), &ch)
	if ch.Applied || ch.Result != nil {
		t.Fatalf("mode preview applied: %+v", ch)
	}
	var list struct{ Items []apiv1.ZoneRoute }
	ed.call("eridian_zones", nil, &list)
	if len(list.Items) != 0 {
		t.Fatalf("mode preview created %s", jsonOf(list))
	}
	ed.call("eridian_zone_save", with(create, "mode", "apply"), &ch)
	var z apiv1.ZoneRoute
	must(t, json.Unmarshal(ch.Result, &z))

	del := map[string]any{"zone_id": z.ID}
	reason(t, ed.fail("eridian_zone_delete", with(del, "mode", "apply")), apiv1.CodeFailedPrecondition, "confirmation_required")
	pv := ed.preview("eridian_zone_delete", with(del, "mode", "preview"))
	code := pv.Confirmation.Code
	for _, bad := range []map[string]any{
		with(with(del, "mode", "preview"), "confirm", code),
		with(with(del, "mode", "preview"), "confirmation", code),
		with(with(del, "confirm", code), "confirmation", code+"x"),
	} {
		reason(t, ed.fail("eridian_zone_delete", bad), apiv1.CodeInvalidArgument, "")
	}
	if e := ed.fail("eridian_zone_delete", with(with(del, "mode", "apply"), "confirmation", "mcf1.bogus")); e.Details["reason"] != "confirmation_invalid" {
		t.Fatalf("bogus code: %+v", e)
	}
	ed.call("eridian_zone_delete", with(with(del, "mode", "apply"), "confirmation", code), &ch)
	if !ch.Applied {
		t.Fatalf("fleet spelling did not apply: %+v", ch)
	}
}

// TestNoConsoleDetours: texts name the tool and grant instead of sending
// agents to the console for what a tool does.
func TestNoConsoleDetours(t *testing.T) {
	f := newFixture(t)
	for _, d := range f.reg.ToolDocs() {
		if d.Name == "eridian_origin_credentials" &&
			(strings.Contains(d.Description, "in the console") || !strings.Contains(d.Description, "eridian_credential_change") ||
				!strings.Contains(d.Description, "credentials.secret_write")) {
			t.Errorf("origin credentials text: %s", d.Description)
		}
	}
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	if s := ed.cs.InitializeResult().Instructions; strings.Contains(s, "console only") || !strings.Contains(s, "eridian_credential_change") ||
		!strings.Contains(s, "eridian_cloud_account_connect") || !strings.Contains(s, "credentials.secret_write") {
		t.Errorf("instructions: %s", s)
	}
}

// TestCloudAccountConnect: previewed first, checked by the controller,
// errors name auth_ref, no secret passes; cloud settings and service rates
// are readable without a write permission.
func TestCloudAccountConnect(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	reader := f.connect(f.issue(f.owner, ownerPassword))
	if has(reader.tools(), "eridian_cloud_account_connect") {
		t.Error("reader lists eridian_cloud_account_connect")
	}
	args := map[string]any{"provider": "fake", "name": "Sandbox", "auth_ref": "fake-main"}
	pv := ed.preview("eridian_cloud_account_connect", args)
	var ov mcpdelivery.CloudOverview
	reader.call("eridian_cloud_accounts", nil, &ov)
	if len(ov.Accounts) != 0 {
		t.Fatal("the preview connected an account")
	}
	if ov.Settings == nil || ov.Settings.CatalogTTLSeconds == 0 {
		t.Fatalf("cloud settings for a reader: %+v", ov.Settings)
	}
	if strings.Contains(ov.Note, "never pass through MCP") || !strings.Contains(ov.Note, "eridian_cloud_account_connect") {
		t.Errorf("note: %s", ov.Note)
	}
	reason(t, ed.fail("eridian_cloud_account_connect", with(with(args, "name", "Other"), "confirm", pv.Confirmation.Code)),
		apiv1.CodeFailedPrecondition, "impact_changed")
	var a apiv1.CloudAccount
	ed.confirm("eridian_cloud_account_connect", args, pv, &a)
	if a.Status != apiv1.CloudConnected || a.CredentialRef != "fake-main" {
		t.Fatalf("connected = %s", jsonOf(a))
	}
	if e := ed.fail("eridian_cloud_account_connect", args); e.Code != apiv1.CodeAlreadyExists || e.Field != "name" {
		t.Fatalf("duplicate: %+v", e)
	}
	missing := map[string]any{"provider": "fake", "name": "Third", "auth_ref": "nope"}
	if e := ed.fail("eridian_cloud_account_connect", with(missing, "confirm", ed.preview("eridian_cloud_account_connect", missing).Confirmation.Code)); e.Code != apiv1.CodeNotFound ||
		e.Field != "auth_ref" {
		t.Fatalf("unknown credential: %+v", e)
	}
	if e := ed.fail("eridian_cloud_account_connect", map[string]any{"provider": "fake", "name": "x", "auth_ref": "NOT VALID"}); e.Field != "auth_ref" {
		t.Fatalf("bad reference: %+v", e)
	}
	svc := f.newService(ed)
	var sl mcpdelivery.ServiceListOutput
	reader.call("eridian_delivery_services", map[string]any{"limit": 5}, &sl)
	if len(sl.Items) != 1 || sl.Items[0].ID != svc || sl.Rates == nil {
		t.Fatalf("service list = %s", jsonOf(sl))
	}
}
