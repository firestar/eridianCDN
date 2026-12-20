package mcpfleet_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
)

type settingsChange = mcpfleet.ChangeResult[mcpfleet.SettingsImpact, mcpfleet.SettingsGetOutput]

// TestSettingsTools: get lists the catalog and effective values;
// validate reports errors without storing; set previews (nothing
// changes), refuses apply without the confirmation, applies with it, and
// refuses a stale confirmation after a concurrent change; null resets;
// history lists the versions and rollback restores one.
func TestSettingsTools(t *testing.T) {
	f := newFixture(t)
	editor := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)

	g := call[mcpfleet.SettingsGetOutput](t, editor, "eridian_settings_get", map[string]any{})
	if g.Document != "cluster" || g.Revision != 0 || len(g.Keys) == 0 || len(g.Effective) == 0 || g.Effective[0].Source != apiv1.SettingSourceDefault {
		t.Fatalf("get %+v", g)
	}
	bad := call[mcpfleet.SettingsImpact](t, editor, "eridian_settings_validate",
		map[string]any{"values": map[string]any{"origins.allow_networks": []string{"nope"}}})
	if bad.Valid || len(bad.Errors) != 1 {
		t.Fatalf("validate %+v", bad)
	}
	args := map[string]any{"values": map[string]any{"origins.allow_networks": []string{"10.20.0.0/16"}}, "note": "lab"}
	pv := call[settingsChange](t, editor, "eridian_settings_set", args)
	if pv.Applied || pv.Confirmation == "" || !pv.RequiresConfirmation || len(pv.Impact.Changes) != 1 {
		t.Fatalf("preview %+v", pv)
	}
	if g := call[mcpfleet.SettingsGetOutput](t, editor, "eridian_settings_get", map[string]any{}); g.Revision != 0 {
		t.Fatal("preview stored something")
	}
	apply := map[string]any{"values": args["values"], "note": "lab", "mode": "apply"}
	if e := callErr(t, editor, "eridian_settings_set", apply); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("apply without confirmation: %+v", e)
	}
	apply["confirmation"] = pv.Confirmation
	ap := call[settingsChange](t, editor, "eridian_settings_set", apply)
	if !ap.Applied || ap.Result == nil || ap.Result.Revision != 1 {
		t.Fatalf("apply %+v", ap)
	}
	if b, _ := json.Marshal(ap.Result.Values["origins.allow_networks"]); string(b) != `["10.20.0.0/16"]` {
		t.Fatalf("applied value %s", b)
	}
	// A preview made at r1 is refused once r2 exists.
	reset := map[string]any{"values": map[string]any{"origins.allow_networks": nil}}
	pv2 := call[settingsChange](t, editor, "eridian_settings_set", reset)
	other := map[string]any{"values": map[string]any{"origins.allow_networks": []string{"10.30.0.0/16"}}}
	pv3 := call[settingsChange](t, editor, "eridian_settings_set", other)
	other["mode"], other["confirmation"] = "apply", pv3.Confirmation
	call[settingsChange](t, editor, "eridian_settings_set", other)
	reset["mode"], reset["confirmation"] = "apply", pv2.Confirmation
	if e := callErr(t, editor, "eridian_settings_set", reset); e.Code != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale preview: %+v", e)
	}
	// Fresh preview of the reset applies: the key returns to its default.
	delete(reset, "mode")
	delete(reset, "confirmation")
	pv4 := call[settingsChange](t, editor, "eridian_settings_set", reset)
	reset["mode"], reset["confirmation"] = "apply", pv4.Confirmation
	ar := call[settingsChange](t, editor, "eridian_settings_set", reset)
	if ar.Result == nil || ar.Result.Revision != 3 || len(ar.Result.Values) != 0 {
		t.Fatalf("reset %+v", ar.Result)
	}
	// History lists r1 and r2; rolling back to r1 restores its value.
	h := call[mcpfleet.SettingsHistoryOutput](t, editor, "eridian_settings_history", map[string]any{})
	if h.Revision != 3 || len(h.Versions) < 2 {
		t.Fatalf("history %+v", h)
	}
	rb := map[string]any{"revision": 1, "note": "back to lab"}
	rp := call[settingsChange](t, editor, "eridian_settings_rollback", rb)
	if rp.Applied || rp.Confirmation == "" || len(rp.Impact.Changes) != 1 {
		t.Fatalf("rollback preview %+v", rp)
	}
	rb["mode"], rb["confirmation"] = "apply", rp.Confirmation
	ra := call[settingsChange](t, editor, "eridian_settings_rollback", rb)
	if b, _ := json.Marshal(ra.Result.Values["origins.allow_networks"]); !ra.Applied || ra.Result.Revision != 4 || string(b) != `["10.20.0.0/16"]` {
		t.Fatalf("rollback %+v %s", ra.Result, b)
	}
	if e := callErr(t, editor, "eridian_settings_rollback", map[string]any{"revision": 99}); e.Code != apiv1.CodeNotFound {
		t.Fatalf("unknown revision: %+v", e)
	}
	if e := callErr(t, editor, "eridian_settings_rollback", map[string]any{"document": "ops", "revision": 1}); e.Code != apiv1.CodeNotFound {
		t.Fatalf("ops rollback before any write: %+v", e)
	}
	// Trust keys need a password: MCP clients are refused by the controller.
	tk := map[string]any{"values": map[string]any{"remote.trusted_keys": []string{"ed25519:" + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}}
	if tp := call[settingsChange](t, editor, "eridian_settings_set", tk); tp.Confirmation != "" {
		tk["mode"], tk["confirmation"] = "apply", tp.Confirmation
		if e := callErr(t, editor, "eridian_settings_set", tk); e.Code != apiv1.CodeFailedPrecondition {
			t.Fatalf("reauth key over MCP: %+v", e)
		}
	}
}

// TestSettingsDocuments: transport, ops, node defaults, group and server
// documents through the same tools, plus transport rollback.
func TestSettingsDocuments(t *testing.T) {
	f := newFixture(t)
	editor := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	apply := func(args map[string]any) settingsChange {
		t.Helper()
		pv := call[settingsChange](t, editor, "eridian_settings_set", args)
		if pv.Applied || pv.Confirmation == "" {
			t.Fatalf("preview %v: %+v", args, pv)
		}
		a := map[string]any{"mode": "apply", "confirmation": pv.Confirmation}
		for k, v := range args {
			a[k] = v
		}
		r := call[settingsChange](t, editor, "eridian_settings_set", a)
		if !r.Applied || r.Result == nil {
			t.Fatalf("apply %v: %+v", args, r)
		}
		return r
	}

	// transport: field names, null back to the built-in value, rollback.
	tg := call[mcpfleet.SettingsGetOutput](t, editor, "eridian_settings_get", map[string]any{"document": "transport"})
	if tg.Values["concurrency"] != float64(4) || tg.Defaults["concurrency"] != float64(4) {
		t.Fatalf("transport get %+v", tg)
	}
	if e := callErr(t, editor, "eridian_settings_validate", map[string]any{"document": "transport", "values": map[string]any{"nope": 1}}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown transport key: %+v", e)
	}
	if v := call[mcpfleet.SettingsImpact](t, editor, "eridian_settings_validate",
		map[string]any{"document": "transport", "values": map[string]any{"concurrency": 999}}); v.Valid || len(v.Errors) == 0 {
		t.Fatalf("transport validate %+v", v)
	}
	r := apply(map[string]any{"document": "transport", "values": map[string]any{"concurrency": 8}, "note": "faster"})
	if r.Result.Revision != 1 || r.Result.Values["concurrency"] != float64(8) {
		t.Fatalf("transport set %+v", r.Result)
	}
	r = apply(map[string]any{"document": "transport", "values": map[string]any{"concurrency": nil}})
	if r.Result.Values["concurrency"] != float64(4) {
		t.Fatalf("transport reset %+v", r.Result)
	}
	th := call[mcpfleet.SettingsHistoryOutput](t, editor, "eridian_settings_history", map[string]any{"document": "transport"})
	if len(th.Versions) == 0 {
		t.Fatalf("transport history %+v", th)
	}
	rb := map[string]any{"document": "transport", "revision": 1}
	rp := call[settingsChange](t, editor, "eridian_settings_rollback", rb)
	rb["mode"], rb["confirmation"] = "apply", rp.Confirmation
	if ra := call[settingsChange](t, editor, "eridian_settings_rollback", rb); ra.Result.Values["concurrency"] != float64(8) {
		t.Fatalf("transport rollback %+v", ra.Result)
	}

	// ops: dotted paths, local validation.
	if v := call[mcpfleet.SettingsImpact](t, editor, "eridian_settings_validate",
		map[string]any{"document": "ops", "values": map[string]any{"heartbeat.overdue_seconds": 1}}); v.Valid {
		t.Fatalf("ops validate %+v", v)
	}
	r = apply(map[string]any{"document": "ops", "values": map[string]any{"heartbeat.overdue_seconds": 120, "automation_paused": true}})
	if r.Result.Values["heartbeat.overdue_seconds"] != float64(120) || r.Result.Values["automation_paused"] != true {
		t.Fatalf("ops set %+v", r.Result)
	}

	// node defaults: catalog keys, including the typed knobs.
	nd := call[mcpfleet.SettingsGetOutput](t, editor, "eridian_settings_get", map[string]any{"document": "node_defaults"})
	if len(nd.Keys) == 0 || nd.View == nil {
		t.Fatalf("node defaults %+v", nd)
	}
	r = apply(map[string]any{"document": "node_defaults", "values": map[string]any{apiv1.NodeKeyScanIntervalMins: 45, "log.level": "warn"}})
	if r.Result.Values[apiv1.NodeKeyScanIntervalMins] != float64(45) || r.Result.Values["log.level"] != "warn" {
		t.Fatalf("node defaults set %+v", r.Result)
	}
	if e := callErr(t, editor, "eridian_settings_validate", map[string]any{"document": "node_defaults", "values": map[string]any{"bogus.key": 1}}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown node key: %+v", e)
	}

	// group and server records.
	res, body := f.do("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: "edge-west"}, "")
	var grp apiv1.Group
	if res.StatusCode != 201 || apiv1.Decode(body, apiv1.SchemaGroup, &grp) != nil {
		t.Fatalf("group: %d %s", res.StatusCode, body)
	}
	r = apply(map[string]any{"document": "group", "group_id": grp.ID, "values": map[string]any{"transfer_cap_mib_per_second": 40}})
	if r.Result.Values[apiv1.NodeKeyTransferCap] != float64(40) {
		t.Fatalf("group set %+v", r.Result)
	}
	n := f.enroll("srv-1")
	r = apply(map[string]any{"document": "server", "node_id": n.ID, "values": map[string]any{apiv1.NodeKeyReportInterval: 20}})
	if r.Result.Values[apiv1.NodeKeyReportInterval] != float64(20) || r.Result.View == nil {
		t.Fatalf("server set %+v", r.Result)
	}
	if e := callErr(t, editor, "eridian_settings_get", map[string]any{"document": "server"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("server without node_id: %+v", e)
	}
	if e := callErr(t, editor, "eridian_settings_get", map[string]any{"document": "group", "node_id": n.ID, "group_id": grp.ID}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("node_id with group: %+v", e)
	}
}

// TestSettingsRollbackDocuments: node_defaults, group, server and ops keep
// versions. For each: set twice, history lists the earlier versions with
// their notes, rollback previews (nothing changes), applies with the
// confirmation and restores the version's values; a preview made before a
// concurrent change is refused, and the API refuses a stale If-Match.
func TestSettingsRollbackDocuments(t *testing.T) {
	f := newFixture(t)
	cred := f.issue("editor", "cluster.read", "cluster.edit")
	editor := f.connect(cred.Token)
	apply := func(tool string, args map[string]any) settingsChange {
		t.Helper()
		pv := call[settingsChange](t, editor, tool, args)
		if pv.Applied || pv.Confirmation == "" {
			t.Fatalf("%s preview %v: %+v", tool, args, pv)
		}
		a := map[string]any{"mode": "apply", "confirmation": pv.Confirmation}
		for k, v := range args {
			a[k] = v
		}
		r := call[settingsChange](t, editor, tool, a)
		if !r.Applied || r.Result == nil {
			t.Fatalf("%s apply %v: %+v", tool, args, r)
		}
		return r
	}
	res, body := f.do("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: "edge-west"}, "")
	var grp apiv1.Group
	if res.StatusCode != 201 || apiv1.Decode(body, apiv1.SchemaGroup, &grp) != nil {
		t.Fatalf("group: %d %s", res.StatusCode, body)
	}
	n := f.enroll("srv-1")

	for _, tc := range []struct {
		doc     map[string]any
		key     string
		v1, v2  any
		api     string
		builtin any // value after a rollback to revision 0 (nil: unset)
	}{
		{map[string]any{"document": "node_defaults"}, "log.level", "warn", "debug", "/api/v1/settings/node", nil},
		{map[string]any{"document": "group", "group_id": grp.ID}, apiv1.NodeKeyTransferCap, float64(40), float64(80),
			"/api/v1/groups/" + grp.ID + "/agent-settings", nil},
		{map[string]any{"document": "server", "node_id": n.ID}, apiv1.NodeKeyReportInterval, float64(20), float64(30),
			"/api/v1/nodes/" + n.ID + "/agent-settings", nil},
		{map[string]any{"document": "ops"}, "heartbeat.overdue_seconds", float64(120), float64(300), "/api/v1/ops/settings", float64(60)},
	} {
		name := tc.doc["document"].(string)
		with := func(extra map[string]any) map[string]any {
			out := map[string]any{}
			for k, v := range tc.doc {
				out[k] = v
			}
			for k, v := range extra {
				out[k] = v
			}
			return out
		}
		// Set twice: r1 (v1, note "first"), r2 (v2).
		r1 := apply("eridian_settings_set", with(map[string]any{"values": map[string]any{tc.key: tc.v1}, "note": "first"}))
		r2 := apply("eridian_settings_set", with(map[string]any{"values": map[string]any{tc.key: tc.v2}}))
		if r2.Result.Revision != r1.Result.Revision+1 || r2.Result.Values[tc.key] != tc.v2 {
			t.Fatalf("%s set twice: %+v", name, r2.Result)
		}
		rev1 := r1.Result.Revision
		// History lists r1 (newest first) with its value and note.
		h := call[mcpfleet.SettingsHistoryOutput](t, editor, "eridian_settings_history", with(nil))
		if h.Revision != r2.Result.Revision || len(h.Versions) == 0 || h.Versions[0].Revision != rev1 ||
			h.Versions[0].Values[tc.key] != tc.v1 || h.Versions[0].Note != "first" || h.Versions[0].UpdatedBy == "" {
			t.Fatalf("%s history %+v", name, h)
		}
		if g := call[mcpfleet.SettingsGetOutput](t, editor, "eridian_settings_get", with(map[string]any{"include_history": true})); len(g.History) != len(h.Versions) {
			t.Fatalf("%s get include_history %+v", name, g.History)
		}
		// Rollback preview: the diff, nothing stored.
		rb := with(map[string]any{"revision": rev1, "note": "undo"})
		rp := call[settingsChange](t, editor, "eridian_settings_rollback", rb)
		if rp.Applied || rp.Confirmation == "" || len(rp.Impact.Changes) != 1 || rp.Impact.BaseRevision != r2.Result.Revision {
			t.Fatalf("%s rollback preview %+v", name, rp)
		}
		if g := call[mcpfleet.SettingsGetOutput](t, editor, "eridian_settings_get", with(nil)); g.Revision != r2.Result.Revision {
			t.Fatalf("%s rollback preview stored something", name)
		}
		noConf := with(map[string]any{"revision": rev1, "note": "undo", "mode": "apply"})
		if e := callErr(t, editor, "eridian_settings_rollback", noConf); e.Code != apiv1.CodeFailedPrecondition {
			t.Fatalf("%s rollback without confirmation: %+v", name, e)
		}
		rb["mode"], rb["confirmation"] = "apply", rp.Confirmation
		ra := call[settingsChange](t, editor, "eridian_settings_rollback", rb)
		if !ra.Applied || ra.Result.Revision != r2.Result.Revision+1 || ra.Result.Values[tc.key] != tc.v1 {
			t.Fatalf("%s rollback apply %+v", name, ra.Result)
		}
		h = call[mcpfleet.SettingsHistoryOutput](t, editor, "eridian_settings_history", with(nil))
		if len(h.Versions) < 2 || h.Versions[0].Revision != r2.Result.Revision || h.Versions[0].Values[tc.key] != tc.v2 {
			t.Fatalf("%s history after rollback %+v", name, h)
		}
		// The same rollback again changes nothing: refused.
		if e := callErr(t, editor, "eridian_settings_rollback", with(map[string]any{"revision": rev1})); e.Code != apiv1.CodeFailedPrecondition {
			t.Fatalf("%s no-op rollback: %+v", name, e)
		}
		// A preview made before a concurrent change is refused.
		stale := with(map[string]any{"revision": r2.Result.Revision})
		sp := call[settingsChange](t, editor, "eridian_settings_rollback", stale)
		apply("eridian_settings_set", with(map[string]any{"values": map[string]any{tc.key: tc.v2}, "note": "concurrent"}))
		stale["mode"], stale["confirmation"] = "apply", sp.Confirmation
		if e := callErr(t, editor, "eridian_settings_rollback", stale); e.Code != apiv1.CodeRevisionMismatch {
			t.Fatalf("%s stale rollback preview: %+v", name, e)
		}
		// The API refuses a stale If-Match and a missing one.
		cur := call[mcpfleet.SettingsGetOutput](t, editor, "eridian_settings_get", with(nil))
		body := apiv1.VersionRollback{Schema: apiv1.SchemaVersionRollback, Revision: rev1}
		if st, b := rollbackReq(t, f, cred.Token, tc.api+"/rollback", apiv1.ETag(cur.Revision-1), body); st != 412 {
			t.Fatalf("%s stale If-Match: %d %s", name, st, b)
		}
		if st, b := rollbackReq(t, f, cred.Token, tc.api+"/rollback", "", body); st == 200 {
			t.Fatalf("%s rollback without If-Match: %d %s", name, st, b)
		}
		// Revision 0: the built-in state.
		r0 := apply("eridian_settings_rollback", with(map[string]any{"revision": 0}))
		if r0.Result.Values[tc.key] != tc.builtin {
			t.Fatalf("%s rollback to 0: %v", name, r0.Result.Values[tc.key])
		}
		if e := callErr(t, editor, "eridian_settings_rollback", with(map[string]any{"revision": 999})); e.Code != apiv1.CodeNotFound {
			t.Fatalf("%s unknown revision: %+v", name, e)
		}
	}
}

func rollbackReq(t *testing.T, f *fixture, bearer, path, ifMatch string, body any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", f.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out)
}
