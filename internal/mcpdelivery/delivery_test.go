package mcpdelivery_test

import (
	"bytes"
	"context"
	"crypto"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/mcpdelivery"
	"eridian/internal/mcpserver"
	"eridian/internal/publish"
	"eridian/internal/roles/controller"
	"eridian/internal/routing"
	"eridian/internal/secrets"
	"eridian/internal/store"
	"eridian/internal/tenancy"
)

const ownerPassword = "correct horse battery"

// clock is the module's adjustable clock (confirmation expiry).
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Now()} }
func ids(s ...string) []string       { return s }
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func jsonOf(v any) string                { b, _ := json.Marshal(v); return string(b) }
func has(list []string, s string) bool   { return slices.Contains(list, s) }
func lacks(list []string, s string) bool { return !slices.Contains(list, s) }

// fixture is a real controller (auth, team, services, drafts, purges,
// customers, zones, enrollment, cloud with a fake provider) on httptest,
// seeded with one site, a lookup, an edge and a share. Nothing leaves the
// process.
type fixture struct {
	t     *testing.T
	srv   *httptest.Server
	owner *client
	clk   *clock
	reg   *mcpserver.Registry
	site  string
	share string
	lk    string
	edge  string
	st    *store.Store
	logs  *fakeLogs
}

type client struct {
	t      *testing.T
	base   string
	cookie *http.Cookie
	csrf   string
}

func (c *client) do(method, path string, body any, hdr map[string]string) (int, []byte, http.Header) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, res.Header
}

func (c *client) ok(method, path string, body any, hdr map[string]string, out any) {
	c.t.Helper()
	st, b, _ := c.do(method, path, body, hdr)
	if st < 200 || st > 299 {
		c.t.Fatalf("%s %s: %d %s", method, path, st, b)
	}
	if out != nil {
		must(c.t, json.Unmarshal(b, out))
	}
}

func session(t *testing.T, base string, res []byte, hdr http.Header) *client {
	t.Helper()
	var s apiv1.Session
	must(t, json.Unmarshal(res, &s))
	r := http.Response{Header: hdr}
	for _, ck := range r.Cookies() {
		if ck.Name == auth.CookieName {
			return &client{t: t, base: base, cookie: ck, csrf: s.CSRFToken}
		}
	}
	t.Fatal("no session cookie")
	return nil
}

// withAzure adds a fake provider registered as azure and the stored
// credentials service (console-entered credentials; v32 options).
func withAzure(c *fixtureCfg) { c.azure = true }

// withBudget adds a budget-style fake registered as hetzner (EUR prices,
// included disk and traffic; contract v49) with credential "hz-main".
func withBudget(c *fixtureCfg) { c.budget = true }

// withCloudWorker runs the cloud engine (B9): fake instances boot as
// simulated servers with Eridian preinstalled, enroll and wait for
// approval; nothing leaves the process.
func withCloudWorker(c *fixtureCfg) { c.worker = true }

type fixtureCfg struct{ azure, budget, worker bool }

func newFixture(t *testing.T, opts ...func(*fixtureCfg)) *fixture {
	t.Helper()
	var cfg fixtureCfg
	for _, o := range opts {
		o(&cfg)
	}
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, store.FileName), store.Options{})
	must(t, err)
	t.Cleanup(func() { st.Close() })
	a := auth.New(auth.Static(st), auth.Options{Hasher: auth.Hasher{Iterations: 1000}})
	ten := tenancy.New(auth.Static(st), tenancy.Options{})
	pub := publish.New(auth.Static(st), publish.Options{Tenancy: ten})
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, controller.CADir)})
	must(t, en.Start())
	zr := routing.New(auth.Static(st), routing.Options{TraceSigner: func() (crypto.Signer, error) { return en.CA() }})
	credFile := filepath.Join(dir, "fake.json")
	must(t, os.WriteFile(credFile, []byte(`{"account":"acct-1","secret":"s3cret-fake"}`), 0o600))
	fp := fake.New("s3cret-fake")
	t.Cleanup(fp.Close)
	providers := []cloud.Provider{fp}
	var sec *secrets.Service
	if cfg.azure {
		az := fake.New("unused-azure-secret")
		t.Cleanup(az.Close)
		az.ProviderName = apiv1.CloudAzure
		az.Accept = func(data []byte) (string, bool) {
			var c apiv1.CloudAzureSecret
			return "sub-azure-1", json.Unmarshal(data, &c) == nil && strings.HasPrefix(c.ClientSecret, "good-")
		}
		providers = append(providers, az)
		sec = secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "controller", secrets.DirName),
			Reauth: func(r *http.Request, pw, code string) (string, error) {
				p, _ := auth.PrincipalFrom(r.Context())
				return a.Reauthenticate(r.Context(), p, pw, code, auth.Client(r))
			}})
		pub.RegisterURLKeys(sec)
	}
	creds := []config.CloudCredential{{Name: "fake-main", Provider: apiv1.CloudFake, File: credFile}}
	if cfg.budget {
		hz := fake.NewBudget("s3cret-fake", apiv1.CloudHetzner)
		t.Cleanup(hz.Close)
		providers = append(providers, hz)
		creds = append(creds, config.CloudCredential{Name: "hz-main", Provider: apiv1.CloudHetzner, File: credFile})
	}
	// Card PD2: a private controller dials new servers (simulated); nothing
	// Card PD2: a private controller dials new servers (simulated); nothing
	// is provisioned here unless withCloudWorker (no worker runs: Poll is
	// an hour).
	ctl := cloudtest.NewController(t, filepath.Join(dir, "cloudtest"), st, en)
	poll := time.Hour
	if cfg.worker {
		poll = 20 * time.Millisecond
		fp.Boot = func(_ context.Context, inst fake.Instance) {
			_, console := ctl.VMs.Boot(inst.Address, inst.OS, inst.UserData)
			ctl.VMs.Set(inst.Address, func(vm *cloudtest.VM) { vm.Preinstalled = true })
			if keys := cloud.ParseHostKeys(console); len(keys) > 0 {
				fp.SetHostKeys(inst.ID, keys)
			}
			fp.SetState(inst.ID, cloud.InstanceRunning)
		}
	}
	cl := cloud.New(auth.Static(st), en, &config.Cloud{EgressAddresses: []string{"198.51.100.7/32"},
		Credentials: creds},
		ctl.Options(cloud.Options{Providers: providers, Secrets: sec, Poll: poll, BootPoll: poll, Retry: 30 * time.Millisecond, EnrollTimeout: time.Minute}))
	if cfg.worker {
		cctx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { _ = cl.Run(cctx); close(done) }()
		t.Cleanup(func() { stop(); <-done })
	}
	logs := &fakeLogs{}
	health := httpapi.NewHealth(apiv1.RoleController)
	health.Set(apiv1.HealthOK)
	srv := httptest.NewServer(controller.Handler(health, a, func(mux *http.ServeMux) {
		pub.Routes(mux, a)
		pub.RolloutRoutes(mux, a)
		pub.CacheRoutes(mux, a)
		pub.LogRoutes(mux, a, logs)
		ten.Routes(mux, a)
		zr.Routes(mux, a)
		en.Routes(mux, a)
		cl.Routes(mux, a)
		if sec != nil {
			sec.Routes(mux, a)
		}
	}))
	t.Cleanup(srv.Close)

	f := &fixture{t: t, srv: srv, clk: newClock(), site: apiv1.NewID(apiv1.PrefixSite), share: apiv1.NewID(apiv1.PrefixShare),
		lk: apiv1.NewID(apiv1.PrefixNode), edge: apiv1.NewID(apiv1.PrefixNode), st: st, logs: logs}
	node := func(id, name string, role apiv1.Role, fp string) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: id, Name: name, Hostname: name,
			Fingerprint: "sha256:" + strings.Repeat(fp, 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
			Roles: []apiv1.Role{role}, SiteID: f.site, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryHeld,
			Version: "test", EnrolledAt: time.Now().UTC()}
	}
	must(t, st.Update(ctx, func(tx *store.Tx) error {
		put := func(kind apiv1.ResourceKind, id string, v any) error {
			b, _ := json.Marshal(v)
			_, err := tx.Create(kind, id, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
			return err
		}
		for _, p := range []struct {
			k  apiv1.ResourceKind
			id string
			v  any
		}{
			{apiv1.ResourceSite, f.site, apiv1.Site{Schema: apiv1.SchemaSite, ID: f.site, Name: "sfo"}},
			{apiv1.ResourceNode, f.lk, node(f.lk, "sfo-lookup-01", apiv1.RoleLookup, "cd")},
			{apiv1.ResourceNode, f.edge, node(f.edge, "sfo-edge-01", apiv1.RoleEdge, "ef")},
			{apiv1.ResourceShare, f.share, apiv1.Share{Schema: apiv1.SchemaShare, ID: f.share, Name: "web", Policy: apiv1.DefaultSharePolicy()}},
		} {
			if err := put(p.k, p.id, p.v); err != nil {
				return err
			}
		}
		return nil
	}))

	anon := &client{t: t, base: srv.URL}
	tok, err := a.EnsureBootstrapToken(ctx)
	must(t, err)
	st2, body, hdr := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: tok,
		Email: "owner@example.com", DisplayName: "Owner", Password: ownerPassword}, nil)
	if st2 != 201 {
		t.Fatalf("owner setup: %d %s", st2, body)
	}
	f.owner = session(t, srv.URL, body, hdr)
	f.reg = mcpserver.NewRegistry(mcpdelivery.Module(mcpdelivery.Options{Now: f.clk.Now, ConfirmTTL: 5 * time.Minute}))
	return f
}

// issue creates an API credential for the session's user.
func (f *fixture) issue(c *client, password string, perms ...string) string {
	f.t.Helper()
	var out apiv1.APICredentialSecret
	c.ok("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
		Name: "mcp " + strings.Join(perms, " "), Permissions: perms, Password: password}, nil, &out)
	return out.Token
}

// mcpc is an SDK client session on the delivery registry as one credential.
type mcpc struct {
	t  *testing.T
	cs *mcp.ClientSession
}

func (f *fixture) connect(token string) *mcpc {
	f.t.Helper()
	ctx := context.Background()
	cred, err := mcpserver.ParseCredential(token)
	must(f.t, err)
	ctl, err := mcpserver.NewClient(mcpserver.ClientOptions{BaseURL: f.srv.URL, Credential: cred})
	must(f.t, err)
	server, _ := f.reg.NewServer(ctx, mcpserver.SessionOptions{Controller: ctl, Credential: cred, Transport: "stdio"})
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	must(f.t, err)
	f.t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	must(f.t, err)
	f.t.Cleanup(func() { cs.Close() })
	return &mcpc{t: f.t, cs: cs}
}

func (m *mcpc) tools() []string {
	m.t.Helper()
	var names []string
	for tool, err := range m.cs.Tools(context.Background(), nil) {
		must(m.t, err)
		names = append(names, tool.Name)
	}
	return names
}

// call runs a tool and decodes its structured result into out; it fails
// the test on a tool error.
func (m *mcpc) call(name string, args map[string]any, out any) {
	m.t.Helper()
	res, err := m.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	must(m.t, err)
	if res.IsError {
		m.t.Fatalf("%s(%s): %s", name, jsonOf(args), res.Content[0].(*mcp.TextContent).Text)
	}
	if out != nil {
		b, _ := json.Marshal(res.StructuredContent)
		must(m.t, json.Unmarshal(b, out))
	}
}

// fail runs a tool that must fail and returns its structured error.
func (m *mcpc) fail(name string, args map[string]any) mcpserver.ErrorInfo {
	m.t.Helper()
	res, err := m.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	must(m.t, err)
	if !res.IsError {
		b, _ := json.Marshal(res.StructuredContent)
		m.t.Fatalf("%s(%s) succeeded: %s", name, jsonOf(args), b)
	}
	var er mcpserver.ErrorResult
	must(m.t, json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &er))
	return er.Error
}

// change is the decoded shape of every confirm-gated result.
type change struct {
	Applied      bool                      `json:"applied"`
	Impact       mcpdelivery.Impact        `json:"impact"`
	Preview      json.RawMessage           `json:"preview"`
	Confirmation *mcpdelivery.Confirmation `json:"confirmation"`
	Result       json.RawMessage           `json:"result"`
}

// preview calls name without confirm and checks nothing was applied.
func (m *mcpc) preview(name string, args map[string]any) change {
	m.t.Helper()
	var ch change
	m.call(name, args, &ch)
	if ch.Applied || ch.Confirmation == nil || !strings.HasPrefix(ch.Confirmation.Code, "mcf1.") || len(ch.Impact.Summary) == 0 {
		m.t.Fatalf("%s preview: %+v", name, ch)
	}
	return ch
}

// confirm repeats args with the preview's code and decodes the result.
func (m *mcpc) confirm(name string, args map[string]any, ch change, out any) change {
	m.t.Helper()
	a := map[string]any{"confirm": ch.Confirmation.Code}
	for k, v := range args {
		a[k] = v
	}
	var res change
	m.call(name, a, &res)
	if !res.Applied || res.Result == nil {
		m.t.Fatalf("%s confirm: %+v", name, res)
	}
	if out != nil {
		must(m.t, json.Unmarshal(res.Result, out))
	}
	return res
}

func with(args map[string]any, k string, v any) map[string]any {
	a := map[string]any{}
	for kk, vv := range args {
		a[kk] = vv
	}
	a[k] = v
	return a
}

func reason(t *testing.T, e mcpserver.ErrorInfo, code apiv1.Code, why string) {
	t.Helper()
	if e.Code != code || (why != "" && e.Details["reason"] != why) {
		t.Fatalf("want %s/%s, got %+v", code, why, e)
	}
}

var allPerms = []string{"cluster.read", "cluster.edit", "service.read", "service.edit", "customer.read", "customer.edit", "customer.manage"}

// TestRegistration: every tool registers (schemas build, no secret-like
// inputs), in the advertised order, in the delivery group, and discovery
// follows grants.
func TestRegistration(t *testing.T) {
	f := newFixture(t)
	var got []string
	for _, ti := range f.reg.Tools(nil) {
		if ti.Group == mcpserver.GroupDelivery {
			got = append(got, ti.Name)
			if !ti.ReadOnly && !ti.Destructive && !slices.Contains([]string{"eridian_delivery_draft_save", "eridian_customer_create",
				"eridian_cloud_provision", "eridian_delivery_drift_reconcile", "eridian_cloud_account_connect", "eridian_delivery_signed_link"}, ti.Name) {
				t.Errorf("%s writes but is neither read-only nor destructive", ti.Name)
			}
		}
	}
	if !slices.Equal(got, mcpdelivery.ToolNames) {
		t.Fatalf("delivery tools = %v\nwant %v", got, mcpdelivery.ToolNames)
	}
	reader := f.connect(f.issue(f.owner, ownerPassword)) // default read-only grants
	names := reader.tools()
	for _, n := range []string{"eridian_delivery_services", "eridian_zones", "eridian_customers", "eridian_cloud_accounts", "eridian_zone_test",
		"eridian_zone_route_preview", "eridian_delivery_rollout_preview"} {
		if lacks(names, n) {
			t.Errorf("reader lacks %s: %v", n, names)
		}
	}
	for _, n := range []string{"eridian_delivery_publish", "eridian_zone_save", "eridian_customer_create", "eridian_cloud_provision"} {
		if has(names, n) {
			t.Errorf("reader lists write tool %s", n)
		}
	}
	editor := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	if n := editor.tools(); len(n) != len(mcpdelivery.ToolNames)-1+3 || has(n, "eridian_delivery_access_log") { // service_log.read is granted on its own
		t.Fatalf("editor tools = %d %v", len(n), n)
	}
}

// TestPublishLifecycle drafts, previews, publishes, pauses, resumes, rolls
// back and unpublishes a share service through the tools, with
// confirmation, revision and argument checks along the way.
func TestPublishLifecycle(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))

	var dv mcpdelivery.DraftView
	ed.call("eridian_delivery_draft_save", map[string]any{"name": "web", "domains": ids("cdn.example.test"), "listeners": ids("http"),
		"share_id": f.share, "site_ids": ids(f.site)}, &dv)
	if dv.Draft.ID == "" || !dv.Preview.Valid || dv.Preview.CurrentRevision != 0 || !strings.Contains(dv.Next, "eridian_delivery_publish") {
		t.Fatalf("draft = %s", jsonOf(dv))
	}
	// Editing keeps unset fields and checks the draft revision.
	ed.fail("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "expected_revision": dv.Draft.Revision + 5, "name": "web2"})
	ed.call("eridian_delivery_draft_save", map[string]any{"draft_id": dv.Draft.ID, "index_document": "index.html"}, &dv)
	if dv.Draft.Spec.IndexDocument != "index.html" || dv.Draft.Spec.Name != "web" || dv.Draft.Spec.Domains[0] != "cdn.example.test" {
		t.Fatalf("edited draft = %s", jsonOf(dv.Draft))
	}
	// Bad enum values are refused by the schema.
	reason(t, ed.fail("eridian_delivery_draft_save", map[string]any{"listeners": ids("ftp")}), apiv1.CodeInvalidArgument, "")

	args := map[string]any{"draft_id": dv.Draft.ID, "stages": []map[string]any{{"percent": 50}, {"percent": 100}}, "manual": true}
	pv := ed.preview("eridian_delivery_publish", args)
	if !pv.Impact.Disruptive || !strings.Contains(strings.Join(pv.Impact.Summary, "\n"), "50% -> 100%") ||
		!strings.Contains(pv.Impact.Action, "publish new service") {
		t.Fatalf("publish impact = %+v", pv.Impact)
	}
	var none mcpserver.Page[apiv1.Service]
	ed.call("eridian_delivery_services", nil, &none)
	if len(none.Items) != 0 {
		t.Fatalf("preview published something: %s", jsonOf(none))
	}
	reason(t, ed.fail("eridian_delivery_publish", with(args, "confirm", "mcf1.bogus")), apiv1.CodeFailedPrecondition, "confirmation_invalid")
	// A code is bound to the arguments: other stages need a new preview.
	reason(t, ed.fail("eridian_delivery_publish", with(with(args, "manual", false), "confirm", pv.Confirmation.Code)),
		apiv1.CodeFailedPrecondition, "impact_changed")
	// And to the credential.
	other := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	reason(t, other.fail("eridian_delivery_publish", with(args, "confirm", pv.Confirmation.Code)), apiv1.CodeFailedPrecondition, "impact_changed")

	var ro apiv1.ServiceRollout
	ed.confirm("eridian_delivery_publish", args, pv, &ro)
	if ro.ServiceID != dv.Draft.ServiceID || ro.State != apiv1.RolloutRunning || len(ro.Strategy.Stages) != 2 || !ro.Strategy.Manual {
		t.Fatalf("rollout = %s", jsonOf(ro))
	}
	svc := ro.ServiceID
	// Used codes cannot be replayed.
	e := ed.fail("eridian_delivery_publish", with(args, "confirm", pv.Confirmation.Code))
	if e.Code != apiv1.CodeFailedPrecondition && e.Code != apiv1.CodeNotFound {
		t.Fatalf("replayed publish: %+v", e)
	}

	var det mcpdelivery.ServiceDetail
	ed.call("eridian_delivery_service", map[string]any{"service_id": svc, "drift": true}, &det)
	if det.Service.ID != svc || det.Rollout == nil || det.Drift == nil || det.Targets.ServiceID != svc {
		t.Fatalf("detail = %s", jsonOf(det))
	}

	// Pause applies at once; resume and rollback need confirmation.
	var pause change
	ed.call("eridian_delivery_rollout_action", map[string]any{"service_id": svc, "action": "pause"}, &pause)
	if !pause.Applied || pause.Confirmation != nil {
		t.Fatalf("pause = %+v", pause)
	}
	ra := map[string]any{"service_id": svc, "action": "rollback"}
	rb := ed.preview("eridian_delivery_rollout_action", ra)
	if !strings.Contains(strings.Join(rb.Impact.Summary, " "), "unpublished") {
		t.Fatalf("rollback impact = %+v", rb.Impact)
	}
	ed.confirm("eridian_delivery_rollout_action", ra, rb, &ro)
	if ro.State != apiv1.RolloutRolledBack {
		t.Fatalf("rolled back = %s", jsonOf(ro))
	}

	// Rolling back a new service unpublishes it.
	if st, _, _ := f.owner.do("GET", "/api/v1/services/"+svc, nil, nil); st != 404 {
		t.Fatalf("rolled-back new service: GET %d", st)
	}

	// Publish again in one stage, then draft from the live service.
	ed.call("eridian_delivery_draft_save", map[string]any{"name": "web", "domains": ids("cdn.example.test"), "listeners": ids("http"),
		"share_id": f.share, "site_ids": ids(f.site)}, &dv)
	pa := map[string]any{"draft_id": dv.Draft.ID}
	ed.confirm("eridian_delivery_publish", pa, ed.preview("eridian_delivery_publish", pa), &ro)
	svc = ro.ServiceID
	ed.call("eridian_delivery_draft_save", map[string]any{"service_id": svc, "description": "from the service"}, &dv)
	if dv.Draft.ServiceID != svc || dv.Draft.Spec.Name != "web" || dv.Draft.BaseRevision != 1 || len(dv.Preview.Changes) != 1 {
		t.Fatalf("service draft = %s", jsonOf(dv))
	}
	ed.call("eridian_delivery_draft_delete", map[string]any{"draft_id": dv.Draft.ID}, nil)
	// Advancing the single-stage rollout needs confirmation and completes it.
	adv := map[string]any{"service_id": svc, "action": "advance"}
	ed.confirm("eridian_delivery_rollout_action", adv, ed.preview("eridian_delivery_rollout_action", adv), &ro)
	if ro.State.Active() {
		t.Fatalf("advanced = %s", jsonOf(ro))
	}
	reason(t, ed.fail("eridian_delivery_rollout_action", map[string]any{"service_id": svc, "action": "pause"}), apiv1.CodeFailedPrecondition, "")
	var sv apiv1.Service
	f.owner.ok("GET", "/api/v1/services/"+svc, nil, nil, &sv)
	ua := map[string]any{"service_id": svc}
	reason(t, ed.fail("eridian_delivery_unpublish", with(ua, "expected_revision", sv.Revision+9)), apiv1.CodeRevisionMismatch, "")
	up := ed.preview("eridian_delivery_unpublish", ua)
	if !strings.Contains(strings.Join(up.Impact.Summary, " "), "cdn.example.test") {
		t.Fatalf("unpublish impact = %+v", up.Impact)
	}
	// The service changes after the preview: the code no longer applies.
	var d2 apiv1.ServiceDraft
	f.owner.ok("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svc}, nil, &d2)
	d2.Spec.Description = "changed elsewhere"
	f.owner.ok("PUT", "/api/v1/drafts/"+d2.ID, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, Spec: &d2.Spec},
		map[string]string{"If-Match": apiv1.ETag(d2.Revision)}, &d2)
	f.owner.ok("POST", "/api/v1/drafts/"+d2.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest},
		map[string]string{"If-Match": apiv1.ETag(d2.Revision)}, nil)
	reason(t, ed.fail("eridian_delivery_unpublish", with(ua, "confirm", up.Confirmation.Code)), apiv1.CodeFailedPrecondition, "impact_changed")
	var del mcpdelivery.Deleted
	ed.confirm("eridian_delivery_unpublish", ua, ed.preview("eridian_delivery_unpublish", ua), &del)
	if st, _, _ := f.owner.do("GET", "/api/v1/services/"+svc, nil, nil); !del.Deleted || st != 404 {
		t.Fatalf("unpublish: %+v, GET %d", del, st)
	}
}

// TestConfirmationExpires: codes stop working after their lifetime.
func TestConfirmationExpires(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	var z change
	za := map[string]any{"service_id": f.newService(ed), "site_id": f.site, "hostname": "sfo.cdn.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk)}
	ed.call("eridian_zone_save", za, &z)
	var zr apiv1.ZoneRoute
	must(t, json.Unmarshal(z.Result, &zr))
	del := map[string]any{"zone_id": zr.ID}
	pv := ed.preview("eridian_zone_delete", del)
	f.clk.Add(6 * time.Minute)
	reason(t, ed.fail("eridian_zone_delete", with(del, "confirm", pv.Confirmation.Code)), apiv1.CodeFailedPrecondition, "confirmation_expired")
	ed.confirm("eridian_zone_delete", del, ed.preview("eridian_zone_delete", del), nil)
}

// newService publishes a share service directly (owner session) and
// returns its ID.
func (f *fixture) newService(_ *mcpc) string {
	f.t.Helper()
	var sv apiv1.Service
	f.owner.ok("POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "sfo-web",
		Domains: []string{"sfo.example.test"}, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Origin: apiv1.ServiceOrigin{ShareID: f.share}, Targets: apiv1.ServiceTargets{SiteIDs: []string{f.site}}}, nil, &sv)
	return sv.ID
}

// TestZones creates, changes (with a stale confirmation refused), tests
// and deletes a zone route.
func TestZones(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	svc := f.newService(ed)
	var created change
	ed.call("eridian_zone_save", map[string]any{"service_id": svc, "site_id": f.site, "hostname": "SFO.cdn.example.test",
		"edge_domain": "cdn.example.test", "lookup_node_ids": ids(f.lk)}, &created)
	var z apiv1.ZoneRoute
	must(t, json.Unmarshal(created.Result, &z))
	if !created.Applied || z.Hostname != "sfo.cdn.example.test" || z.Strategy != apiv1.StrategyLeastUtilization {
		t.Fatalf("created = %+v %s", created, created.Result)
	}
	reason(t, ed.fail("eridian_zone_save", map[string]any{"zone_id": z.ID, "strategy": "random"}), apiv1.CodeInvalidArgument, "")
	reason(t, ed.fail("eridian_zone_save", map[string]any{"zone_id": z.ID, "strategy": "least_utilization"}), apiv1.CodeInvalidArgument, "")

	ua := map[string]any{"zone_id": z.ID, "strategy": "consistent_hash", "hostname": "sfo2.cdn.example.test"}
	pv := ed.preview("eridian_zone_save", ua)
	if len(pv.Impact.Warnings) == 0 || !strings.Contains(strings.Join(pv.Impact.Summary, " "), "least_utilization -> consistent_hash") {
		t.Fatalf("zone impact = %+v", pv.Impact)
	}
	// Someone else changes the route: the old preview's code is refused.
	f.owner.ok("PUT", "/api/v1/zones/"+z.ID, apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: svc, SiteID: f.site,
		Hostname: z.Hostname, EdgeDomain: z.EdgeDomain, LookupNodeIDs: z.LookupNodeIDs, Strategy: apiv1.StrategyLeastConnections},
		map[string]string{"If-Match": apiv1.ETag(z.Revision)}, &z)
	reason(t, ed.fail("eridian_zone_save", with(ua, "confirm", pv.Confirmation.Code)), apiv1.CodeFailedPrecondition, "impact_changed")
	ed.confirm("eridian_zone_save", ua, ed.preview("eridian_zone_save", ua), &z)
	if z.Strategy != apiv1.StrategyConsistentHash || z.Hostname != "sfo2.cdn.example.test" || z.Revision != 3 {
		t.Fatalf("updated = %s", jsonOf(z))
	}

	var page mcpserver.Page[apiv1.ZoneRoute]
	ed.call("eridian_zones", map[string]any{"service_id": svc}, &page)
	if len(page.Items) != 1 {
		t.Fatalf("zones = %s", jsonOf(page))
	}
	var det mcpdelivery.ServiceDetail
	ed.call("eridian_delivery_service", map[string]any{"service_id": svc}, &det)
	if len(det.Zones) != 1 {
		t.Fatalf("service zones = %s", jsonOf(det))
	}
	// The lookup has no listener in this fixture: the test reports it
	// unreachable rather than failing.
	var rt apiv1.RouteTest
	ed.call("eridian_zone_test", map[string]any{"zone_id": z.ID, "path": "/index.html", "method": "HEAD"}, &rt)
	if rt.ZoneID != z.ID || rt.Outcome != apiv1.RouteTestLookupUnreachable {
		t.Fatalf("route test = %s", jsonOf(rt))
	}
	// With no edge selected there is nothing to fail: a structured refusal.
	reason(t, ed.fail("eridian_zone_test", map[string]any{"zone_id": z.ID, "path": "/index.html", "simulate": "edge_offline"}),
		apiv1.CodeFailedPrecondition, "")
	reason(t, ed.fail("eridian_zone_test", map[string]any{"zone_id": z.ID, "path": "nope"}), apiv1.CodeInvalidArgument, "")
	reason(t, ed.fail("eridian_zone_test", map[string]any{"zone_id": z.ID, "path": "/", "method": "POST"}), apiv1.CodeInvalidArgument, "")

	// Unpublishing warns about the zone route still pointing at it.
	up := ed.preview("eridian_delivery_unpublish", map[string]any{"service_id": svc})
	if !strings.Contains(strings.Join(up.Impact.Warnings, " "), z.ID) {
		t.Fatalf("unpublish warnings = %v", up.Impact.Warnings)
	}
	dz := map[string]any{"zone_id": z.ID}
	ed.confirm("eridian_zone_delete", dz, ed.preview("eridian_zone_delete", dz), nil)
	reason(t, ed.fail("eridian_zone", dz), apiv1.CodeNotFound, "")
}

// TestCustomers covers create, safe and risky edits, suspension and
// delete refusal for an infrastructure owner, and the scope refusals a
// customer-scoped owner gets.
func TestCustomers(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	var a, b apiv1.Customer
	ed.call("eridian_customer_create", map[string]any{"name": "Alpha", "email": "ops@alpha.test", "domains": ids("alpha.test", "alpha-cdn.test"),
		"share_ids": ids(f.share)}, &a)
	ed.call("eridian_customer_create", map[string]any{"name": "Beta", "email": "ops@beta.test", "domains": ids("beta.test")}, &b)
	if a.ID == "" || a.Quota.Action != apiv1.QuotaAdvisory || b.ID == "" {
		t.Fatalf("created %s %s", jsonOf(a), jsonOf(b))
	}
	// An owned service through a draft.
	var dv mcpdelivery.DraftView
	ed.call("eridian_delivery_draft_save", map[string]any{"name": "alpha-web", "domains": ids("cdn.alpha.test"), "listeners": ids("http"),
		"share_id": f.share, "site_ids": ids(f.site), "customer_id": a.ID}, &dv)
	pa := map[string]any{"draft_id": dv.Draft.ID}
	ed.confirm("eridian_delivery_publish", pa, ed.preview("eridian_delivery_publish", pa), nil)

	// Renaming is safe: applied at once.
	var ren change
	ed.call("eridian_customer_update", map[string]any{"customer_id": a.ID, "name": "Alpha Inc"}, &ren)
	if !ren.Applied || ren.Confirmation != nil {
		t.Fatalf("rename = %+v", ren)
	}
	// Dropping the claim the service uses needs confirmation and names it.
	drop := map[string]any{"customer_id": a.ID, "domains": ids("alpha-cdn.test")}
	pv := ed.preview("eridian_customer_update", drop)
	var cp mcpdelivery.CustomerPreview
	must(t, json.Unmarshal(pv.Preview, &cp))
	if !pv.Impact.Disruptive || len(cp.AffectedServices) != 1 || !strings.HasPrefix(cp.AffectedServices[0], dv.Draft.ServiceID) {
		t.Fatalf("drop claim preview = %+v %s", pv.Impact, pv.Preview)
	}
	// Tightening the quota with suspend also needs confirmation.
	q := map[string]any{"customer_id": a.ID, "quota_requests": 1000, "quota_action": "suspend"}
	qa := ed.preview("eridian_customer_update", q)
	var cu apiv1.Customer
	ed.confirm("eridian_customer_update", q, qa, &cu)
	if cu.Quota.Requests != 1000 || cu.Quota.Action != apiv1.QuotaSuspend {
		t.Fatalf("quota = %s", jsonOf(cu))
	}

	var det mcpdelivery.CustomerDetail
	ed.call("eridian_customer", map[string]any{"customer_id": a.ID}, &det)
	if det.Customer.Name != "Alpha Inc" || det.Usage.CustomerID != a.ID {
		t.Fatalf("detail = %s", jsonOf(det))
	}
	reason(t, ed.fail("eridian_customer", map[string]any{"customer_id": a.ID, "period": "2026-13"}), apiv1.CodeInvalidArgument, "")

	// Suspend and resume.
	sa := map[string]any{"customer_id": a.ID, "suspended": true, "reason": "billing"}
	sp := ed.preview("eridian_customer_suspension", sa)
	var ci mcpdelivery.CustomerImpact
	must(t, json.Unmarshal(sp.Preview, &ci))
	if len(ci.OwnedServices) != 1 || !strings.Contains(strings.Join(sp.Impact.Summary, " "), "403") {
		t.Fatalf("suspend preview = %+v %s", sp.Impact, sp.Preview)
	}
	ed.confirm("eridian_customer_suspension", sa, sp, &cu)
	if !cu.Suspended || cu.SuspendReason != "billing" {
		t.Fatalf("suspended = %s", jsonOf(cu))
	}
	reason(t, ed.fail("eridian_customer_suspension", sa), apiv1.CodeInvalidArgument, "")
	ra := map[string]any{"customer_id": a.ID, "suspended": false}
	ed.confirm("eridian_customer_suspension", ra, ed.preview("eridian_customer_suspension", ra), &cu)
	if cu.Suspended {
		t.Fatalf("resumed = %s", jsonOf(cu))
	}

	// Delete is refused while the customer owns services; Beta deletes.
	reason(t, ed.fail("eridian_customer_delete", map[string]any{"customer_id": a.ID}), apiv1.CodeFailedPrecondition, "owns_services")
	bd := map[string]any{"customer_id": b.ID}
	ed.confirm("eridian_customer_delete", bd, ed.preview("eridian_customer_delete", bd), nil)

	// A customer-scoped operator of Alpha.
	var inv apiv1.TeamInvitation
	f.owner.ok("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "op@alpha.test", DisplayName: "Alpha Op", Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers,
		CustomerIDs: []string{a.ID}}, nil, &inv)
	anon := &client{t: t, base: f.srv.URL}
	st, body, hdr := anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: inv.Token, Password: "another horse battery"}, nil)
	if st != 201 {
		t.Fatalf("accept: %d %s", st, body)
	}
	opSess := session(t, f.srv.URL, body, hdr)
	op := f.connect(f.issue(opSess, "another horse battery", "service.read", "service.edit", "customer.read", "customer.edit"))
	names := op.tools()
	for _, n := range []string{"eridian_customer_create", "eridian_customer_delete", "eridian_zones", "eridian_cloud_provision"} {
		if has(names, n) {
			t.Errorf("scoped operator lists %s", n)
		}
	}
	var cs mcpserver.Page[apiv1.Customer]
	op.call("eridian_customers", nil, &cs)
	if len(cs.Items) != 1 || cs.Items[0].ID != a.ID {
		t.Fatalf("scoped customers = %s", jsonOf(cs))
	}
	other := apiv1.NewID(apiv1.PrefixCustomer)
	reason(t, op.fail("eridian_delivery_draft_save", map[string]any{"name": "x", "domains": ids("x.alpha.test"), "listeners": ids("http"),
		"share_id": f.share, "customer_id": other}), apiv1.CodePermissionDenied, "out_of_scope")
	reason(t, op.fail("eridian_delivery_draft_save", map[string]any{"name": "x", "domains": ids("x.alpha.test"), "listeners": ids("http"),
		"share_id": f.share}), apiv1.CodePermissionDenied, "out_of_scope")
	reason(t, op.fail("eridian_customer_update", map[string]any{"customer_id": a.ID, "domains": ids("alpha.test")}),
		apiv1.CodePermissionDenied, "needs_infrastructure_scope")
	op.call("eridian_customer_update", map[string]any{"customer_id": a.ID, "email": "noc@alpha.test"}, &ren)
	if !ren.Applied {
		t.Fatalf("scoped contact change = %+v", ren)
	}
	// The scoped operator may suspend its customer but not lift it.
	ed.confirm("eridian_customer_suspension", sa, ed.preview("eridian_customer_suspension", sa), nil)
	// An infrastructure owner whose credential lacks customer.manage gets a
	// clear missing_permission refusal at preview, not a confirmation the
	// controller would refuse on apply.
	noMgr := f.connect(f.issue(f.owner, ownerPassword, "cluster.read", "service.read", "customer.read", "customer.edit"))
	miss := noMgr.fail("eridian_customer_suspension", ra)
	reason(t, miss, apiv1.CodePermissionDenied, "missing_permission")
	if miss.Details["permission"] != "customer.manage" {
		t.Fatalf("missing permission details = %+v", miss)
	}
	reason(t, op.fail("eridian_customer_suspension", ra), apiv1.CodePermissionDenied, "needs_infrastructure_scope")
	// Beta (deleted) and services of others are not visible.
	reason(t, op.fail("eridian_customer", map[string]any{"customer_id": b.ID}), apiv1.CodeNotFound, "")
}

// TestCloudProvisioning: a provision is only created after the estimate
// was confirmed; codes are single use; cancel and account disconnect need
// confirmation. The fake provider never leaves the process.
func TestCloudProvisioning(t *testing.T) {
	f := newFixture(t)
	var acc apiv1.CloudAccount
	f.owner.ok("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudFake,
		Name: "Sandbox", CredentialRef: "fake-main"}, nil, &acc)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))

	var ov mcpdelivery.CloudOverview
	ed.call("eridian_cloud_accounts", nil, &ov)
	if len(ov.Accounts) != 1 || len(ov.Providers) != 1 || strings.Contains(jsonOf(ov), "s3cret-fake") ||
		ov.Readiness == nil || ov.Readiness.Schema != apiv1.SchemaCloudReadiness || len(ov.Readiness.Checks) == 0 {
		t.Fatalf("overview = %s", jsonOf(ov))
	}
	var ad mcpdelivery.CloudAccountDetail
	ed.call("eridian_cloud_account", map[string]any{"account_id": acc.ID, "catalog": true, "dependents": true}, &ad)
	if ad.Catalog == nil || len(ad.Catalog.Sizes) == 0 {
		t.Fatalf("account detail = %s", jsonOf(ad))
	}

	pa := map[string]any{"account_id": acc.ID, "region": "us-west-1", "image": "ubuntu-24.04", "size": "small", "network": "edge-net",
		"disk_gib": 64, "quantity": 2, "roles": ids("agent", "edge")}
	// Share roles are a schema enum.
	reason(t, ed.fail("eridian_cloud_provision", with(pa, "shares", []map[string]any{{"share_id": f.share, "role": "owner", "path": "/srv/web"}})),
		apiv1.CodeInvalidArgument, "")
	reason(t, ed.fail("eridian_cloud_provision", with(pa, "roles", ids("controller"))), apiv1.CodeInvalidArgument, "")
	pv := ed.preview("eridian_cloud_provision", pa)
	var pp mcpdelivery.ProvisionPreview
	must(t, json.Unmarshal(pv.Preview, &pp))
	if !pv.Impact.Billable || pp.Estimate.MonthlyUSDMicros != 2*(32_000_000+64*80_000) ||
		!strings.Contains(strings.Join(pv.Impact.Summary, " "), "$74.24 per month") {
		t.Fatalf("provision preview = %+v %s", pv.Impact, pv.Preview)
	}
	// The inbound firewall (card CS7): in the estimate and as summary lines.
	sum := strings.Join(pv.Impact.Summary, "\n")
	if fw := pp.Estimate.Firewall; fw == nil || len(fw.Entries) != 3 || fw.Entries[1].Name != "eridian-nodes-edge" ||
		!strings.Contains(sum, "inbound firewall: create security_group eridian-nodes-agent (vpc of edge-net): tcp 7401 from 0.0.0.0/0, ::/0 (open to the internet)") ||
		!strings.Contains(sum, "tcp 7403") || !strings.Contains(sum, "kept when the servers are deleted") ||
		!strings.Contains(sum, "eridian-nodes-control (vpc of edge-net): tcp 22,7405 from 198.51.100.7/32 (the controller's egress address only") {
		t.Fatalf("firewall preview = %s\n%s", sum, jsonOf(pp.Estimate.Firewall))
	}
	var list mcpserver.Page[apiv1.CloudProvision]
	ed.call("eridian_cloud_provisions", nil, &list)
	if len(list.Items) != 0 {
		t.Fatalf("preview provisioned: %s", jsonOf(list))
	}
	reason(t, ed.fail("eridian_cloud_provision", with(with(pa, "quantity", 3), "confirm", pv.Confirmation.Code)),
		apiv1.CodeFailedPrecondition, "impact_changed")
	var p apiv1.CloudProvision
	ed.confirm("eridian_cloud_provision", pa, pv, &p)
	if p.ID == "" || p.Quantity != 2 || p.Estimate.MonthlyUSDMicros != pp.Estimate.MonthlyUSDMicros ||
		!strings.HasPrefix(p.IdempotencyKey, "mcp:") || len(p.Roles) != 2 {
		t.Fatalf("provision = %s", jsonOf(p))
	}
	var st apiv1.CloudProvision
	ed.call("eridian_cloud_provision_status", map[string]any{"provision_id": p.ID}, &st)
	if st.Firewall == nil || len(st.Firewall.Entries) != 3 || st.Firewall.Entries[0].Ports[0] != 7401 || !st.Firewall.Entries[0].Public || st.Firewall.Entries[2].Public {
		t.Fatalf("status firewall = %s", jsonOf(st))
	}
	reason(t, ed.fail("eridian_cloud_provision", with(pa, "confirm", pv.Confirmation.Code)), apiv1.CodeFailedPrecondition, "confirmation_used")
	// A re-spelled code (same bytes, different trailing padding bits) must
	// not pass as a fresh code: it would get a new idempotency key.
	const b64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	code := pv.Confirmation.Code
	alt := code[:len(code)-1] + string(b64[strings.IndexByte(b64, code[len(code)-1])^1])
	reason(t, ed.fail("eridian_cloud_provision", with(pa, "confirm", alt)), apiv1.CodeFailedPrecondition, "confirmation_invalid")
	ed.call("eridian_cloud_provisions", map[string]any{"account_id": acc.ID}, &list)
	if len(list.Items) != 1 {
		t.Fatalf("provisions = %s", jsonOf(list))
	}

	ca := map[string]any{"provision_id": p.ID, "action": "cancel"}
	cv := ed.preview("eridian_cloud_provision_action", ca)
	if !cv.Impact.Disruptive {
		t.Fatalf("cancel impact = %+v", cv.Impact)
	}
	ed.confirm("eridian_cloud_provision_action", ca, cv, &p)
	if p.State != apiv1.CloudCanceled {
		t.Fatalf("canceled = %s", jsonOf(p))
	}
	reason(t, ed.fail("eridian_cloud_provision_action", map[string]any{"provision_id": p.ID, "action": "remove_server", "server_index": 9}),
		apiv1.CodeInvalidArgument, "")

	var chk change
	ed.call("eridian_cloud_account_action", map[string]any{"account_id": acc.ID, "action": "check"}, &chk)
	if !chk.Applied {
		t.Fatalf("check = %+v", chk)
	}
	da := map[string]any{"account_id": acc.ID, "action": "disconnect"}
	var res mcpdelivery.CloudAccountResult
	ed.confirm("eridian_cloud_account_action", da, ed.preview("eridian_cloud_account_action", da), &res)
	if res.Account == nil || res.Account.Status != apiv1.CloudDisconnected {
		t.Fatalf("disconnect = %s", jsonOf(res))
	}
	reason(t, ed.fail("eridian_cloud_provision", pa), apiv1.CodeFailedPrecondition, "account_not_connected")
}
