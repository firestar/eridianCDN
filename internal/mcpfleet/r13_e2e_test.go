package mcpfleet_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
)

var editorPerms = []string{"cluster.read", "cluster.edit", "service.read", "service.edit"}

// newShare creates a share over the API.
func (f *fixture) newShare(name string) apiv1.Share {
	f.t.Helper()
	res, body := f.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: name, Description: "d"}, "")
	var sh apiv1.Share
	if res.StatusCode != 201 || apiv1.Decode(body, apiv1.SchemaShare, &sh) != nil {
		f.t.Fatalf("share: %d %s", res.StatusCode, body)
	}
	return sh
}

// member enrolls and approves host and makes it a member of sh.
func (f *fixture) member(sh apiv1.Share, host string, role apiv1.ShareRole) apiv1.NodeIdentity {
	f.t.Helper()
	n := f.enroll(host)
	n, err := f.en.Approve(f.ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}, n.ID, n.Revision, n.Fingerprint)
	if err != nil {
		f.t.Fatal(err)
	}
	if res, body := f.do("PUT", "/api/v1/shares/"+sh.ID+"/members/"+n.ID, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: role, Path: "/srv/" + sh.Name}, ""); res.StatusCode != 201 {
		f.t.Fatalf("member: %d %s", res.StatusCode, body)
	}
	return n
}

func merge(a map[string]any, kv ...any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

// TestToolTextsAndHints: texts name the tool and grant that does the job,
// tools replacing files are marked destructive, the fleet action batch
// limit says to split.
func TestToolTextsAndHints(t *testing.T) {
	f := newFixture(t)
	for _, d := range f.reg.ToolDocs() {
		switch d.Name {
		case "eridian_share_conflicts":
			if strings.Contains(d.Description, "in the console") || !strings.Contains(d.Description, "eridian_share_action") {
				t.Errorf("%s: %s", d.Name, d.Description)
			}
		case "eridian_settings_set":
			if strings.Contains(d.Description, "in the console") || !strings.Contains(d.Description, "credentials.secret_write") {
				t.Errorf("%s: %s", d.Name, d.Description)
			}
		case "eridian_fleet_action":
			if !strings.Contains(d.Description, "batches") {
				t.Errorf("%s: %s", d.Name, d.Description)
			}
		case "eridian_share_action", "eridian_share_file_upload":
			if !d.Destructive {
				t.Errorf("%s is not marked destructive", d.Name)
			}
		}
	}
	cs := f.connect(f.issue("editor", editorPerms...).Token)
	var nodes []any
	for range mcpfleet.MaxActionNodes + 1 {
		nodes = append(nodes, map[string]any{"id": apiv1.NewID(apiv1.PrefixNode)})
	}
	if e := callErr(t, cs, "eridian_fleet_action", map[string]any{"action": "hold", "nodes": nodes}); e.Code != apiv1.CodeInvalidArgument ||
		e.Field != "nodes" || !strings.Contains(e.Message, "batches of at most 100") {
		t.Errorf("101 nodes: %+v", e)
	}
}

// TestFleetConfirmSpellings: fleet tools take the delivery spelling
// (confirm); contradictions are refused and nothing applies without the
// preview's code.
func TestFleetConfirmSpellings(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", editorPerms...).Token)
	sh := f.newShare("web")
	type ch = change[mcpfleet.PauseImpact, mcpfleet.PauseResult]
	args := map[string]any{"share_id": sh.ID, "paused": true}
	pv := call[ch](t, cs, "eridian_share_pause", args)
	if pv.Applied || pv.Confirmation == "" {
		t.Fatalf("preview %+v", pv)
	}
	for _, bad := range []map[string]any{
		merge(args, "mode", "preview", "confirm", pv.Confirmation),
		merge(args, "mode", "preview", "confirmation", pv.Confirmation),
		merge(args, "confirm", pv.Confirmation, "confirmation", "mcf1_other"),
		merge(args, "confirm", "mcf1_bogus"),
	} {
		if e := callErr(t, cs, "eridian_share_pause", bad); e.Code != apiv1.CodeInvalidArgument {
			t.Errorf("%v: %+v", bad, e)
		}
	}
	if r := call[ch](t, cs, "eridian_share_pause", merge(args, "confirm", pv.Confirmation)); !r.Applied || !r.Result.Share.Paused {
		t.Fatalf("confirm alone: %+v", r)
	}
	if e := callErr(t, cs, "eridian_share_pause", merge(args, "paused", false, "confirm", pv.Confirmation)); e.Code != apiv1.CodeInvalidArgument {
		t.Errorf("reused for another change: %+v", e)
	}
}

// selfSigned returns a certificate for domain and its key as PEM.
func selfSigned(t *testing.T, domain string) (cert, key string) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: domain}, DNSNames: []string{domain},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}))
}

// TestTypedFields: the change tools publish the request's real fields and
// types, previews refuse what an apply would, errors name the field.
func TestTypedFields(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", editorPerms...).Token)
	want := map[string][]string{
		"eridian_link_policy_change": {"from_node_id", "to_node_id", "enabled", "forward_bytes_per_second", "reverse_bytes_per_second",
			"slow_ms", "max_attempts", "note"},
		"eridian_certificate_change":       {"name", "source", "domains", "customer_id", "certificate_pem", "challenges"},
		"eridian_dns_provider_change":      {"name", "kind", "auth_ref", "zones", "settings", "nameservers", "propagation_seconds", "ttl"},
		"eridian_remote_enrollment_change": {"target", "name", "max_attempts"},
	}
	for _, d := range f.reg.ToolDocs() {
		fields, ok := want[d.Name]
		if !ok {
			continue
		}
		delete(want, d.Name)
		var s struct {
			Properties map[string]struct {
				Properties map[string]map[string]any
			}
		}
		_ = json.Unmarshal(d.InputSchema, &s)
		var got []string
		for k, p := range s.Properties["fields"].Properties {
			got = append(got, k)
			if p["type"] == nil {
				t.Errorf("%s fields.%s has no type: %v", d.Name, k, p)
			}
		}
		slices.Sort(got)
		slices.Sort(fields)
		if !slices.Equal(got, fields) {
			t.Errorf("%s fields %v, want %v", d.Name, got, fields)
		}
	}
	if len(want) != 0 {
		t.Errorf("tools not served: %v", want)
	}
	n := apiv1.NewID(apiv1.PrefixNode)
	for _, c := range []struct {
		tool   string
		fields map[string]any
		field  string
	}{
		{"eridian_link_policy_change", map[string]any{"from_node_id": n, "to_node_id": n, "enabled": true}, "fields.to_node_id"},
		{"eridian_link_policy_change", map[string]any{"enabled": "yes"}, "fields.enabled"},
		{"eridian_link_policy_change", map[string]any{"enable": true}, "fields.enable"},
		{"eridian_dns_provider_change", map[string]any{"name": "x", "kind": "rfc2136", "auth_ref": apiv1.NewID(apiv1.PrefixStoredCredential),
			"zones": []string{"example.com"}}, "fields.settings.server"},
		{"eridian_dns_provider_change", map[string]any{"name": "x", "kind": "bind"}, "fields.kind"},
		{"eridian_dns_provider_change", map[string]any{"name": "x", "kind": "cloudflare", "auth_ref": apiv1.NewID(apiv1.PrefixStoredCredential),
			"zones": []string{"example.com", "nope"}}, "fields.zones[1]"},
		{"eridian_remote_enrollment_change", map[string]any{"target": "edge-pre-1", "max_attempts": 99}, "fields.max_attempts"},
		{"eridian_site_change", map[string]any{"name": "x", "latitude": 5}, "fields.latitude"},
	} {
		e := callErr(t, cs, c.tool, map[string]any{"action": "create", "fields": c.fields})
		if e.Code != apiv1.CodeInvalidArgument || e.Field != c.field {
			t.Errorf("%s %v: field %q (%s), want %q", c.tool, c.fields, e.Field, e.Message, c.field)
		}
	}
}

// TestCertificateChanges: updates merge, an imported key is write-only
// input screened out of every answer.
func TestCertificateChanges(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", editorPerms...).Token)
	const tool = "eridian_certificate_change"
	cr := previewApply[resChange](t, cs, tool, map[string]any{"action": "create", "fields": map[string]any{"name": "web", "source": "managed",
		"domains": []string{"www.example.com", "old.example.com"}}})
	id := (*cr.Result)["id"].(string)
	up := previewApply[resChange](t, cs, tool, map[string]any{"action": "update", "id": id, "fields": map[string]any{"name": "web-2"}})
	if r := *up.Result; r["name"] != "web-2" || fmt.Sprint(r["domains"]) != "[www.example.com old.example.com]" {
		t.Fatalf("rename lost fields: %v", r)
	}

	cert, key := selfSigned(t, "shop.example.com")
	imp := map[string]any{"action": "create", "fields": map[string]any{"name": "shop", "source": "imported", "certificate_pem": cert}, "private_key_pem": key}
	leaks := func(what, raw string) {
		t.Helper()
		if strings.Contains(raw, "PRIVATE KEY") || strings.Contains(raw, strings.Split(key, "\n")[1]) {
			t.Fatalf("%s repeats the key: %s", what, raw)
		}
	}
	res, raw := callRaw(t, cs, tool, imp)
	leaks("preview", raw)
	var pv resChange
	if res.IsError || json.Unmarshal([]byte(raw), &pv) != nil || pv.Impact.Proposed["private_key_pem"] != mcpfleet.Redacted {
		t.Fatalf("import preview: %s", raw)
	}
	// The confirmation binds the key too.
	_, otherKey := selfSigned(t, "shop.example.com")
	if e := callErr(t, cs, tool, merge(imp, "private_key_pem", otherKey, "confirm", pv.Confirmation)); e.Field != "confirmation" {
		t.Fatalf("other key: %+v", e)
	}
	_, raw = callRaw(t, cs, tool, merge(imp, "confirm", pv.Confirmation))
	leaks("result", raw)
	var ap resChange
	if json.Unmarshal([]byte(raw), &ap) != nil || !ap.Applied {
		t.Fatalf("import: %s", raw)
	}
	shop := (*ap.Result)["id"].(string)
	// A partial update of an imported certificate sends no domains.
	up = previewApply[resChange](t, cs, tool, map[string]any{"action": "update", "id": shop, "fields": map[string]any{"name": "shop-2"}})
	if r := *up.Result; r["name"] != "shop-2" || fmt.Sprint(r["domains"]) != "[shop.example.com]" {
		t.Fatalf("imported rename: %v", r)
	}
	// The key does not belong in fields, and errors never repeat it.
	inner := map[string]any{"name": "x", "source": "imported", "certificate_pem": cert, "private_key_pem": key}
	_, raw = callRaw(t, cs, tool, map[string]any{"action": "create", "fields": inner})
	leaks("key in fields", raw)
	if !strings.Contains(raw, "private_key_pem argument") {
		t.Errorf("key in fields: %s", raw)
	}
	_, raw = callRaw(t, cs, tool, map[string]any{"action": "renew", "id": id, "private_key_pem": key})
	leaks("renew with a key", raw)
}

// TestTeamTool: members with permissions and pending invitations without
// their tokens, for credentials holding team.read only.
func TestTeamTool(t *testing.T) {
	f := newFixture(t)
	res, body := f.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "ops@example.com", Role: apiv1.UserOperator, Scope: apiv1.ScopeInfrastructure}, "")
	var inv apiv1.TeamInvitation
	if res.StatusCode != 201 || json.Unmarshal(body, &inv) != nil || inv.Token == "" {
		t.Fatalf("invite: %d %s", res.StatusCode, body)
	}
	if slices.Contains(toolNames(t, f.connect(f.issue("cluster", "cluster.read").Token)), "eridian_team") {
		t.Error("eridian_team listed without team.read")
	}
	cs := f.connect(f.issue("team", "team.read").Token)
	_, raw := callRaw(t, cs, "eridian_team", map[string]any{})
	var out mcpfleet.TeamOutput
	if strings.Contains(raw, inv.Token) || strings.Contains(raw, "token") || json.Unmarshal([]byte(raw), &out) != nil {
		t.Fatalf("team: %s", raw)
	}
	if len(out.Members) != 1 || out.Members[0].Role != apiv1.UserOwner || len(out.Members[0].Permissions) < 10 ||
		len(out.Invitations) != 1 || out.Invitations[0].Email != "ops@example.com" {
		t.Fatalf("team: %s", raw)
	}
	one := call[mcpfleet.TeamOutput](t, cs, "eridian_team", map[string]any{"user_id": f.owner.ID})
	if len(one.Members) != 1 || one.Invitations != nil {
		t.Fatalf("one member: %+v", one)
	}
}

// TestShareListRenameAndPaging: live figures in the share list, rename,
// cursors and the state filter of the files, conflicts and catch-up tools.
func TestShareListRenameAndPaging(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", editorPerms...).Token)
	sh := f.newShare("docs")
	f.newShare("other")
	a, b := f.member(sh, "pg-a", apiv1.ShareReadWrite), f.member(sh, "pg-b", apiv1.ShareReceiveOnly)
	now := time.Now().UTC()
	rep := apiv1.ShareReport{ShareID: sh.ID, State: apiv1.MemberActive, ConflictCount: 3, VersionCount: 3}
	for i := range 5 {
		at := now.Add(-time.Duration(i) * time.Minute)
		rep.FileVersions = append(rep.FileVersions, apiv1.FileVersion{Path: fmt.Sprintf("f%d", i), Kind: apiv1.KindFile, Hash: "h", ModTime: &at,
			Version: apiv1.VersionVector{a.ID: 2}})
		if i < 3 {
			rep.Conflicts = append(rep.Conflicts, apiv1.ShareConflict{ID: fmt.Sprintf("c%d", i), Path: fmt.Sprintf("f%d", i), DetectedAt: at})
			rep.Versions = append(rep.Versions, apiv1.RetainedVersion{ID: fmt.Sprintf("v%d", i), Path: "f0", RetainedAt: at})
		}
	}
	f.report(a.ID, apiv1.ConnOnline, rep)
	f.report(b.ID, apiv1.ConnOnline, apiv1.ShareReport{ShareID: sh.ID, State: apiv1.MemberActive, FileVersions: []apiv1.FileVersion{
		{Path: "f1", Kind: apiv1.KindFile, Hash: "old", Version: apiv1.VersionVector{a.ID: 1}}}})

	l := call[mcpfleet.ShareListOutput](t, cs, "eridian_share_list", map[string]any{"limit": 1})
	if len(l.Items) != 1 || !l.HasMore || l.Conflicts == nil || *l.Conflicts != 3 || *l.SharesWithConflicts != 1 {
		t.Fatalf("share list %+v", l)
	}
	l2 := call[mcpfleet.ShareListOutput](t, cs, "eridian_share_list", map[string]any{"cursor": l.NextCursor})
	if l.Stats[sh.ID].Conflicts+l2.Stats[sh.ID].Conflicts != 3 {
		t.Fatalf("stats %+v %+v", l.Stats, l2.Stats)
	}

	seen := map[string]bool{}
	cur := ""
	for range 3 {
		p := call[mcpfleet.ShareFilesOutput](t, cs, "eridian_share_files", map[string]any{"share_id": sh.ID, "limit": 2, "cursor": cur})
		for _, x := range p.Items {
			seen[x.Path] = true
		}
		if cur = p.NextCursor; p.HasMore != (cur != "") || p.Matched != 5 {
			t.Fatalf("page %+v", p)
		}
	}
	if len(seen) != 5 || cur != "" {
		t.Fatalf("paged files %v, cursor %q", seen, cur)
	}
	if p := call[mcpfleet.ShareFilesOutput](t, cs, "eridian_share_files", map[string]any{"share_id": sh.ID, "state": "behind"}); len(p.Items) != 1 ||
		p.Items[0].Path != "f1" || p.Total != 5 || p.Matched != 1 {
		t.Fatalf("state filter %+v", p)
	}
	if e := callErr(t, cs, "eridian_share_files", map[string]any{"share_id": sh.ID, "cursor": "bogus"}); e.Field != "cursor" {
		t.Fatalf("bogus cursor %+v", e)
	}
	c1 := call[mcpfleet.ShareConflictsOutput](t, cs, "eridian_share_conflicts", map[string]any{"share_id": sh.ID, "limit": 2, "include_versions": true})
	c2 := call[mcpfleet.ShareConflictsOutput](t, cs, "eridian_share_conflicts", map[string]any{"share_id": sh.ID, "limit": 2, "include_versions": true,
		"cursor": c1.NextCursor, "versions_cursor": c1.Versions.NextCursor})
	if len(c1.Conflicts) != 2 || !c1.HasMore || len(c2.Conflicts) != 1 || c2.Conflicts[0].ID != "c2" || len(c2.Versions.Items) != 1 || c2.HasMore {
		t.Fatalf("conflict pages %+v %+v", c1, c2)
	}
	k1 := call[mcpfleet.ShareCatchupOutput](t, cs, "eridian_share_catchup", map[string]any{"share_id": sh.ID, "limit": 1})
	k2 := call[mcpfleet.ShareCatchupOutput](t, cs, "eridian_share_catchup", map[string]any{"share_id": sh.ID, "limit": 1, "cursor": k1.NextCursor})
	if len(k1.Items) != 1 || len(k2.Items) != 1 || k1.Items[0].NodeID == k2.Items[0].NodeID || k2.HasMore {
		t.Fatalf("catch-up pages %+v %+v", k1, k2)
	}

	type upd = change[mcpfleet.ShareImpact, apiv1.Share]
	args := map[string]any{"share_id": sh.ID, "name": "documents"}
	pv := call[upd](t, cs, "eridian_share_update", args)
	if len(pv.Impact.Changes) != 1 || pv.Impact.Changes[0].Field != "name" || pv.Impact.Changes[0].Before != "docs" {
		t.Fatalf("rename preview %+v", pv)
	}
	if e := callErr(t, cs, "eridian_share_update", merge(args, "name", "elsewhere", "confirm", pv.Confirmation)); e.Field != "confirmation" {
		t.Fatalf("other name %+v", e)
	}
	if r := call[upd](t, cs, "eridian_share_update", merge(args, "confirm", pv.Confirmation)); r.Result.Name != "documents" || r.Result.Description != "d" {
		t.Fatalf("rename %+v", r)
	}
	taken := map[string]any{"share_id": sh.ID, "name": "OTHER"}
	pv = call[upd](t, cs, "eridian_share_update", taken)
	if e := callErr(t, cs, "eridian_share_update", merge(taken, "confirm", pv.Confirmation)); e.Code != apiv1.CodeAlreadyExists || e.Field != "name" || e.Hint == "" {
		t.Fatalf("taken name %+v", e)
	}
	if e := callErr(t, cs, "eridian_share_update", map[string]any{"share_id": sh.ID, "name": ""}); e.Field != "name" {
		t.Fatalf("empty name %+v", e)
	}

	tl := call[mcpfleet.TelemetryOutput](t, cs, "eridian_telemetry", map[string]any{"scope": "fleet", "range": "15m"})
	if tl.BucketSeconds != 60 || tl.Totals.Buckets != 15 {
		t.Fatalf("15m telemetry %+v", tl)
	}
}
