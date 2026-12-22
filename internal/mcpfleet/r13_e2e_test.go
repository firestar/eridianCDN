package mcpfleet_test

import (
	"strings"
	"testing"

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
