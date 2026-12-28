package mcpfleet_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/dnshost"
	"eridian/internal/mcpfleet"
	"eridian/internal/store"
)

// TestNameserverDomainThroughMCP (contract v50): changing or rolling back
// dns.nameserver_domain so that a nameserver is renamed needs
// confirm_nameserver, bound into the confirmation, and dns.edit.
func TestNameserverDomainThroughMCP(t *testing.T) {
	var hosted *dnshost.Service
	f, ns := dnsFixture(t, func(_ *auth.Service, _ *store.Store, h *dnshost.Service, next http.Handler) http.Handler {
		hosted = h
		return next
	})
	cs := f.connect(f.issue("dns editor", "cluster.read", "cluster.edit", "dns.read", "dns.edit").Token)
	plain := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	type result = change[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]
	domain := func(name string) string {
		t.Helper()
		d, err := hosted.Create(f.ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest,
			Name: name, Backend: apiv1.DNSBackendEridian})
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	d1, d2 := domain("example.org"), domain("example.dev")
	const setTool, backTool = "eridian_settings_set", "eridian_settings_rollback"
	set := func(id string) map[string]any {
		return map[string]any{"values": map[string]any{apiv1.SettingDNSNameserverDomain: id}}
	}
	apply := func(tool string, args map[string]any) result {
		t.Helper()
		pv := call[result](t, cs, tool, args)
		done := call[result](t, cs, tool, applyArgs(args, pv.Confirmation))
		if !done.Applied {
			t.Fatalf("%s %v: %+v", tool, args, done)
		}
		if err := hosted.Refresh(f.ctx); err != nil {
			t.Fatal(err)
		}
		return pv
	}
	hint := func(r result) bool {
		return slices.ContainsFunc(r.Warnings, func(w string) bool { return strings.Contains(w, "confirm_nameserver") })
	}
	refused := func(what, tool string, args map[string]any, conf string) {
		t.Helper()
		e := callErr(t, cs, tool, applyArgs(args, conf))
		if e.Code != apiv1.CodeFailedPrecondition || e.Details["reason"] != "nameserver_renamed" || e.Details["domains_without_nameservers"] == "" && what == "off" ||
			!strings.Contains(e.Details["servers"], ns.ID) {
			t.Fatalf("%s: %+v", what, e)
		}
	}

	// The typed name goes; the first domain renames nobody.
	apply(setTool, map[string]any{"document": "server", "node_id": ns.ID, "values": map[string]any{apiv1.NodeKeyNameserverPublicName: nil}})
	first := set(d1)
	pv := call[result](t, plain, setTool, first)
	if e := callErr(t, plain, setTool, applyArgs(first, pv.Confirmation)); e.Code != apiv1.CodePermissionDenied || e.Details["permission"] != "dns.edit" {
		t.Fatalf("without dns.edit: %+v", e)
	}
	if hint(apply(setTool, first)) {
		t.Fatal("the first domain asks for confirm_nameserver")
	}

	for what, id := range map[string]string{"another domain": d2, "off": ""} {
		args := set(id)
		pv := call[result](t, cs, setTool, args)
		if !hint(pv) {
			t.Fatalf("%s: no hint in %v", what, pv.Warnings)
		}
		refused(what, setTool, args, pv.Confirmation)
	}
	// The confirmation without the flag does not cover the flag.
	args := set(d2)
	pv = call[result](t, cs, setTool, args)
	args["confirm_nameserver"] = true
	if e := callErr(t, cs, setTool, applyArgs(args, pv.Confirmation)); e.Details["reason"] == "nameserver_renamed" {
		t.Fatalf("a stale confirmation reached the controller: %+v", e)
	}
	if hint(apply(setTool, args)) {
		t.Fatal("a confirmed change is still hinted")
	}

	back := map[string]any{"document": "cluster", "revision": 1}
	pv = call[result](t, cs, backTool, back)
	if !hint(pv) {
		t.Fatalf("rollback: no hint in %v", pv.Warnings)
	}
	refused("rollback", backTool, back, pv.Confirmation)
	back["confirm_nameserver"] = true
	if e := callErr(t, cs, backTool, applyArgs(back, pv.Confirmation)); e.Details["reason"] == "nameserver_renamed" {
		t.Fatalf("a stale confirmation reached the controller: %+v", e)
	}
	apply(backTool, back)
	if got := call[mcpfleet.SettingsGetOutput](t, cs, "eridian_settings_get", map[string]any{}); got.Values[apiv1.SettingDNSNameserverDomain] != d1 || got.Revision != 3 {
		t.Fatalf("after the rollback: r%d %v", got.Revision, got.Values)
	}

	// Elsewhere the flag confirms nothing.
	if e := callErr(t, cs, setTool, map[string]any{"values": map[string]any{apiv1.SettingShareUploadMaxBytes: 2000000}, "confirm_nameserver": true}); e.Code != apiv1.CodeInvalidArgument || e.Field != "confirm_nameserver" {
		t.Fatalf("confirm_nameserver on another key: %+v", e)
	}
}
