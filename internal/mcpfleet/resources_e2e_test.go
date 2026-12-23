package mcpfleet_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpserver"
)

type resChange = mcpfleet.ChangeResult[mcpfleet.ResourceImpact, map[string]any]

// TestResourceTools (card ST4): link policies, certificates, remote
// enrollments and stored credential metadata through the read and change
// tools — preview changes nothing, apply needs the confirmation, a stale
// preview is refused and secrets are never returned. Stored-credential
// writes: TestCredentialSecretWrites.
func TestResourceTools(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue("editor", "cluster.read", "cluster.edit", "service.read", "service.edit").Token)
	apply := func(tool string, args map[string]any) resChange {
		t.Helper()
		pv := call[resChange](t, ed, tool, args)
		if pv.Applied || pv.Confirmation == "" {
			t.Fatalf("%s preview: %+v", tool, pv)
		}
		a := map[string]any{"mode": "apply", "confirmation": pv.Confirmation}
		for k, v := range args {
			a[k] = v
		}
		r := call[resChange](t, ed, tool, a)
		if !r.Applied {
			t.Fatalf("%s apply: %+v", tool, r)
		}
		return r
	}

	// Link policies: create, list by node, update, stale preview, delete.
	n1, n2 := f.enroll("a"), f.enroll("b")
	spec := map[string]any{"from_node_id": n1.ID, "to_node_id": n2.ID, "enabled": true, "forward_bytes_per_second": 1048576}
	if l := call[mcpfleet.ResourceReadOutput](t, ed, "eridian_link_policies", map[string]any{}); len(l.Items) != 0 {
		t.Fatalf("empty list %+v", l)
	}
	pv := call[resChange](t, ed, "eridian_link_policy_change", map[string]any{"action": "create", "fields": spec})
	if l := call[mcpfleet.ResourceReadOutput](t, ed, "eridian_link_policies", map[string]any{}); len(l.Items) != 0 || pv.Impact.Proposed["schema"] != apiv1.SchemaLinkPolicyRequest {
		t.Fatalf("preview created something %+v %+v", l, pv.Impact)
	}
	if e := callErr(t, ed, "eridian_link_policy_change", map[string]any{"action": "create", "fields": spec, "mode": "apply"}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("apply without confirmation: %+v", e)
	}
	cr := apply("eridian_link_policy_change", map[string]any{"action": "create", "fields": spec})
	id, _ := (*cr.Result)["id"].(string)
	if !strings.HasPrefix(id, apiv1.PrefixLinkPolicy+"_") {
		t.Fatalf("create result %+v", cr.Result)
	}
	if l := call[mcpfleet.ResourceReadOutput](t, ed, "eridian_link_policies", map[string]any{"filter": map[string]any{"node": n1.ID}}); len(l.Items) != 1 {
		t.Fatalf("list by node %+v", l)
	}
	if e := callErr(t, ed, "eridian_link_policies", map[string]any{"filter": map[string]any{"bogus": "x"}}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("bad filter: %+v", e)
	}
	spec["slow_ms"] = 900
	stale := call[resChange](t, ed, "eridian_link_policy_change", map[string]any{"action": "update", "id": id, "fields": spec})
	up := apply("eridian_link_policy_change", map[string]any{"action": "update", "id": id, "fields": spec, "expected_revision": 1})
	if (*up.Result)["slow_ms"] != float64(900) || (*up.Result)["revision"] != float64(2) {
		t.Fatalf("update %+v", up.Result)
	}
	if e := callErr(t, ed, "eridian_link_policy_change", map[string]any{"action": "update", "id": id, "fields": spec, "mode": "apply",
		"confirmation": stale.Confirmation}); e.Code != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale update: %+v", e)
	}
	del := apply("eridian_link_policy_change", map[string]any{"action": "delete", "id": id})
	if !del.Disruptive {
		t.Fatalf("delete not disruptive %+v", del)
	}
	if e := callErr(t, ed, "eridian_link_policies", map[string]any{"id": id}); e.Code != apiv1.CodeNotFound {
		t.Fatalf("deleted policy: %+v", e)
	}

	// Certificates: managed create (ACME off), ACME status in the list, delete.
	cc := apply("eridian_certificate_change", map[string]any{"action": "create",
		"fields": map[string]any{"name": "web", "source": "managed", "domains": []string{"www.example.com"}}})
	cid, _ := (*cc.Result)["id"].(string)
	cl := call[mcpfleet.ResourceReadOutput](t, ed, "eridian_certificates", map[string]any{})
	if len(cl.Items) != 1 || cl.Extra["acme"] == nil {
		t.Fatalf("certificates %+v", cl)
	}
	if e := callErr(t, ed, "eridian_certificate_change", map[string]any{"action": "renew"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("renew without id: %+v", e)
	}
	apply("eridian_certificate_change", map[string]any{"action": "delete", "id": cid})

	// Remote enrollments: targets in the list, create by target name, cancel.
	rl := call[mcpfleet.ResourceReadOutput](t, ed, "eridian_remote_enrollments", map[string]any{})
	if b, _ := json.Marshal(rl.Extra["targets"]); !strings.Contains(string(b), "edge-pre-1") {
		t.Fatalf("targets %+v", rl.Extra)
	}
	re := apply("eridian_remote_enrollment_change", map[string]any{"action": "create", "fields": map[string]any{"target": "edge-pre-1"}})
	rid, _ := (*re.Result)["id"].(string)
	if ca := apply("eridian_remote_enrollment_change", map[string]any{"action": "cancel", "id": rid}); (*ca.Result)["id"] != rid {
		t.Fatalf("cancel %+v", ca.Result)
	}
	// Stored credentials: metadata only; delete through MCP.
	res, body := f.do("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: apiv1.CredentialKindSMTPPassword, Name: "relay", Data: json.RawMessage(`{"password":"hunter2-very-secret"}`),
		CredentialReauth: apiv1.CredentialReauth{Password: ownerPassword}}, "")
	if res.StatusCode != 201 {
		t.Fatalf("credential: %d %s", res.StatusCode, body)
	}
	_, raw := callRaw(t, ed, "eridian_credentials", map[string]any{})
	if strings.Contains(raw, "hunter2") || !strings.Contains(raw, "relay") {
		t.Fatalf("credential list %s", raw)
	}
	var crl mcpfleet.ResourceReadOutput
	_ = json.Unmarshal([]byte(raw), &crl)
	credID, _ := crl.Items[0]["id"].(string)
	apply("eridian_credential_change", map[string]any{"action": "delete", "id": credID})
	if l := call[mcpfleet.ResourceReadOutput](t, ed, "eridian_credentials", map[string]any{}); len(l.Items) != 0 {
		t.Fatalf("after delete %+v", l)
	}
}

// TestCredentialSecretWrites (card "ST4 gap: MCP create/rotate"): a
// credential granted credentials.secret_write tests, creates and rotates a
// stored credential with secret_data and points smtp.password (a re-auth
// settings key) at it; without the grant every secret write is refused.
// The secret never appears in any tool output, error or audit event.
func TestCredentialSecretWrites(t *testing.T) {
	f := newFixture(t)
	const (
		first  = "first-smtp-secret-7Hq2v"
		second = "second-smtp-secret-Zp41k"
	)
	var outputs []string
	run := func(cs *mcp.ClientSession, tool string, args map[string]any) (bool, string) {
		t.Helper()
		res, raw := callRaw(t, cs, tool, args)
		outputs = append(outputs, raw)
		return res.IsError, raw
	}
	ok := func(cs *mcp.ClientSession, tool string, args map[string]any) resChange {
		t.Helper()
		isErr, raw := run(cs, tool, args)
		var r resChange
		if isErr || json.Unmarshal([]byte(raw), &r) != nil {
			t.Fatalf("%s %v: %s", tool, args["action"], raw)
		}
		return r
	}
	fails := func(cs *mcp.ClientSession, tool string, args map[string]any) mcpserver.ErrorInfo {
		t.Helper()
		isErr, raw := run(cs, tool, args)
		var er mcpserver.ErrorResult
		if !isErr || json.Unmarshal([]byte(raw), &er) != nil {
			t.Fatalf("%s %v succeeded: %s", tool, args["action"], raw)
		}
		return er.Error
	}
	apply := func(cs *mcp.ClientSession, tool string, args map[string]any) resChange {
		t.Helper()
		pv := ok(cs, tool, args)
		if pv.Applied || pv.Confirmation == "" {
			t.Fatalf("%s preview: %+v", tool, pv)
		}
		a := map[string]any{"mode": "apply", "confirmation": pv.Confirmation}
		for k, v := range args {
			a[k] = v
		}
		r := ok(cs, tool, a)
		if !r.Applied {
			t.Fatalf("%s apply: %+v", tool, r)
		}
		return r
	}
	create := map[string]any{"action": "create", "kind": apiv1.CredentialKindSMTPPassword, "name": "relay",
		"secret_data": map[string]any{"password": first}}

	// Without credentials.secret_write: refused before anything is sent.
	ed := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	if e := fails(ed, "eridian_credential_change", create); e.Code != apiv1.CodePermissionDenied || e.Details["permission"] != mcpfleet.PermSecretWrite {
		t.Fatalf("create without grant: %+v", e)
	}
	// The controller refuses it too (a bearer caller sends no password).
	edTok := f.issue("editor-api", "cluster.read", "cluster.edit").Token
	if res, body := f.do("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: apiv1.CredentialKindSMTPPassword, Name: "x", Data: json.RawMessage(`{"password":"` + first + `"}`)}, edTok); res.StatusCode != 403 ||
		!strings.Contains(string(body), "credentials.secret_write") {
		t.Fatalf("API create without grant: %d %s", res.StatusCode, body)
	}

	sw := f.connect(f.issue("secret-writer", "cluster.read", "cluster.edit", "credentials.secret_write").Token)
	// Bearer callers never send a password.
	swTok := f.issue("secret-writer-api", "cluster.read", "cluster.edit", "credentials.secret_write").Token
	if res, body := f.do("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: apiv1.CredentialKindSMTPPassword, Name: "x", Data: json.RawMessage(`{"password":"` + first + `"}`),
		CredentialReauth: apiv1.CredentialReauth{Password: ownerPassword}}, swTok); res.StatusCode != 400 {
		t.Fatalf("API create with a password: %d %s", res.StatusCode, body)
	}
	// Argument checks.
	if e := fails(sw, "eridian_credential_change", map[string]any{"action": "create", "kind": "smtp.password", "name": "x"}); e.Field != "secret_data" {
		t.Fatalf("create without data: %+v", e)
	}
	if e := fails(sw, "eridian_credential_change", map[string]any{"action": "delete", "id": "scred_x", "secret_data": map[string]any{"password": first}}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("delete with data: %+v", e)
	}

	// test: reaches the controller's kind check (smtp.password has none).
	if e := fails(sw, "eridian_credential_change", map[string]any{"action": "test", "kind": apiv1.CredentialKindSMTPPassword,
		"secret_data": map[string]any{"password": first}}); e.Code != apiv1.CodeFailedPrecondition || !strings.Contains(e.Message, "cannot be tested") {
		t.Fatalf("test %+v", e)
	}
	// Keys of signed links are for the console only.
	for _, a := range []map[string]any{{"action": "create", "name": "links"}, {"action": "test"}} {
		a["kind"], a["secret_data"] = apiv1.CredentialKindURLSigning, map[string]any{"key": strings.Repeat("A", 43)}
		if e := fails(sw, "eridian_credential_change", a); e.Code != apiv1.CodeInvalidArgument || e.Field != "kind" || !strings.Contains(e.Message, "never pass through MCP") {
			t.Fatalf("signing key %v: %+v", a["action"], e)
		}
	}
	// create: the preview shows field names only.
	pv := ok(sw, "eridian_credential_change", create)
	if pv.Impact.Proposed["secret_data"] != mcpfleet.Redacted || pv.Impact.Proposed["name"] != "relay" {
		t.Fatalf("create preview %+v", pv.Impact)
	}
	if l := call[mcpfleet.ResourceReadOutput](t, sw, "eridian_credentials", map[string]any{}); len(l.Items) != 0 {
		t.Fatalf("preview created something %+v", l)
	}
	// A changed secret does not redeem the preview's confirmation.
	bad := map[string]any{"mode": "apply", "confirmation": pv.Confirmation, "secret_data": map[string]any{"password": second}}
	for k, v := range create {
		if k != "secret_data" {
			bad[k] = v
		}
	}
	if e := fails(sw, "eridian_credential_change", bad); e.Field != "confirmation" {
		t.Fatalf("other secret, same confirmation: %+v", e)
	}
	cr := apply(sw, "eridian_credential_change", create)
	id, _ := (*cr.Result)["id"].(string)
	if !strings.HasPrefix(id, apiv1.PrefixStoredCredential+"_") || (*cr.Result)["kind"] != apiv1.CredentialKindSMTPPassword {
		t.Fatalf("create result %+v", cr.Result)
	}

	// smtp.password is a re-auth settings key: the grant stands in for the
	// password; without it the controller refuses.
	smtp := map[string]any{"values": map[string]any{"smtp.password": id}}
	pv2 := ok(ed, "eridian_settings_set", smtp)
	if pv2.Confirmation == "" {
		t.Fatalf("smtp.password preview without grant: %+v", pv2)
	}
	if e := fails(ed, "eridian_settings_set", map[string]any{"mode": "apply", "confirmation": pv2.Confirmation, "values": smtp["values"]}); e.Code != apiv1.CodeFailedPrecondition || e.Details["reason"] != "reauth_required" {
		t.Fatalf("smtp.password without grant: %+v", e)
	}
	sv := ok(sw, "eridian_settings_set", smtp)
	if sv.Confirmation == "" {
		t.Fatalf("smtp.password preview with grant: %+v", sv)
	}
	if r := ok(sw, "eridian_settings_set", map[string]any{"mode": "apply", "confirmation": sv.Confirmation, "values": smtp["values"]}); !r.Applied {
		t.Fatalf("smtp.password with grant not applied: %+v", r)
	}

	// rotate: in use, so disruptive; conditional on the previewed revision.
	rot := map[string]any{"action": "rotate", "id": id, "secret_data": map[string]any{"password": second}}
	rp := ok(sw, "eridian_credential_change", rot)
	if !rp.Disruptive || rp.Impact.Revision == 0 || rp.Impact.Proposed["secret_data"] != mcpfleet.Redacted {
		t.Fatalf("rotate preview %+v", rp)
	}
	rr := ok(sw, "eridian_credential_change", map[string]any{"action": "rotate", "id": id, "secret_data": rot["secret_data"],
		"mode": "apply", "confirmation": rp.Confirmation})
	if !rr.Applied || (*rr.Result)["rotated_at"] == nil {
		t.Fatalf("rotate %+v", rr.Result)
	}
	// The key of signed links is not rotated over MCP either.
	var sk apiv1.StoredCredential
	if res, body := f.do("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: apiv1.CredentialKindURLSigning, Name: "links", Data: json.RawMessage(`{"key":"` + strings.Repeat("A", 43) + `"}`)}, swTok); res.StatusCode != 201 ||
		json.Unmarshal(body, &sk) != nil {
		t.Fatalf("signing key: %d %s", res.StatusCode, body)
	}
	if e := fails(sw, "eridian_credential_change", map[string]any{"action": "rotate", "id": sk.ID,
		"secret_data": map[string]any{"key": strings.Repeat("E", 43)}}); e.Field != "id" || !strings.Contains(e.Message, "never pass through MCP") {
		t.Fatalf("rotate signing key: %+v", e)
	}

	// A result that would repeat secret input is withheld.
	echo := map[string]any{"action": "create", "kind": apiv1.CredentialKindSMTPPassword, "name": "echo-secret-value-0001",
		"secret_data": map[string]any{"password": "echo-secret-value-0001"}}
	if e := fails(sw, "eridian_credential_change", echo); e.Code != apiv1.CodeInternal || !strings.Contains(e.Message, "secret input") {
		t.Fatalf("echoing preview: %+v", e)
	}

	// The secret is in no output and no audit event; the events record the
	// grant as the re-authentication factor.
	res, events := f.do("GET", "/api/v1/events?subject_kind=stored_credential&subject_id="+id, nil, "")
	if res.StatusCode != 200 || !strings.Contains(string(events), auth.FactorSecretWriteGrant) {
		t.Fatalf("events %d %s", res.StatusCode, events)
	}
	_, all := f.do("GET", "/api/v1/events", nil, "")
	outputs = append(outputs, string(events), string(all))
	for _, out := range outputs {
		for _, s := range []string{first, second, "echo-secret-value-0001"} {
			if strings.Contains(out, s) {
				t.Fatalf("secret %q leaked: %s", s, out)
			}
		}
	}
}
