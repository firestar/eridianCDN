package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
	"eridian/internal/store"
)

// TestMCPEndToEnd (card MCP9) drives API credentials, `eridian mcp stdio`
// and the controller's remote MCP endpoint against one disposable
// controller process, with real SDK clients and the real tool modules:
//
//  1. Owner setup, two customers, a customer-scoped operator and viewer.
//  2. Credentials are created the way the console does (session, CSRF,
//     password re-authentication); the secret is returned once.
//  3. stdio: `eridian mcp stdio` is started exactly as the shipped client
//     samples configure it (docs/mcp-clients) with a chmod 600 credential
//     file. Tool lists follow the grants; guide search, topics, tool pages
//     and config check answer; confirmation codes gate a suspension.
//  4. Restricted users and cross-customer isolation over stdio.
//  5. Revocation and expiry (the controller is restarted around a stored
//     expiry change) end a running stdio session's access.
//  6. Remote: OAuth discovery from the 401, dynamic registration, PKCE and
//     consent through the console API, scoped tools, cross-customer
//     isolation, confirmation bound to the grant, user disable and grant
//     revocation.
//  7. Audit: credential and grant events exist; no secret (credential,
//     access or refresh token, password, confirmation code) appears in the
//     event log, the controller log or any stdio server's stderr.
//
// Set ERIDIAN_BIN to test a built binary (otherwise the test binary
// re-executes itself) and ERIDIAN_EVIDENCE_DIR to keep evidence.json and
// the logs.
func TestMCPEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a controller process and several MCP server processes")
	}
	if runtime.GOOS == "windows" {
		t.Skip("controller is Linux-only")
	}
	rec := &recorder{t: t, start: time.Now(), last: time.Now(),
		ev: evidence{Schema: "eridian.mcp_evidence/v1", StartedAt: time.Now().UTC(),
			Platform: runtime.GOOS + "/" + runtime.GOARCH, Metrics: map[string]any{}, Hosts: map[string]string{}}}
	root := t.TempDir()
	evDir := testEnv("EVIDENCE_DIR")
	bin, extraEnv := testEnv("BIN"), []string(nil)
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		bin, extraEnv = self, []string{execEnv + "=1"}
		rec.ev.Binary = "test binary re-executed as eridian (cli.Main)"
	} else {
		bin, _ = filepath.Abs(bin)
		rec.ev.Binary = bin
	}

	hd := filepath.Join(root, "controller")
	ctl := &host{name: "controller", bin: bin, cfg: filepath.Join(hd, "etc", "eridian.json"),
		data: filepath.Join(hd, "var", "lib", "eridian"), logPath: filepath.Join(root, "controller.log")}
	home := filepath.Join(root, "workstation")
	for _, d := range []string{filepath.Dir(ctl.cfg), filepath.Join(hd, "home"), filepath.Join(home, ".config", "eridian")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ctl.env = append([]string{"HOME=" + filepath.Join(hd, "home"), "PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir()}, extraEnv...)

	var stderrMu sync.Mutex
	var stderrs []*logBuf // every stdio server's stderr, checked for secrets
	var secrets []string  // every secret seen, never to be logged
	addSecret := func(s ...string) { secrets = append(secrets, s...) }
	const password = "correct horse battery staple"
	addSecret(password)

	defer func() {
		ctl.stop(true)
		rec.ev.Passed = !t.Failed()
		if t.Failed() {
			b, _ := os.ReadFile(ctl.logPath)
			if len(b) > 12000 {
				b = b[len(b)-12000:]
			}
			t.Logf("---- controller log (tail) ----\n%s", b)
		}
		if evDir == "" {
			return
		}
		os.MkdirAll(evDir, 0o755)
		b, _ := json.MarshalIndent(rec.ev, "", "  ")
		os.WriteFile(filepath.Join(evDir, "evidence.json"), append(b, '\n'), 0o644)
		if b, err := os.ReadFile(ctl.logPath); err == nil {
			os.WriteFile(filepath.Join(evDir, "controller.log"), b, 0o644)
		}
	}()

	// ---- 1. Controller with the remote endpoint ---------------------------
	apiAddr, nodeListen := freePort(t), freePort(t)
	base := "http://" + apiAddr
	cfgDoc := map[string]any{"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": ctl.data,
		"controller": map[string]any{"listen": apiAddr, "node_listen": nodeListen, "public_url": base,
			"mcp": map[string]any{"enabled": true}}}
	b, _ := json.MarshalIndent(cfgDoc, "", "  ")
	if err := os.WriteFile(ctl.cfg, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := ctl.cli(t, "config", "validate", "--config", ctl.cfg, "--json"); code != 0 {
		t.Fatalf("config validate: %d %s %s", code, out, errOut)
	}
	waitHealthz := func() {
		waitFor(t, "controller /healthz", 30*time.Second, func() (bool, string) {
			res, err := http.Get(base + "/healthz")
			if err != nil {
				return false, err.Error()
			}
			res.Body.Close()
			return res.StatusCode == 200, res.Status
		})
	}
	ctl.start(t)
	waitHealthz()
	rec.ev.Hosts["controller"] = "roles=controller api=" + apiAddr + " public_url=" + base + " controller.mcp.enabled=true"

	newAPI := func() *api {
		jar, _ := cookiejar.New(nil)
		return &api{t: t, base: base, hc: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
	}
	owner := newAPI()
	var tok []byte
	waitFor(t, "bootstrap token", 10*time.Second, func() (bool, string) {
		tok, _ = os.ReadFile(filepath.Join(ctl.data, "controller", "bootstrap-token"))
		return len(strings.TrimSpace(string(tok))) > 0, "no token yet"
	})
	var sess apiv1.Session
	owner.must(201, "POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: "owner@example.test", DisplayName: "Owner", Password: password}, &sess, nil)
	owner.csrf = sess.CSRFToken
	ownerID := sess.User.ID

	newCustomer := func(name, domain string) apiv1.Customer {
		var c apiv1.Customer
		owner.must(201, "POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: name,
			Email: "ops@" + domain, Domains: []string{domain}, ShareIDs: []string{}, Quota: apiv1.CustomerQuota{Action: apiv1.QuotaAdvisory}}, &c, nil)
		return c
	}
	custA, custB := newCustomer("Acme", "acme.example.test"), newCustomer("Bravo", "bravo.example.test")

	invite := func(email string, role apiv1.UserRole, scope apiv1.UserScope, ids ...string) (*api, string) {
		var inv apiv1.TeamInvitation
		owner.must(201, "POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
			Email: email, Role: role, Scope: scope, CustomerIDs: ids}, &inv, nil)
		addSecret(inv.Token)
		a := newAPI()
		var s apiv1.Session
		a.must(201, "POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
			Token: inv.Token, Password: password}, &s, nil)
		a.csrf = s.CSRFToken
		return a, s.User.ID
	}
	opA, opAID := invite("op-a@example.test", apiv1.UserOperator, apiv1.ScopeCustomers, custA.ID)
	viewerA, viewerAID := invite("viewer-a@example.test", apiv1.UserViewer, apiv1.ScopeCustomers, custA.ID)
	infraOp, infraOpID := invite("op@example.test", apiv1.UserOperator, apiv1.ScopeInfrastructure)
	rec.step("controller-ready", "controller process on %s with controller.mcp.enabled; owner, customers %s (Acme) and %s (Bravo); "+
		"operator and viewer scoped to Acme; infrastructure operator", apiAddr, custA.ID, custB.ID)

	// ---- 2. Credentials the console way -----------------------------------
	createCred := func(a *api, name string, days int, perms ...string) apiv1.APICredentialSecret {
		t.Helper()
		var out apiv1.APICredentialSecret
		a.must(201, "POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
			Name: name, Permissions: perms, ExpiresInDays: days, Password: password}, &out, nil)
		if !strings.HasPrefix(out.Token, apiv1.APICredentialTokenPrefix) || out.Credential.State != apiv1.APICredentialActive {
			t.Fatalf("credential %s: %+v", name, out.Credential)
		}
		addSecret(out.Token)
		return out
	}
	if code, body, _, _ := owner.call("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
		Name: "bad", Password: "wrong password"}, nil); code < 400 || code >= 500 {
		t.Fatalf("create with wrong password: %d %s", code, body)
	}
	// A credential cannot exceed its owner: the viewer may not grant edit.
	if code, body, _, _ := viewerA.call("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
		Name: "too much", Permissions: []string{"customer.edit"}, Password: password}, nil); code != 403 && code != 400 {
		t.Fatalf("viewer granting customer.edit: %d %s", code, body)
	}
	ownerCred := createCred(owner, "laptop agent", 30, "cluster.read", "customer.read", "customer.edit", "service.read")
	var list apiv1.Page[apiv1.APICredential]
	_, lb, _, _ := owner.call("GET", "/api/v1/me/api-credentials", nil, nil)
	if json.Unmarshal(lb, &list) != nil || len(list.Items) != 1 || strings.Contains(string(lb), ownerCred.Token) {
		t.Fatalf("credential list: %s", lb)
	}
	// Credentials cannot manage credentials or reach session routes.
	bearer := func(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }
	if code, _, _, _ := owner.call("GET", "/api/v1/me/api-credentials", nil, bearer(ownerCred.Token)); code != 401 && code != 403 {
		t.Fatalf("credential listing credentials: %d", code)
	}
	rec.step("credentials-created", "owner credential %s (hint %s, 30 days, 4 grants); wrong password refused; viewer cannot grant customer.edit; "+
		"list never carries the secret; a bearer credential cannot list credentials", ownerCred.Credential.ID, ownerCred.Credential.Hint)

	// ---- 3. stdio as the shipped samples configure it ---------------------
	writeCredFile := func(name, token string) string {
		p := filepath.Join(home, ".config", "eridian", name)
		if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stdio := func(file, credFile string) *mcp.ClientSession {
		t.Helper()
		lb := &logBuf{}
		stderrMu.Lock()
		stderrs = append(stderrs, lb)
		stderrMu.Unlock()
		return stdioFromSample(t, bin, extraEnv, home, file, base, credFile, lb)
	}

	ownerStdio := stdio("claude-desktop-stdio.json", writeCredFile("mcp.credential", ownerCred.Token))
	names := toolNamesOf(t, ownerStdio)
	for _, want := range []string{"eridian_identity", "eridian_status", "eridian_help", "eridian_config_check", "eridian_fleet_list",
		"eridian_customers", "eridian_customer_suspension", "eridian_delivery_services"} {
		if !slices.Contains(names, want) {
			t.Fatalf("owner stdio tools lack %s: %v", want, names)
		}
	}
	for _, hidden := range []string{"eridian_customer_create", "eridian_customer_delete", "eridian_fleet_action", "eridian_delivery_publish"} {
		if slices.Contains(names, hidden) {
			t.Fatalf("owner stdio lists %s without its grant", hidden)
		}
	}
	var ident mcpserver.IdentityOutput
	mustTool(t, ownerStdio, "eridian_identity", map[string]any{}, &ident)
	if ident.Credential.ID != ownerCred.Credential.ID || ident.Owner.ID != ownerID || ident.Owner.Scope != "infrastructure" ||
		len(ident.Credential.EffectivePermissions) != 4 || ident.Controller != base {
		t.Fatalf("identity: %+v", ident)
	}
	_, statusText := callToolText(t, ownerStdio, "eridian_status", map[string]any{})
	if !strings.Contains(statusText, ownerCred.Credential.ID) && !strings.Contains(statusText, "valid") {
		t.Fatalf("status: %s", statusText)
	}
	rec.step("stdio-connected", "`%s %s` from docs/mcp-clients/claude-desktop-stdio.json with a chmod 600 credential file: %d tools; "+
		"customer_create/delete, fleet_action and delivery_publish hidden (not granted); identity = %s owner, 4 effective permissions",
		"eridian", "mcp stdio", len(names), ident.Credential.ID)

	// A cluster reader can simulate a rule without edit or audit access.
	for _, hidden := range []string{"eridian_automation_rule_change", "eridian_automation_approval_change", "eridian_config_retry_reachable", "eridian_events"} {
		if slices.Contains(names, hidden) {
			t.Fatalf("owner stdio lists %s without its grant", hidden)
		}
	}
	var draft struct {
		DryRun apiv1.AutomationDryRun `json:"dry_run"`
	}
	mustTool(t, ownerStdio, "eridian_automation_rules", map[string]any{"action": "dry_run_draft", "rule": map[string]any{
		"name": "Failing links", "enabled": true, "condition": "link_failing", "action": "alert", "scope": map[string]any{},
	}}, &draft)
	if draft.DryRun.Schema != apiv1.SchemaAutomationDryRun || draft.DryRun.RuleID != "" {
		t.Fatalf("unsaved automation rule: %+v", draft)
	}

	// Guide: search, topic, key, tool page, resource and config check.
	type helpOut struct {
		Kind   string `json:"kind"`
		Found  bool   `json:"found"`
		Search *struct {
			Hits []struct {
				ID string `json:"id"`
			} `json:"hits"`
		} `json:"search"`
		Tool *struct {
			Available bool     `json:"available"`
			Missing   []string `json:"missing"`
		} `json:"tool"`
		Key *struct {
			Key string `json:"key"`
		} `json:"key"`
	}
	var help helpOut
	hitIDs := func() []string {
		var ids []string
		if help.Search != nil {
			for _, h := range help.Search.Hits {
				ids = append(ids, h.ID)
			}
		}
		return ids
	}
	mustTool(t, ownerStdio, "eridian_help", map[string]any{"query": "connect claude with an api credential"}, &help)
	if help.Kind != "search" || !slices.Contains(hitIDs(), "mcp-stdio-setup") {
		t.Fatalf("guide search: %+v %v", help, hitIDs())
	}
	searchHits := hitIDs()
	help = helpOut{}
	mustTool(t, ownerStdio, "eridian_help", map[string]any{"tool": "eridian_customer_create"}, &help)
	if help.Tool == nil || help.Tool.Available || !slices.Contains(help.Tool.Missing, "customer.manage") {
		t.Fatalf("tool page for an ungranted tool: %+v", help.Tool)
	}
	help = helpOut{}
	mustTool(t, ownerStdio, "eridian_help", map[string]any{"tool": "eridian_customer_suspension"}, &help)
	if help.Tool == nil || !help.Tool.Available {
		t.Fatalf("tool page for a granted tool: %+v", help.Tool)
	}
	help = helpOut{}
	mustTool(t, ownerStdio, "eridian_help", map[string]any{"key": "controller.mcp.enabled"}, &help)
	if !help.Found || help.Key == nil || help.Key.Key != "controller.mcp.enabled" {
		t.Fatalf("config key: %+v", help)
	}
	// Card PD4/PD6: the remote-setup topic uses a private console name (the
	// controller need not be public); the stdio topic a public one.
	for uri, host := range map[string]string{"eridian://guide/topics/mcp-stdio-setup": "eridian.example.net",
		"eridian://guide/topics/mcp-remote-setup": "eridian.corp.internal"} {
		rr, err := ownerStdio.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
		if err != nil || len(rr.Contents) == 0 || !strings.Contains(rr.Contents[0].Text, host) {
			t.Fatalf("resource %s: %v", uri, err)
		}
	}
	// Config accuracy: the running controller's own file explains as valid
	// with the remote endpoint on; a broken one lists the same problem
	// `eridian config validate` reports.
	var rep struct {
		Valid    bool `json:"valid"`
		Problems []struct {
			Key     string `json:"key"`
			Message string `json:"message"`
		} `json:"problems"`
		Values []struct {
			Key       string `json:"key"`
			Source    string `json:"source"`
			Effective string `json:"effective"`
		} `json:"values"`
	}
	mustTool(t, ownerStdio, "eridian_config_check", map[string]any{"document": cfgDoc}, &rep)
	effective := map[string]string{}
	for _, v := range rep.Values {
		effective[v.Key] = v.Source + "=" + v.Effective
	}
	if !rep.Valid || effective["controller.mcp.enabled"] != "file=true" || effective["controller.mcp.access_token_ttl"] != "default=1h0m0s" &&
		effective["controller.mcp.access_token_ttl"] != "default=1h" {
		t.Fatalf("config check of the running config: valid=%v problems=%v mcp.enabled=%q ttl=%q", rep.Valid, rep.Problems,
			effective["controller.mcp.enabled"], effective["controller.mcp.access_token_ttl"])
	}
	exampleDoc := map[string]any{}
	if b, err := os.ReadFile(filepath.Join("..", "..", "docs", "examples", "mcp", "controller.json")); err != nil || json.Unmarshal(b, &exampleDoc) != nil {
		t.Fatalf("docs/examples/mcp/controller.json: %v", err)
	}
	rep.Valid = false
	mustTool(t, ownerStdio, "eridian_config_check", map[string]any{"document": exampleDoc}, &rep)
	if !rep.Valid {
		t.Fatalf("docs/examples/mcp/controller.json explains as invalid: %+v", rep.Problems)
	}
	broken := map[string]any{"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": ctl.data,
		"controller": map[string]any{"listen": apiAddr, "mcp": map[string]any{"enabled": true}}}
	mustTool(t, ownerStdio, "eridian_config_check", map[string]any{"document": broken}, &rep)
	brokenPath := filepath.Join(hd, "etc", "broken.json")
	b, _ = json.Marshal(broken)
	os.WriteFile(brokenPath, b, 0o600)
	code, vOut, vErr := ctl.cli(t, "config", "validate", "--config", brokenPath, "--json")
	if rep.Valid || len(rep.Problems) == 0 || code == 0 {
		t.Fatalf("mcp without public_url: check valid=%v problems=%v; validate exit %d %s %s", rep.Valid, rep.Problems, code, vOut, vErr)
	}
	for _, p := range rep.Problems {
		if !strings.Contains(vOut+vErr, p.Key) {
			t.Fatalf("config check problem %+v not reported by `config validate`: %s %s", p, vOut, vErr)
		}
	}
	rec.step("guide", "search %q -> %v; tool page customer_create unavailable (missing customer.manage), suspension available; "+
		"key controller.mcp.enabled; both setup resources; config check: running config valid with mcp.enabled=file=true, "+
		"docs/examples/mcp/controller.json valid, mcp without public_url invalid like `config validate` (%d problems)",
		"connect claude with an api credential", searchHits, len(rep.Problems))

	// Customers and the confirmation protocol.
	var custPage mcpserver.Page[apiv1.Customer]
	mustTool(t, ownerStdio, "eridian_customers", map[string]any{}, &custPage)
	if len(custPage.Items) != 2 {
		t.Fatalf("owner customers: %+v", custPage.Items)
	}
	type change struct {
		Applied      bool                    `json:"applied"`
		Impact       struct{ Action string } `json:"impact"`
		Confirmation *struct {
			Code string `json:"code"`
		} `json:"confirmation"`
		Result *apiv1.Customer `json:"result"`
	}
	suspend := map[string]any{"customer_id": custA.ID, "suspended": true, "reason": "e2e abuse report"}
	var pv change
	mustTool(t, ownerStdio, "eridian_customer_suspension", suspend, &pv)
	if pv.Applied || pv.Confirmation == nil || !strings.HasPrefix(pv.Confirmation.Code, "mcf1.") {
		t.Fatalf("suspension preview: %+v", pv)
	}
	stdioCode := pv.Confirmation.Code
	addSecret(stdioCode)
	if cu := getCustomer(owner, custA.ID); cu.Suspended {
		t.Fatal("preview suspended the customer")
	}
	for name, args := range map[string]map[string]any{
		"forged":  withArg(suspend, "confirm", "mcf1.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"),
		"changed": withArg(withArg(suspend, "reason", "different"), "confirm", stdioCode),
	} {
		e := toolErr(t, ownerStdio, "eridian_customer_suspension", args)
		if e.Error.Field != "confirm" || e.Error.Details["reason"] == "" {
			t.Fatalf("%s confirmation: %+v", name, e)
		}
	}
	var applied change
	mustTool(t, ownerStdio, "eridian_customer_suspension", withArg(suspend, "confirm", stdioCode), &applied)
	if !applied.Applied || applied.Result == nil || !applied.Result.Suspended || !getCustomer(owner, custA.ID).Suspended {
		t.Fatalf("confirmed suspension: %+v", applied)
	}
	if e := toolErr(t, ownerStdio, "eridian_customer_suspension", withArg(suspend, "confirm", stdioCode)); e.Error.Code == "" {
		t.Fatal("reused confirmation accepted")
	}
	// Lifting a suspension needs customer.manage, which this credential
	// lacks even though its owner holds it.
	e := toolErr(t, ownerStdio, "eridian_customer_suspension", map[string]any{"customer_id": custA.ID, "suspended": false})
	if e.Error.Code != apiv1.CodePermissionDenied || e.Error.Details["reason"] != "missing_permission" || e.Error.Details["permission"] != "customer.manage" {
		t.Fatalf("resume without customer.manage: %+v", e)
	}
	cu := getCustomer(owner, custA.ID)
	owner.must(200, "POST", "/api/v1/customers/"+custA.ID+"/suspension", apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension},
		nil, map[string]string{"If-Match": apiv1.ETag(cu.Revision)})
	rec.step("confirmation", "suspension preview changed nothing and issued a code; forged and argument-changed codes refused (field confirm); "+
		"the code applied once; reuse refused; resume refused for lack of customer.manage (permission_denied); resumed in the console API")

	// DNS tools (contract v48, card D7) over stdio against the real
	// controller: a hosted domain, a change set with preview and
	// confirmation, paging, export then import as a no-op, history and
	// undo preview, the guide topics, delete after confirmation. No DNS
	// query leaves the host (the delegation and move checks are covered by
	// internal/mcpdns with a fake DNS).
	dnsCred := createCred(owner, "dns agent", 1, "dns.read", "dns.edit")
	dnsStdio := stdio("claude-desktop-stdio.json", writeCredFile("dns.credential", dnsCred.Token))
	dnsNames := toolNamesOf(t, dnsStdio)
	for _, want := range []string{"eridian_dns_domains", "eridian_dns_domain_change", "eridian_dns_records", "eridian_dns_changes",
		"eridian_dns_history", "eridian_dns_import", "eridian_dns_zonefile", "eridian_dns_delegation", "eridian_dns_delegation_check", "eridian_dns_nameservers"} {
		if !slices.Contains(dnsNames, want) {
			t.Fatalf("dns stdio tools lack %s: %v", want, dnsNames)
		}
	}
	if slices.Contains(dnsNames, "eridian_dns_nameserver_change") || slices.Contains(names, "eridian_dns_records") {
		t.Fatal("DNS tools listed without their grants")
	}
	type dnsChange struct {
		Applied      bool `json:"applied"`
		Confirmation *struct {
			Code string `json:"code"`
		} `json:"confirmation"`
		Result json.RawMessage `json:"result"`
		Next   string          `json:"next"`
	}
	dnsCall := func(name string, args map[string]any) dnsChange {
		t.Helper()
		var c dnsChange // fresh: a decode keeps fields absent from the answer
		mustTool(t, dnsStdio, name, args, &c)
		return c
	}
	dc := dnsCall("eridian_dns_domain_change", map[string]any{"action": "create", "fields": map[string]any{"name": "dns-e2e.example.test", "backend": "eridian"}})
	var dom apiv1.DNSDomain
	if !dc.Applied || json.Unmarshal(dc.Result, &dom) != nil || dom.ID == "" {
		t.Fatalf("dns domain create: %+v", dc)
	}
	var sets []map[string]any
	for i := range 60 {
		sets = append(sets, map[string]any{"op": "upsert", "name": fmt.Sprintf("h%02d", i), "type": "A", "values": []string{fmt.Sprintf("192.0.2.%d", i+1)}})
	}
	sets = append(sets, map[string]any{"op": "upsert", "name": "@", "type": "TXT", "values": []string{"v=spf1 -all"}})
	chg := map[string]any{"domain": "dns-e2e.example.test", "changes": sets, "comment": "e2e"}
	dc = dnsCall("eridian_dns_changes", chg)
	if dc.Applied || dc.Confirmation == nil {
		t.Fatalf("dns change preview: %+v", dc)
	}
	var recs struct {
		Items []apiv1.DNSRecordSet `json:"items"`
		Total int                  `json:"total"`
	}
	mustTool(t, dnsStdio, "eridian_dns_records", map[string]any{"domain": dom.ID, "type": "A"}, &recs)
	if recs.Total != 0 {
		t.Fatalf("dns preview wrote records: %+v", recs)
	}
	dc = dnsCall("eridian_dns_changes", withArg(chg, "confirm", dc.Confirmation.Code))
	if !dc.Applied || !strings.Contains(dc.Next, "history entry 1") {
		t.Fatalf("dns change apply: %+v", dc)
	}
	var page struct {
		Items   []apiv1.DNSRecordSet `json:"items"`
		Total   int                  `json:"total"`
		HasMore bool                 `json:"has_more"`
		Notice  string               `json:"notice"`
	}
	mustTool(t, dnsStdio, "eridian_dns_records", map[string]any{"domain": dom.ID, "limit": 20}, &page)
	if len(page.Items) != 20 || !page.HasMore || page.Total < 61 || page.Notice == "" {
		t.Fatalf("dns records page: %d of %d, more %v", len(page.Items), page.Total, page.HasMore)
	}
	var zf struct {
		Text       string `json:"text"`
		NextOffset int    `json:"next_offset"`
	}
	mustTool(t, dnsStdio, "eridian_dns_zonefile", map[string]any{"domain": dom.ID, "max_bytes": 2097152}, &zf)
	if zf.NextOffset != 0 || !strings.Contains(zf.Text, "h59") {
		t.Fatalf("dns export: %d bytes, next %d", len(zf.Text), zf.NextOffset)
	}
	dc = dnsCall("eridian_dns_import", map[string]any{"domain": dom.ID, "source": "zonefile", "content": zf.Text})
	if dc.Applied || dc.Confirmation != nil {
		t.Fatalf("re-importing the export changed something: applied %v, next %q", dc.Applied, dc.Next)
	}
	var hist struct {
		Items []apiv1.DNSHistoryEntry `json:"items"`
		Undo  *apiv1.DNSChangePreview `json:"undo"`
	}
	mustTool(t, dnsStdio, "eridian_dns_history", map[string]any{"domain": dom.ID}, &hist)
	if len(hist.Items) != 1 || hist.Items[0].Seq != 1 {
		t.Fatalf("dns history: %+v", hist.Items)
	}
	mustTool(t, dnsStdio, "eridian_dns_history", map[string]any{"domain": dom.ID, "action": "undo_preview", "seq": 1}, &hist)
	if hist.Undo == nil || hist.Undo.ChangeSet == nil || len(hist.Undo.ChangeSet.Changes) != 61 {
		t.Fatalf("dns undo preview: %+v", hist.Undo)
	}
	var dhelp struct {
		Found  bool `json:"found"`
		Search *struct {
			Hits []struct {
				ID string `json:"id"`
			} `json:"hits"`
		} `json:"search"`
	}
	mustTool(t, dnsStdio, "eridian_help", map[string]any{"topic": "dns-hosting"}, &dhelp)
	if !dhelp.Found {
		t.Fatal("guide topic dns-hosting not found")
	}
	mustTool(t, dnsStdio, "eridian_help", map[string]any{"query": "port 53 address already in use systemd-resolved"}, &dhelp)
	if dhelp.Search == nil || len(dhelp.Search.Hits) == 0 || !slices.ContainsFunc(dhelp.Search.Hits, func(h struct {
		ID string `json:"id"`
	}) bool {
		return h.ID == "troubleshoot-dns"
	}) {
		t.Fatalf("guide search for port 53: %+v", dhelp.Search)
	}
	del := map[string]any{"action": "delete", "domain": dom.ID}
	dc = dnsCall("eridian_dns_domain_change", del)
	if dc.Applied || dc.Confirmation == nil {
		t.Fatalf("dns delete preview: %+v", dc)
	}
	dc = dnsCall("eridian_dns_domain_change", withArg(del, "confirm", dc.Confirmation.Code))
	var doms struct {
		Items []apiv1.DNSDomain `json:"items"`
	}
	mustTool(t, dnsStdio, "eridian_dns_domains", map[string]any{}, &doms)
	if !dc.Applied || len(doms.Items) != 0 {
		t.Fatalf("dns delete: %+v, left %+v", dc, doms.Items)
	}
	rec.step("dns", "credential with dns.read+dns.edit over stdio: %d tools, nameserver switch hidden (no cluster.edit); hosted domain %s created; "+
		"61-set change previewed (nothing written), confirmed as history entry 1; records paged 20 of %d; export re-imported as a no-op; "+
		"undo preview reverses 61 sets; guide topic dns-hosting and search -> troubleshoot-dns; delete applied only with its code",
		len(dnsNames), dom.ID, page.Total)

	// Site delivery mode (contract v51, package S4) over stdio against the
	// real controller: a draft of a site service with every delivery field
	// and host_from_client, its preview (site mode is refused by field until
	// the edge step is built), the site DNS tools and the guide topic.
	siteCred := createCred(owner, "site agent", 1, "service.read", "service.edit")
	siteStdio := stdio("claude-desktop-stdio.json", writeCredFile("site.credential", siteCred.Token))
	siteNames := toolNamesOf(t, siteStdio)
	for _, want := range []string{"eridian_delivery_draft_save", "eridian_delivery_site_dns", "eridian_delivery_site_dns_change"} {
		if !slices.Contains(siteNames, want) {
			t.Fatalf("site stdio tools lack %s: %v", want, siteNames)
		}
	}
	if !slices.Contains(names, "eridian_delivery_site_dns") || slices.Contains(names, "eridian_delivery_site_dns_change") {
		t.Fatal("site DNS tools do not follow the owner credential's grants (service.read only)")
	}
	var siteDraft struct {
		Draft   apiv1.ServiceDraft   `json:"draft"`
		Preview apiv1.ServicePreview `json:"preview"`
		Notes   []string             `json:"notes"`
	}
	mustTool(t, siteStdio, "eridian_delivery_draft_save", map[string]any{"name": "app", "domains": []string{"app.example.test"},
		"path_prefix": "/", "listeners": []string{"http"}, "origin_kind": "proxy",
		"endpoints": []any{map[string]any{"name": "app", "kind": "upstream", "url": "https://origin.example.test", "host_from_client": true}},
		"cache":     map[string]any{"default_ttl_seconds": 0},
		"delivery":  map[string]any{"mode": "site", "max_body_bytes": 8 << 20, "dns": map[string]any{"provider_id": apiv1.NewID(apiv1.PrefixDNSProvider), "ttl": 60}}},
		&siteDraft)
	sd := siteDraft.Draft.Spec.Delivery
	if sd == nil || sd.Mode != apiv1.DeliverySite || sd.MaxBodyBytes != 8<<20 || sd.DNS == nil || sd.DNS.TTL != 60 ||
		len(siteDraft.Draft.Spec.Origin.Endpoints) != 1 || !siteDraft.Draft.Spec.Origin.Endpoints[0].HostFromClient {
		t.Fatalf("site draft spec: %+v", siteDraft.Draft.Spec)
	}
	siteGate := "site mode accepted by the preview (edge step built)"
	for _, p := range siteDraft.Preview.Problems {
		if p.Field == "delivery.mode" {
			if p.Severity != apiv1.SeverityError || p.Details["feature"] != string(apiv1.FeatureSite) {
				t.Fatalf("site preview problem: %+v", p)
			}
			siteGate = "preview refuses site mode by field delivery.mode (feature site_delivery not built yet)"
		}
	}
	if !slices.ContainsFunc(siteDraft.Notes, func(n string) bool { return strings.Contains(n, "site mode") }) {
		t.Fatalf("site draft notes: %v", siteDraft.Notes)
	}
	draftID := siteDraft.Draft.ID
	siteDraft.Draft, siteDraft.Notes = apiv1.ServiceDraft{}, nil // fresh: a decode keeps fields absent from the answer
	mustTool(t, siteStdio, "eridian_delivery_draft_save", map[string]any{"draft_id": draftID, "clear": []string{"delivery.dns"}}, &siteDraft)
	if sd := siteDraft.Draft.Spec.Delivery; sd == nil || sd.DNS != nil || sd.Mode != apiv1.DeliverySite {
		t.Fatalf("site draft after clear delivery.dns: %+v", sd)
	}
	if e := toolErr(t, siteStdio, "eridian_delivery_draft_save", map[string]any{"draft_id": siteDraft.Draft.ID,
		"delivery": map[string]any{"mode": "stream"}}); e.Error.Code != apiv1.CodeInvalidArgument || !strings.HasPrefix(e.Error.Field, "delivery") {
		t.Fatalf("unknown delivery mode: %+v", e.Error)
	}
	// No such service: not_found from the controller (also before package
	// S3 registers the route).
	if e := toolErr(t, siteStdio, "eridian_delivery_site_dns", map[string]any{"service_id": apiv1.NewID(apiv1.PrefixService)}); e.Error.Code != apiv1.CodeNotFound {
		t.Fatalf("site DNS of a missing service: %+v", e.Error)
	}
	var shelp struct {
		Found bool `json:"found"`
	}
	mustTool(t, siteStdio, "eridian_help", map[string]any{"topic": "site-mode"}, &shelp)
	if !shelp.Found {
		t.Fatal("guide topic site-mode not found")
	}
	rec.step("site-mode", "credential with service.read+service.edit over stdio: site draft %s with delivery mode site, 8 MiB body limit, "+
		"site DNS and host_from_client stored as sent; %s; clear delivery.dns kept site mode; unknown mode refused by field; "+
		"eridian_delivery_site_dns of a missing service not_found; site DNS change hidden from the service.read-only owner credential; "+
		"guide topic site-mode", siteDraft.Draft.ID, siteGate)

	// ---- 4. Restricted users and customer isolation over stdio ------------
	opACred := createCred(opA, "acme agent", 7, "customer.read", "customer.edit", "service.read")
	viewerCred := createCred(viewerA, "acme viewer", 1)
	opAStdio := stdio("vscode-stdio.json", writeCredFile("op-a.credential", opACred.Token))
	viewerStdio := stdio("claude-desktop-stdio.json", writeCredFile("viewer-a.credential", viewerCred.Token))
	opNames, viewerNames := toolNamesOf(t, opAStdio), toolNamesOf(t, viewerStdio)
	for _, n := range []string{"eridian_fleet_list", "eridian_share_list", "eridian_customer_create"} {
		if slices.Contains(opNames, n) || slices.Contains(viewerNames, n) {
			t.Fatalf("customer-scoped sessions list infrastructure tool %s", n)
		}
	}
	if !slices.Contains(opNames, "eridian_customer_suspension") || slices.Contains(viewerNames, "eridian_customer_suspension") {
		t.Fatalf("scoped tools: operator %v viewer %v", opNames, viewerNames)
	}
	for who, cs := range map[string]*mcp.ClientSession{"operator": opAStdio, "viewer": viewerStdio} {
		var pg mcpserver.Page[apiv1.Customer]
		mustTool(t, cs, "eridian_customers", map[string]any{}, &pg)
		if len(pg.Items) != 1 || pg.Items[0].ID != custA.ID {
			t.Fatalf("%s sees customers %+v", who, pg.Items)
		}
		if e := toolErr(t, cs, "eridian_customer", map[string]any{"customer_id": custB.ID}); e.Error.Code != apiv1.CodeNotFound &&
			e.Error.Code != apiv1.CodePermissionDenied {
			t.Fatalf("%s reads other customer: %+v", who, e)
		}
		// A hidden tool called anyway is unknown to this session.
		if r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "eridian_fleet_list", Arguments: map[string]any{}}); err == nil && !r.IsError {
			t.Fatalf("%s called fleet_list", who)
		}
	}
	if e := toolErr(t, opAStdio, "eridian_customer_suspension", map[string]any{"customer_id": custB.ID, "suspended": true}); e.Error.Code != apiv1.CodeNotFound &&
		e.Error.Code != apiv1.CodePermissionDenied {
		t.Fatalf("operator suspends other customer: %+v", e)
	}
	// The owner's code is bound to the owner's credential.
	var opPv change
	mustTool(t, opAStdio, "eridian_customer_suspension", suspend, &opPv)
	if opPv.Confirmation == nil {
		t.Fatalf("operator preview: %+v", opPv)
	}
	addSecret(opPv.Confirmation.Code)
	mustTool(t, ownerStdio, "eridian_customer_suspension", suspend, &pv)
	addSecret(pv.Confirmation.Code)
	if e := toolErr(t, opAStdio, "eridian_customer_suspension", withArg(suspend, "confirm", pv.Confirmation.Code)); e.Error.Field != "confirm" {
		t.Fatalf("owner's code used by the operator: %+v", e)
	}
	rec.step("isolation-stdio", "Acme-scoped operator (vscode-stdio.json) and viewer see only %s; reading or suspending %s refused; "+
		"infrastructure tools hidden and refused; viewer has no write tools; another credential's confirmation code refused", custA.ID, custB.ID)

	// Demoting the operator takes effect on the next call.
	var opUser apiv1.User
	h := owner.must(200, "GET", "/api/v1/users/"+opAID, nil, &opUser, nil)
	owner.must(200, "PUT", "/api/v1/users/"+opAID, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate, DisplayName: opUser.DisplayName,
		Role: apiv1.UserViewer, Scope: apiv1.ScopeCustomers, CustomerIDs: []string{custA.ID}, Status: apiv1.UserActive},
		nil, map[string]string{"If-Match": h.Get("ETag")})
	// The controller refuses at once, even with a code issued before the
	// demotion (the stdio tool list follows within a minute or on identity).
	if e := toolErr(t, opAStdio, "eridian_customer_suspension", withArg(suspend, "confirm", opPv.Confirmation.Code)); e.Error.Code != apiv1.CodePermissionDenied {
		t.Fatalf("demoted operator applying: %+v", e)
	}
	if getCustomer(owner, custA.ID).Suspended {
		t.Fatal("demoted operator suspended the customer")
	}
	mustTool(t, opAStdio, "eridian_identity", map[string]any{}, &ident)
	if slices.Contains(ident.Credential.EffectivePermissions, "customer.edit") || len(ident.Warnings) == 0 {
		t.Fatalf("demoted identity: %+v", ident)
	}
	if slices.Contains(toolNamesOf(t, opAStdio), "eridian_customer_suspension") {
		t.Fatal("demoted operator still lists the suspension tool after identity refresh")
	}
	rec.step("demotion", "operator demoted to viewer: applying a code issued before the demotion refused by the controller (permission_denied); "+
		"identity drops customer.edit and warns; tool list no longer has the suspension tool")

	// ---- 5. Revocation and expiry -----------------------------------------
	owner.must(204, "DELETE", "/api/v1/me/api-credentials/"+ownerCred.Credential.ID, nil, nil, nil)
	if e := toolErr(t, ownerStdio, "eridian_customers", map[string]any{}); e.Error.Code != apiv1.CodeUnauthenticated {
		t.Fatalf("revoked credential: %+v", e)
	}
	_, statusText = callToolText(t, ownerStdio, "eridian_status", map[string]any{})
	if !strings.Contains(strings.ToLower(statusText), "revoked") && !strings.Contains(strings.ToLower(statusText), "rejected") {
		t.Fatalf("status after revocation: %s", statusText)
	}
	rec.step("revocation", "owner credential revoked in the console API: the running stdio server's next call is unauthenticated; status explains")

	// Expiry: every credential lives at least a day, so the stored expiry
	// is moved into the past with the controller stopped.
	if code := ctl.stop(true); code != 0 {
		t.Fatalf("controller stop: exit %d", code)
	}
	st, err := store.Open(context.Background(), store.Path(ctl.data), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	err = st.Update(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE auth_api_credentials SET expires_at = ? WHERE id = ?`, time.Now().Add(-time.Minute).UnixNano(), viewerCred.Credential.ID)
		return err
	})
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	ctl.start(t)
	waitHealthz()
	if e := toolErr(t, viewerStdio, "eridian_customers", map[string]any{}); e.Error.Code != apiv1.CodeUnauthenticated {
		t.Fatalf("expired credential: %+v", e)
	}
	var vlist apiv1.Page[apiv1.APICredential]
	viewerA.must(200, "GET", "/api/v1/me/api-credentials", nil, &vlist, nil)
	if len(vlist.Items) != 1 || vlist.Items[0].State != apiv1.APICredentialExpired {
		t.Fatalf("viewer credential after expiry: %+v", vlist.Items)
	}
	rec.step("expiry", "viewer credential's expiry moved into the past with the controller stopped; after restart (sessions survive) "+
		"the still-running stdio server's call is unauthenticated and the console lists it expired")

	// ---- 6. Remote MCP with OAuth -----------------------------------------
	res, err := http.Post(base+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	www := res.Header.Get("WWW-Authenticate")
	if res.StatusCode != 401 || !strings.Contains(www, `resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("anonymous /mcp: %d %q", res.StatusCode, www)
	}
	// An API credential is not an MCP token.
	infraCred := createCred(infraOp, "not for remote", 1)
	req, _ := http.NewRequest("POST", base+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+infraCred.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 401 {
		t.Fatalf("API credential on /mcp: %v %v", err, res)
	} else {
		res.Body.Close()
	}
	const redirect = "http://127.0.0.1:47129/callback"
	type remote struct {
		cs     *mcp.ClientSession
		oauth  *sdkauth.AuthorizationCodeHandler
		mu     sync.Mutex
		asks   int
		denied bool // consent refused from now on
	}
	connectRemote := func(u *api, name string, scopes ...string) *remote {
		t.Helper()
		r := &remote{}
		oh, err := sdkauth.NewAuthorizationCodeHandler(&sdkauth.AuthorizationCodeHandlerConfig{
			DynamicClientRegistrationConfig: &sdkauth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
				RedirectURIs: []string{redirect}, ClientName: name, TokenEndpointAuthMethod: "none",
				GrantTypes: []string{"authorization_code", "refresh_token"}}},
			RedirectURL: redirect,
			AuthorizationCodeFetcher: func(ctx context.Context, args *sdkauth.AuthorizationArgs) (*sdkauth.AuthorizationResult, error) {
				r.mu.Lock()
				r.asks++
				denied := r.denied
				r.mu.Unlock()
				if denied {
					return nil, errors.New("user is not approving again")
				}
				return consentAs(t, u, base, redirect, args.URL, scopes)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		r.oauth = oh
		cs, err := mcp.NewClient(&mcp.Implementation{Name: name, Version: "1"}, nil).Connect(context.Background(),
			&mcp.StreamableClientTransport{Endpoint: base + "/mcp", OAuthHandler: oh, MaxRetries: -1}, nil)
		if err != nil {
			t.Fatalf("%s connect: %v", name, err)
		}
		t.Cleanup(func() { cs.Close() })
		r.cs = cs
		if ts, err := oh.TokenSource(context.Background()); err == nil && ts != nil {
			if tk, err := ts.Token(); err == nil {
				addSecret(tk.AccessToken, tk.RefreshToken)
			}
		}
		return r
	}
	infraRemote := connectRemote(infraOp, "Infra agent", "customer.read", "customer.edit", "service.read")
	rNames := toolNamesOf(t, infraRemote.cs)
	if !slices.Contains(rNames, "eridian_customer_suspension") || slices.Contains(rNames, "eridian_fleet_list") ||
		slices.Contains(rNames, "eridian_customer_create") || !slices.Contains(rNames, "eridian_help") {
		t.Fatalf("remote tools for customer.read/edit + service.read: %v", rNames)
	}
	mustTool(t, infraRemote.cs, "eridian_customers", map[string]any{}, &custPage)
	if len(custPage.Items) != 2 {
		t.Fatalf("remote infra customers: %+v", custPage.Items)
	}
	help = helpOut{}
	mustTool(t, infraRemote.cs, "eridian_help", map[string]any{"query": "oauth consent remote"}, &help)
	if !slices.Contains(hitIDs(), "mcp-remote-setup") {
		t.Fatalf("remote guide search: %v", hitIDs())
	}
	var rpv change
	mustTool(t, infraRemote.cs, "eridian_customer_suspension", suspend, &rpv)
	if rpv.Confirmation == nil {
		t.Fatalf("remote preview: %+v", rpv)
	}
	addSecret(rpv.Confirmation.Code)
	// The stdio server's code means nothing to the controller.
	if e := toolErr(t, infraRemote.cs, "eridian_customer_suspension", withArg(suspend, "confirm", pv.Confirmation.Code)); e.Error.Field != "confirm" {
		t.Fatalf("stdio code on the remote endpoint: %+v", e)
	}
	viewerRemote := connectRemote(viewerA, "Acme viewer agent", "customer.read", "service.read")
	var vpg mcpserver.Page[apiv1.Customer]
	mustTool(t, viewerRemote.cs, "eridian_customers", map[string]any{}, &vpg)
	if len(vpg.Items) != 1 || vpg.Items[0].ID != custA.ID {
		t.Fatalf("remote scoped viewer customers: %+v", vpg.Items)
	}
	if e := toolErr(t, viewerRemote.cs, "eridian_customer", map[string]any{"customer_id": custB.ID}); e.Error.Code != apiv1.CodeNotFound &&
		e.Error.Code != apiv1.CodePermissionDenied {
		t.Fatalf("remote viewer reads other customer: %+v", e)
	}
	// A grant bound to one user cannot confirm another's change.
	if slices.Contains(toolNamesOf(t, viewerRemote.cs), "eridian_customer_suspension") {
		t.Fatal("remote viewer lists suspension")
	}
	mustTool(t, infraRemote.cs, "eridian_customer_suspension", withArg(suspend, "confirm", rpv.Confirmation.Code), &applied)
	if !applied.Applied || !getCustomer(owner, custA.ID).Suspended {
		t.Fatalf("remote confirmed suspension: %+v", applied)
	}
	rec.step("remote-oauth", "401 challenge names %s/.well-known/oauth-protected-resource/mcp; API credential refused on /mcp; SDK clients "+
		"registered dynamically, consented through the console API (PKCE, resource); infra grant lists 3-scope tools and both customers, "+
		"scoped viewer grant sees only %s; stdio code refused remotely; remote confirmation applied", base, custA.ID)

	// Grants on My account; revocation and user disable.
	var grants apiv1.Page[apiv1.MCPGrant]
	_, gb, _, _ := infraOp.call("GET", "/api/v1/me/mcp-grants", nil, nil)
	if json.Unmarshal(gb, &grants) != nil || len(grants.Items) != 1 || grants.Items[0].ClientName != "Infra agent" ||
		grants.Items[0].LastUsedAt == nil {
		t.Fatalf("grants: %s", gb)
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(string(gb), s) {
			t.Fatal("grant list carries a secret")
		}
	}
	infraRemote.mu.Lock()
	infraRemote.denied = true
	infraRemote.mu.Unlock()
	infraOp.must(204, "DELETE", "/api/v1/me/mcp-grants/"+grants.Items[0].ID, nil, nil, nil)
	if _, err := infraRemote.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "eridian_customers", Arguments: map[string]any{}}); err == nil {
		t.Fatal("revoked grant still calls tools")
	}
	viewerRemote.mu.Lock()
	viewerRemote.denied = true
	viewerRemote.mu.Unlock()
	var vUser apiv1.User
	vID := viewerAID
	h = owner.must(200, "GET", "/api/v1/users/"+vID, nil, &vUser, nil)
	owner.must(200, "PUT", "/api/v1/users/"+vID, apiv1.UserUpdate{Schema: apiv1.SchemaUserUpdate, DisplayName: vUser.DisplayName,
		Role: vUser.Role, Scope: vUser.Scope, CustomerIDs: vUser.CustomerIDs, Status: apiv1.UserDisabled},
		nil, map[string]string{"If-Match": h.Get("ETag")})
	r2, err := viewerRemote.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "eridian_customers", Arguments: map[string]any{}})
	if err == nil && !r2.IsError {
		t.Fatal("disabled user's grant still lists customers")
	}
	rec.step("remote-revoke", "grant listed on My account with last use and no token; revoking it ends the session (client refused re-consent); "+
		"disabling the viewer ends its grant's access; infra operator %s, owner %s", infraOpID, ownerID)

	// ---- 7. Audit and redaction -------------------------------------------
	var all []apiv1.Event
	var raw strings.Builder
	after := ""
	for range 50 {
		p := "/api/v1/events?limit=1000"
		if after != "" {
			p += "&after=" + after
		}
		_, eb, _, _ := owner.call("GET", p, nil, nil)
		raw.Write(eb)
		var pg apiv1.Page[apiv1.Event]
		if err := json.Unmarshal(eb, &pg); err != nil {
			t.Fatalf("events: %v %s", err, eb)
		}
		all = append(all, pg.Items...)
		if pg.NextCursor == "" {
			break
		}
		after = pg.NextCursor
	}
	types := map[string]int{}
	for _, ev := range all {
		types[ev.Type]++
	}
	for _, want := range []string{"api_credential.created", "api_credential.revoked", "mcp.client_registered", "mcp.grant_created", "mcp.grant_revoked"} {
		if types[want] == 0 {
			t.Errorf("no %s event (types %v)", want, types)
		}
	}
	ctlLog, _ := os.ReadFile(ctl.logPath)
	stderrMu.Lock()
	var stdioLogs strings.Builder
	for _, l := range stderrs {
		stdioLogs.WriteString(l.String())
	}
	stderrMu.Unlock()
	leaks := 0
	for _, s := range secrets {
		if len(s) < 8 {
			continue
		}
		for where, text := range map[string]string{"event log": raw.String(), "controller log": string(ctlLog), "stdio stderr": stdioLogs.String()} {
			if strings.Contains(text, s) {
				leaks++
				t.Errorf("%s contains a secret (%s…)", where, s[:6])
			}
		}
	}
	if !strings.Contains(stdioLogs.String(), "mcp_") {
		t.Error("stdio stderr has no audit request IDs")
	}
	rec.metric("events", len(all))
	rec.metric("secrets_checked", len(secrets))
	rec.step("audit", "%d events (%d credential created, %d revoked, %d grants created, %d revoked); %d secrets checked against the event log, "+
		"controller log and %d stdio stderr streams: %d leaks", len(all), types["api_credential.created"], types["api_credential.revoked"],
		types["mcp.grant_created"], types["mcp.grant_revoked"], len(secrets), len(stderrs), leaks)

	// ---- 8. Graceful stop with a connected remote client ------------------
	ownerRemote := connectRemote(owner, "Owner agent", "cluster.read")
	if !slices.Contains(toolNamesOf(t, ownerRemote.cs), "eridian_fleet_list") {
		t.Fatal("owner remote session without fleet_list")
	}
	stopAt := time.Now()
	code = ctl.stop(true)
	stopTook := time.Since(stopAt)
	if code != 0 || stopTook > 5*time.Second {
		t.Fatalf("SIGTERM with an open remote MCP session: exit %d after %s", code, stopTook)
	}
	rec.metric("stop_with_remote_session_ms", stopTook.Milliseconds())
	rec.step("shutdown", "SIGTERM with an open remote MCP session (event stream): exit 0 in %s", stopTook.Round(time.Millisecond))
}

// TestMCPStdioExternal drives `eridian mcp stdio` (configured from
// docs/mcp-clients/claude-desktop-stdio.json) against a controller started
// elsewhere, e.g. tools/mcpfixture with a credential created in the
// browser console. Skipped unless ERIDIAN_E2E_API_URL and
// ERIDIAN_E2E_CREDENTIAL_FILE are set; ERIDIAN_E2E_EXPECT lists tools
// (comma-separated) the credential must see, ERIDIAN_E2E_HIDDEN tools it
// must not.
func TestMCPStdioExternal(t *testing.T) {
	apiURL, credFile := testEnv("E2E_API_URL"), testEnv("E2E_CREDENTIAL_FILE")
	if apiURL == "" || credFile == "" {
		t.Skip("set ERIDIAN_E2E_API_URL and ERIDIAN_E2E_CREDENTIAL_FILE")
	}
	credFile, _ = filepath.Abs(credFile)
	bin, extraEnv := testEnv("BIN"), []string(nil)
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		bin, extraEnv = self, []string{execEnv + "=1"}
	}
	lb := &logBuf{}
	cs := stdioFromSample(t, bin, extraEnv, t.TempDir(), "claude-desktop-stdio.json", apiURL, credFile, lb)
	names := toolNamesOf(t, cs)
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(s, ",")
	}
	for _, n := range split(testEnv("E2E_EXPECT")) {
		if !slices.Contains(names, n) {
			t.Errorf("tool %s not listed: %v", n, names)
		}
	}
	for _, n := range split(testEnv("E2E_HIDDEN")) {
		if slices.Contains(names, n) {
			t.Errorf("tool %s listed", n)
		}
	}
	var ident mcpserver.IdentityOutput
	mustTool(t, cs, "eridian_identity", map[string]any{}, &ident)
	t.Logf("identity: credential %s %q (%s) owner %s role %s scope %s effective %v; %d tools", ident.Credential.ID, ident.Credential.Name,
		ident.Credential.State, ident.Owner.Email, ident.Owner.Role, ident.Owner.Scope, ident.Credential.EffectivePermissions, len(names))
	if slices.Contains(names, "eridian_fleet_list") {
		var pg mcpserver.Page[json.RawMessage]
		mustTool(t, cs, "eridian_fleet_list", map[string]any{}, &pg)
		t.Logf("eridian_fleet_list: %d servers", len(pg.Items))
	}
	var help struct {
		Kind string `json:"kind"`
	}
	mustTool(t, cs, "eridian_help", map[string]any{"query": "api credential"}, &help)
	if help.Kind != "search" {
		t.Errorf("help search kind %q", help.Kind)
	}
	if tok, _ := os.ReadFile(credFile); len(strings.TrimSpace(string(tok))) > 8 && strings.Contains(lb.String(), strings.TrimSpace(string(tok))) {
		t.Error("stdio stderr contains the credential")
	}
}

// stdioFromSample starts `eridian mcp stdio` as its own process exactly as
// docs/mcp-clients/<file> configures it (command, arguments, environment),
// with the placeholders replaced by apiURL and credFile.
func stdioFromSample(t *testing.T, bin string, extraEnv []string, home, file, apiURL, credFile string, stderr *logBuf) *mcp.ClientSession {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "mcp-clients", file))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]map[string]struct {
		Type    string            `json:"type"`
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		Env     map[string]string `json:"env"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	s, ok := doc["mcpServers"]["eridian"]
	if !ok {
		s, ok = doc["servers"]["eridian"]
	}
	if !ok || s.Command != "eridian" || (s.Type != "" && s.Type != "stdio") {
		t.Fatalf("%s: entry %+v", file, s)
	}
	env := append([]string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir()}, extraEnv...)
	for k, v := range s.Env {
		switch k {
		case mcpserver.EnvAPIURL:
			if v != "https://eridian.example.net" {
				t.Fatalf("%s: URL placeholder %q", file, v)
			}
			v = apiURL
		case mcpserver.EnvCredentialFile:
			if !strings.HasSuffix(v, "/mcp.credential") {
				t.Fatalf("%s: credential file placeholder %q", file, v)
			}
			v = credFile
		default:
			t.Fatalf("%s: unexpected variable %s", file, k)
		}
		env = append(env, k+"="+v)
	}
	cmd := exec.Command(bin, s.Args...)
	cmd.Env, cmd.Dir, cmd.Stderr = env, home, stderr
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e-" + strings.TrimSuffix(file, ".json"), Version: "1"}, nil).
		Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("%s: connect: %v (stderr %s)", file, err, stderr.String())
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// ---- helpers --------------------------------------------------------------

func toolNamesOf(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	var out []string
	for tl, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, tl.Name)
	}
	return out
}

func callToolText(t *testing.T, cs *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return res, text
}

// mustTool calls a tool that must succeed and decodes its structured result.
func mustTool(t *testing.T, cs *mcp.ClientSession, name string, args, out any) {
	t.Helper()
	res, text := callToolText(t, cs, name, args)
	if res.IsError {
		t.Fatalf("%s(%v): %s", name, args, text)
	}
	b, _ := json.Marshal(res.StructuredContent)
	if res.StructuredContent == nil {
		b = []byte(text)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("%s: decode %v: %s", name, err, b)
	}
}

// toolErr calls a tool that must fail and returns its error document.
func toolErr(t *testing.T, cs *mcp.ClientSession, name string, args any) mcpserver.ErrorResult {
	t.Helper()
	res, text := callToolText(t, cs, name, args)
	if !res.IsError {
		t.Fatalf("%s(%v) succeeded: %s", name, args, text)
	}
	var e mcpserver.ErrorResult
	if err := json.Unmarshal([]byte(text), &e); err != nil {
		t.Fatalf("%s: error text %q", name, text)
	}
	return e
}

func withArg(m map[string]any, k string, v any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for a, b := range m {
		out[a] = b
	}
	out[k] = v
	return out
}

func getCustomer(a *api, id string) apiv1.Customer {
	a.t.Helper()
	var c apiv1.Customer
	a.must(200, "GET", "/api/v1/customers/"+id, nil, &c, nil)
	return c
}

// consentAs does what the console consent page does for the signed-in
// user u: check the request, then approve the given scopes.
func consentAs(t *testing.T, u *api, base, redirect, authURL string, scopes []string) (*sdkauth.AuthorizationResult, error) {
	au, err := url.Parse(authURL)
	if err != nil || au.Path != "/oauth/authorize" || !strings.HasPrefix(authURL, base) {
		return nil, fmt.Errorf("authorization URL %q", authURL)
	}
	q := au.Query()
	req := apiv1.OAuthAuthorizationRequest{Schema: apiv1.SchemaOAuthAuthorizationRequest, ResponseType: q.Get("response_type"),
		ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), Scope: q.Get("scope"), State: q.Get("state"),
		CodeChallenge: q.Get("code_challenge"), CodeChallengeMethod: q.Get("code_challenge_method"), Resource: q.Get("resource")}
	if req.CodeChallengeMethod != "S256" || req.Resource != base+"/mcp" {
		return nil, fmt.Errorf("authorization request without PKCE S256 or resource: %+v", req)
	}
	code, body, _, err := u.call("POST", "/api/v1/oauth/authorization/check", req, nil)
	var pr apiv1.OAuthAuthorizationPrompt
	if err != nil || code != 200 || json.Unmarshal(body, &pr) != nil || pr.ErrorRedirect != "" || !pr.Client.Loopback {
		return nil, fmt.Errorf("consent check: %d %v %s", code, err, body)
	}
	code, body, _, err = u.call("POST", "/api/v1/oauth/authorization", apiv1.OAuthAuthorizationDecision{
		Schema: apiv1.SchemaOAuthAuthorizationDecision, Request: req, Approve: true, Scopes: scopes}, nil)
	var out apiv1.OAuthAuthorizationResult
	if err != nil || code != 200 || json.Unmarshal(body, &out) != nil {
		return nil, fmt.Errorf("consent decision: %d %v %s", code, err, body)
	}
	to, err := url.Parse(out.RedirectTo)
	if err != nil || !strings.HasPrefix(out.RedirectTo, redirect+"?") || to.Query().Get("iss") != base {
		return nil, fmt.Errorf("consent redirect %q", out.RedirectTo)
	}
	return &sdkauth.AuthorizationResult{Code: to.Query().Get("code"), State: to.Query().Get("state"), Iss: to.Query().Get("iss")}, nil
}

// logBuf is a concurrency-safe stderr sink.
type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
