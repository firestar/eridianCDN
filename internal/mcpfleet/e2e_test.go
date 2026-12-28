package mcpfleet_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/agentsettings"
	"eridian/internal/auth"
	"eridian/internal/certs"
	"eridian/internal/clustersettings"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/enroll/remote"
	"eridian/internal/fleet"
	"eridian/internal/httpapi"
	"eridian/internal/linkpolicy"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpserver"
	"eridian/internal/ops"
	"eridian/internal/publish"
	"eridian/internal/reach"
	"eridian/internal/roles/controller"
	"eridian/internal/secrets"
	"eridian/internal/shares"
	"eridian/internal/store"
	"eridian/internal/telemetry"
	"eridian/internal/transport"
)

const ownerPassword = "correct horse battery"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fixture is a real controller (auth, enrollment, control, shares, fleet,
// telemetry, publish, ops) on httptest with an owner session; isolated
// temp store, no network beyond loopback.
type fixture struct {
	t      *testing.T
	ctx    context.Context
	srv    *httptest.Server
	st     *store.Store
	en     *enroll.Service
	ops    *ops.Service
	cookie *http.Cookie
	csrf   string
	owner  apiv1.User
	clk    *clock
	reg    *mcpserver.Registry
	reps   *reportOverlay
	cset   *clustersettings.Service
	fops   *mcpFileOps // contracts v45, v46: members that take uploads and show files

	mu    sync.Mutex
	links []apiv1.LinkHealth
}

func newFixture(t *testing.T) *fixture { t.Helper(); return newFixtureWrap(t, nil) }

// newFixtureWrap is newFixture with wrap (nil: none) around the server's
// handler, as the controller wraps its API (card D2's nameserver guard).
func newFixtureWrap(t *testing.T, wrap func(a *auth.Service, st *store.Store, next http.Handler) http.Handler) *fixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{t: t, ctx: ctx, st: st, clk: &clock{t: time.Now()}}
	a := auth.New(auth.Static(st), auth.Options{Hasher: auth.Hasher{Iterations: 1000}})
	f.en = enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, "ca")})
	if err := f.en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{})
	if err := ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	f.reps = &reportOverlay{Service: ctl, reps: map[string]map[string]apiv1.ShareReport{}, conn: map[string]apiv1.Connectivity{}}
	f.fops = &mcpFileOps{}
	sh := shares.New(auth.Static(st), shares.Options{Reports: f.reps, FileOps: f.fops, FileReads: f.fops})
	fl := fleet.New(auth.Static(st), ctl, f.en, sh, fleet.Options{})
	// ?share= on link lists: the share's member nodes (as the controller wires it).
	tel := telemetry.New(telemetry.Options{Path: filepath.Join(dir, telemetry.FileName),
		ShareMembers: func(ctx context.Context, share string) (map[string]bool, error) {
			ms, _, err := sh.ListMembers(ctx, share, "", 1000)
			if err != nil {
				return nil, err
			}
			set := map[string]bool{}
			for _, m := range ms {
				set[m.NodeID] = true
			}
			return set, nil
		}})
	tdone := make(chan error, 1)
	go func() { tdone <- tel.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-tdone })
	pub := publish.New(auth.Static(st), publish.Options{})
	f.ops = ops.New(auth.Static(st), ops.Options{Control: ctl, Links: func() ([]apiv1.LinkHealth, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.links), nil
	}})
	f.ops.Start()
	health := httpapi.NewHealth(apiv1.RoleController)
	health.Set(apiv1.HealthOK)
	// The controller's API wiring (roles/controller.Handler): auth routes,
	// feature routes, typed 404s, all behind auth.Protect.
	api := http.NewServeMux()
	a.Routes(api)
	f.en.Routes(api, a)
	ctl.Routes(api, a)
	sh.Routes(api, a)
	fl.Routes(api, a)
	tel.Routes(api, a)
	pub.NodeRoutes(api, a)
	f.ops.Routes(api, a)
	// Runtime settings (card ST1); trust/secret keys and file-credential
	// imports re-authenticate like the controller.
	reauth := func(r *http.Request, pw, code string) (string, error) {
		p, _ := auth.PrincipalFrom(r.Context())
		return a.Reauthenticate(r.Context(), p, pw, code, auth.Client(r))
	}
	f.cset = clustersettings.New(auth.Static(st), clustersettings.Options{Changed: ctl.Notify, Acks: ctl.SettingsAcks, Reauth: reauth})
	f.cset.Routes(api, a)
	// Card ST4: every settings document the MCP settings tools edit.
	transport.New(auth.Static(st), transport.Options{Changed: ctl.Notify, Acks: ctl.TransportAcks}).Routes(api, a)
	agentsettings.New(auth.Static(st), agentsettings.Options{Changed: ctl.Notify, Acks: ctl.AgentAcks, Heartbeat: ctl.HeartbeatSeconds,
		Config: ctl.NodeConfig}).Routes(api, a)
	linkpolicy.New(auth.Static(st), linkpolicy.Options{Changed: ctl.Notify}).Routes(api, a)
	// Card PD1: reach records and controller-dialed enrollments (no dialer:
	// enrollments stay dialing).
	reach.New(auth.Static(st), reach.Options{Enroll: f.en, Control: ctl, Changed: ctl.Notify}).Routes(api, a)
	certs.New(auth.Static(st), certs.Options{Key: func() ([]byte, error) { return make([]byte, 32), nil }}).Routes(api, a)
	remote.New(auth.Static(st), f.en, &config.RemoteEnroll{Targets: []config.RemoteTarget{{Name: "edge-pre-1", Transport: apiv1.RemoteAgent,
		Address: "127.0.0.1:9", HostKey: "SHA256:" + strings.Repeat("A", 43)}}}, remote.Options{Poll: time.Hour}).Routes(api, a)
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "controller", secrets.DirName), Reauth: reauth})
	clustersettings.RegisterKinds(sec)
	pub.RegisterURLKeys(sec)
	sec.Routes(api, a)
	api.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeNotFound, "no route for %s %s", r.Method, r.URL.Path))
	})
	root := http.NewServeMux()
	root.Handle("GET /healthz", health)
	// Exercise the controller's audit query parsing and permission check.
	root.Handle("GET /api/v1/events", controller.Handler(health, a))
	root.Handle("/api/", a.Protect(api))
	var top http.Handler = root
	if wrap != nil {
		top = wrap(a, st, root)
	}
	f.srv = httptest.NewServer(top)
	t.Cleanup(f.srv.Close)
	tok, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, body := f.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: tok,
		Email: "owner@example.com", DisplayName: "Owner", Password: ownerPassword}, "")
	var sess apiv1.Session
	if err := apiv1.Decode(body, apiv1.SchemaSession, &sess); err != nil {
		t.Fatalf("owner setup: %v %s", err, body)
	}
	for _, c := range res.Cookies() {
		if c.Name == auth.CookieName {
			f.cookie = c
		}
	}
	f.csrf, f.owner = sess.CSRFToken, sess.User
	f.reg = mcpserver.NewRegistry(mcpfleet.Module(mcpfleet.Options{Now: f.clk.Now}))
	return f
}

// reportOverlay stands in for agent heartbeats: node reports and
// connectivity set by a test replace the control service's for that node
// (shares.Options.Reports; LostReason and the rest come from control).
type reportOverlay struct {
	*control.Service
	mu   sync.Mutex
	reps map[string]map[string]apiv1.ShareReport
	conn map[string]apiv1.Connectivity
}

func (o *reportOverlay) ShareReports(id string) (map[string]apiv1.ShareReport, time.Time) {
	o.mu.Lock()
	r, ok := o.reps[id]
	o.mu.Unlock()
	if ok {
		return r, time.Now()
	}
	return o.Service.ShareReports(id)
}

func (o *reportOverlay) Connectivity(id string) (apiv1.Connectivity, time.Time) {
	o.mu.Lock()
	c, ok := o.conn[id]
	o.mu.Unlock()
	if ok {
		return c, time.Now()
	}
	return o.Service.Connectivity(id)
}

// report sets node's report for its share and its connectivity.
func (f *fixture) report(node string, c apiv1.Connectivity, rep apiv1.ShareReport) {
	f.reps.mu.Lock()
	defer f.reps.mu.Unlock()
	if f.reps.reps[node] == nil {
		f.reps.reps[node] = map[string]apiv1.ShareReport{}
	}
	f.reps.reps[node][rep.ShareID] = rep
	f.reps.conn[node] = c

}
func (f *fixture) do(method, path string, body any, bearer string) (*http.Response, []byte) {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	} else if f.cookie != nil {
		req.AddCookie(f.cookie)
		req.Header.Set(apiv1.CSRFHeader, f.csrf)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func (f *fixture) issue(name string, perms ...string) apiv1.APICredentialSecret {
	f.t.Helper()
	res, body := f.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
		Name: name, Permissions: perms, Password: ownerPassword}, "")
	var out apiv1.APICredentialSecret
	if res.StatusCode != 201 || apiv1.Decode(body, apiv1.SchemaAPICredentialSecret, &out) != nil {
		f.t.Fatalf("issue %s: %d %s", name, res.StatusCode, body)
	}
	return out
}

// enroll registers a pending node through the real enrollment path.
func (f *fixture) enroll(host string) apiv1.NodeIdentity {
	f.t.Helper()
	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}
	inv, err := f.en.CreateInvitation(f.ctx, owner, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, ExpiresIn: 3600})
	if err != nil {
		f.t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	e, _, err := f.en.Enroll(f.ctx, key.Public(), apiv1.EnrollRequest{Schema: apiv1.SchemaEnrollRequest, Token: inv.Token,
		Hostname: host, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge},
		Version: "1.0.0"}, "127.0.0.1")
	if err != nil {
		f.t.Fatal(err)
	}
	n, err := f.en.GetNode(f.ctx, e.NodeID)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) node(id string) apiv1.NodeIdentity {
	f.t.Helper()
	n, err := f.en.GetNode(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// connect opens an SDK client session as the holder of token.
func (f *fixture) connect(token string) *mcp.ClientSession {
	f.t.Helper()
	cred, err := mcpserver.ParseCredential(token)
	if err != nil {
		f.t.Fatal(err)
	}
	c, err := mcpserver.NewClient(mcpserver.ClientOptions{BaseURL: f.srv.URL, Credential: cred})
	if err != nil {
		f.t.Fatal(err)
	}
	server, _ := f.reg.NewServer(f.ctx, mcpserver.SessionOptions{Controller: c, Credential: cred, Transport: "stdio"})
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(f.ctx, st, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(f.ctx, ct, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { cs.Close() })
	return cs
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	var names []string
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	return names
}

// call runs a tool and decodes its structured result into T; it fails
// the test on a tool error.
func call[T any](t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) T {
	t.Helper()
	res, raw := callRaw(t, cs, name, args)
	if res.IsError {
		t.Fatalf("%s(%v) failed: %s", name, args, raw)
	}
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("%s: %v: %s", name, err, raw)
	}
	return v
}

func callRaw(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s: content %+v", name, res.Content)
	}
	return res, res.Content[0].(*mcp.TextContent).Text
}

// callErr runs a tool that must fail and returns its structured error.
func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) mcpserver.ErrorInfo {
	t.Helper()
	res, raw := callRaw(t, cs, name, args)
	if !res.IsError {
		t.Fatalf("%s(%v) succeeded, want an error: %s", name, args, raw)
	}
	var er mcpserver.ErrorResult
	if err := json.Unmarshal([]byte(raw), &er); err != nil {
		t.Fatalf("error text: %v %s", err, raw)
	}
	return er.Error
}

type change[I, R any] = mcpfleet.ChangeResult[I, R]

// TestDiscoveryFollowsGrants: a read-only credential lists the fleet read
// tools only; an editor lists every fleet tool; hidden writes are not
// callable; eridian_discover explains the missing permission.
func TestDiscoveryFollowsGrants(t *testing.T) {
	f := newFixture(t)
	reader := f.connect(f.issue("reader", "cluster.read", "service.read", "audit.read", "team.read").Token)
	editor := f.connect(f.issue("editor", "cluster.read", "cluster.edit", "service.read", "service.edit", "audit.read", "team.read", "share_content.read").Token)

	// Contents need their own permission, which a reader does not have.
	contents := []string{"eridian_share_file_read"}
	writes := []string{"eridian_share_update", "eridian_share_pause", "eridian_share_member", "eridian_alert_acknowledge",
		"eridian_automation_rule_change", "eridian_automation_approval_change", "eridian_config_retry_reachable",
		"eridian_job_control", "eridian_fleet_action", "eridian_settings_set", "eridian_settings_rollback",
		"eridian_link_policy_change", "eridian_certificate_change", "eridian_remote_enrollment_change", "eridian_credential_change",
		"eridian_listen_change", "eridian_reach_change", "eridian_reach_enrollment_change", "eridian_site_exposure", "eridian_dns_provider_change",
		// card W4
		"eridian_site_change", "eridian_group_change", "eridian_invitation_change", "eridian_node_rename", "eridian_share_change",
		"eridian_share_action", "eridian_notifications_mark_read", "eridian_ops_test_email",
		// contract v45
		"eridian_share_file_upload", "eridian_share_file_delete"}
	rn, en := toolNames(t, reader), toolNames(t, editor)
	for _, name := range mcpfleet.ToolNames {
		write := slices.Contains(writes, name) || slices.Contains(contents, name)
		if slices.Contains(rn, name) == write {
			t.Errorf("reader lists %s = %v, want %v", name, !write, write)
		}
		if !slices.Contains(en, name) {
			t.Errorf("editor lacks %s", name)
		}
	}
	if _, err := reader.CallTool(context.Background(), &mcp.CallToolParams{Name: "eridian_fleet_action",
		Arguments: map[string]any{"action": "hold", "nodes": []any{map[string]any{"id": apiv1.NewID(apiv1.PrefixNode)}}}}); err == nil {
		t.Error("hidden write tool was callable")
	}
	d := call[mcpserver.DiscoverOutput](t, reader, "eridian_discover", map[string]any{"group": "fleet", "limit": 200})
	if d.Total != len(mcpfleet.ToolNames) || d.Available != len(mcpfleet.ToolNames)-len(writes)-len(contents) {
		t.Fatalf("discover total %d available %d", d.Total, d.Available)
	}
	for _, it := range d.Items {
		if slices.Contains(writes, it.Name) && (it.Available || len(it.Missing) != 1 || !strings.HasSuffix(it.Missing[0], ".edit") || it.ReadOnly) {
			t.Errorf("discover %+v", it)
		}
		if !slices.Contains(writes, it.Name) && !it.ReadOnly {
			t.Errorf("read tool %s not read-only", it.Name)
		}
	}
	// Tool schemas: enums for small sets, bounded pages, mode/confirmation.
	for tool, err := range editor.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name != "eridian_fleet_action" {
			continue
		}
		b, _ := json.Marshal(tool.InputSchema)
		s := string(b)
		for _, want := range []string{`"decommission"`, `"preview"`, `"apply"`, `"maxItems":100`, `"confirmation"`} {
			if !strings.Contains(s, want) {
				t.Errorf("fleet_action schema lacks %s: %s", want, s)
			}
		}
		if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
			t.Errorf("fleet_action not marked destructive")
		}
	}
}

// TestInventoryAndFleetActions: enrollment status and inventory reads,
// approve with fingerprints through preview + confirmation, refusals,
// confirmation binding and reuse, and the controller's revision check
// catching a change made between preview and apply.
func TestInventoryAndFleetActions(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	n1, n2, n3 := f.enroll("edge-01"), f.enroll("edge-02"), f.enroll("edge-03")

	es := call[mcpfleet.EnrollmentOutput](t, cs, "eridian_enrollment_status", map[string]any{})
	// The fixture serves remote enrollment (card ST4), so it is available.
	if es.Counts.Pending != 3 || len(es.Pending) != 3 || es.RemoteUnavailable != "" || len(es.Remote) != 0 || es.Next == "" {
		t.Fatalf("enrollment = %+v", es)
	}
	for _, p := range es.Pending {
		if !strings.HasPrefix(p.Fingerprint, "sha256:") || p.Revision == 0 {
			t.Fatalf("pending row %+v", p)
		}
	}
	page := call[mcpfleet.FleetListOutput](t, cs, "eridian_fleet_list", map[string]any{"membership": "pending", "limit": 2})
	if len(page.Items) != 2 || !page.HasMore || page.Matching != 3 {
		t.Fatalf("page 1 = %+v", page)
	}
	page2 := call[mcpfleet.FleetListOutput](t, cs, "eridian_fleet_list", map[string]any{"membership": "pending", "limit": 2, "cursor": page.NextCursor})
	if len(page2.Items) != 1 || page2.HasMore || page2.Items[0].ID == page.Items[0].ID {
		t.Fatalf("page 2 = %+v", page2)
	}
	if e := callErr(t, cs, "eridian_fleet_list", map[string]any{"membership": "bogus"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("bad enum: %+v", e)
	}
	if e := callErr(t, cs, "eridian_fleet_list", map[string]any{"limit": 500}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("limit bound: %+v", e)
	}

	// Approve preview: two right fingerprints, one wrong.
	wrong := "sha256:" + strings.Repeat("0", 64)
	approve := map[string]any{"action": "approve", "nodes": []any{
		map[string]any{"id": n1.ID, "fingerprint": n1.Fingerprint},
		map[string]any{"id": n2.ID, "fingerprint": n2.Fingerprint},
		map[string]any{"id": n3.ID, "fingerprint": wrong}}}
	pv := call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", approve)
	if pv.Applied || pv.Mode != "preview" || !pv.Disruptive || !pv.RequiresConfirmation || pv.Confirmation == "" ||
		pv.Impact.WillChange != 2 || pv.Impact.Refused != 1 || pv.ConfirmationExpires == nil {
		t.Fatalf("preview = %+v", pv)
	}
	if f.node(n1.ID).Membership != apiv1.MembershipPending {
		t.Fatal("preview changed the node")
	}
	if !strings.Contains(pv.Impact.Nodes[2].Problem, "does not match") {
		t.Fatalf("wrong fingerprint not flagged: %+v", pv.Impact.Nodes[2])
	}
	// Disruptive apply needs the confirmation.
	apply := func(args map[string]any, conf string) map[string]any {
		out := map[string]any{"mode": "apply"}
		for k, v := range args {
			out[k] = v
		}
		if conf != "" {
			out["confirmation"] = conf
		}
		return out
	}
	if e := callErr(t, cs, "eridian_fleet_action", apply(approve, "")); e.Code != apiv1.CodeFailedPrecondition || e.Field != "confirmation" {
		t.Fatalf("apply without confirmation: %+v", e)
	}
	// A confirmation binds the exact request.
	other := map[string]any{"action": "approve", "nodes": []any{map[string]any{"id": n1.ID, "fingerprint": n1.Fingerprint}}}
	if e := callErr(t, cs, "eridian_fleet_action", apply(other, pv.Confirmation)); e.Code != apiv1.CodeInvalidArgument || e.Field != "confirmation" {
		t.Fatalf("mismatched confirmation: %+v", e)
	}
	done := call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", apply(approve, pv.Confirmation))
	if !done.Applied || done.Result == nil || done.Result.Succeeded != 2 || done.Result.Failed != 1 {
		t.Fatalf("apply = %+v", done)
	}
	if f.node(n1.ID).Membership != apiv1.MembershipApproved || f.node(n3.ID).Membership != apiv1.MembershipPending {
		t.Fatal("approve not applied as previewed")
	}
	if f.node(n1.ID).Delivery != apiv1.DeliveryHeld {
		t.Fatal("approved node left delivery hold")
	}
	// Single use.
	if e := callErr(t, cs, "eridian_fleet_action", apply(approve, pv.Confirmation)); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("reused confirmation: %+v", e)
	}

	// Concurrency: release previewed, the node changes (owner puts it in
	// maintenance in the console), apply is refused by the controller.
	release := map[string]any{"action": "release", "nodes": []any{map[string]any{"id": n1.ID}}, "reason": "go live"}
	pv = call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", release)
	if pv.Impact.WillChange != 1 || pv.Impact.Nodes[0].Change != "delivery held -> active" {
		t.Fatalf("release preview = %+v", pv)
	}
	cur := f.node(n1.ID)
	if res, body := f.do("POST", "/api/v1/fleet/actions", apiv1.FleetAction{Schema: apiv1.SchemaFleetAction, Action: apiv1.FleetMaintenanceOn,
		Nodes: []apiv1.FleetActionTarget{{ID: n1.ID, Revision: cur.Revision}}}, ""); res.StatusCode != 200 {
		t.Fatalf("console change: %d %s", res.StatusCode, body)
	}
	stale := call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", apply(release, pv.Confirmation))
	if stale.Result == nil || stale.Result.Failed != 1 || stale.Result.Items[0].Error == nil ||
		stale.Result.Items[0].Error.Code != apiv1.CodeRevisionMismatch || f.node(n1.ID).Delivery != apiv1.DeliveryHeld {
		t.Fatalf("stale apply = %+v", stale)
	}
	// Non-disruptive actions apply directly with explicit revisions.
	off := map[string]any{"action": "maintenance_off", "mode": "apply", "nodes": []any{map[string]any{"id": n1.ID}}}
	if e := callErr(t, cs, "eridian_fleet_action", off); e.Code != apiv1.CodeInvalidArgument || e.Field != "nodes[0].revision" {
		t.Fatalf("apply without revision: %+v", e)
	}
	off["nodes"] = []any{map[string]any{"id": n1.ID, "revision": f.node(n1.ID).Revision}}
	ok := call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", off)
	if ok.Disruptive || ok.Result.Succeeded != 1 || f.node(n1.ID).Maintenance {
		t.Fatalf("maintenance_off = %+v", ok)
	}

	// Node detail.
	ng := call[mcpfleet.NodeGetOutput](t, cs, "eridian_node_get", map[string]any{"node_id": n1.ID})
	if ng.Node.ID != n1.ID || ng.Health == nil || ng.Health.Membership != apiv1.MembershipApproved || ng.Memberships == nil || ng.Services == nil {
		t.Fatalf("node_get = %+v", ng)
	}
	if e := callErr(t, cs, "eridian_node_get", map[string]any{"node_id": "node_bad"}); e.Code != apiv1.CodeInvalidArgument || e.Field != "node_id" {
		t.Fatalf("bad id: %+v", e)
	}
	if e := callErr(t, cs, "eridian_node_get", map[string]any{"node_id": apiv1.NewID(apiv1.PrefixNode)}); e.Code != apiv1.CodeNotFound {
		t.Fatalf("missing node: %+v", e)
	}

	// Expiry: a confirmation older than ConfirmTTL is refused.
	hold := map[string]any{"action": "hold", "nodes": []any{map[string]any{"id": n2.ID}}}
	pv = call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", map[string]any{"action": "revoke",
		"nodes": []any{map[string]any{"id": n2.ID}}})
	f.clk.Add(mcpfleet.ConfirmTTL + time.Second)
	if e := callErr(t, cs, "eridian_fleet_action", apply(map[string]any{"action": "revoke", "nodes": []any{map[string]any{"id": n2.ID}}},
		pv.Confirmation)); e.Code != apiv1.CodeFailedPrecondition || !strings.Contains(e.Message, "expired") {
		t.Fatalf("expired confirmation: %+v", e)
	}
	// Holding an already held node changes nothing and issues no confirmation.
	pv = call[change[mcpfleet.FleetImpact, apiv1.FleetActionResult]](t, cs, "eridian_fleet_action", hold)
	if pv.Impact.Unchanged != 1 || pv.Confirmation != "" {
		t.Fatalf("no-op hold = %+v", pv)
	}
	if f.node(n2.ID).Membership != apiv1.MembershipApproved {
		t.Fatal("expired confirmation revoked the node")
	}
}

// TestSharesReplicationPlacement: share reads, scoped policy edits with
// before/after and a placement dry run, pause/resume, membership
// set/change/remove with disruption rules and revision checks, transfer
// backlog and telemetry reads.
func TestSharesReplicationPlacement(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	n1, n2 := f.enroll("rep-01"), f.enroll("rep-02")
	for _, n := range []apiv1.NodeIdentity{n1, n2} {
		if _, err := f.en.Approve(f.ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}, n.ID, n.Revision, n.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	res, body := f.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "media"}, "")
	var sh apiv1.Share
	if res.StatusCode != 201 || json.Unmarshal(body, &sh) != nil {
		t.Fatalf("create share: %d %s", res.StatusCode, body)
	}
	apply := func(args map[string]any, conf string) map[string]any {
		out := map[string]any{"mode": "apply"}
		for k, v := range args {
			out[k] = v
		}
		if conf != "" {
			out["confirmation"] = conf
		}
		return out
	}

	// Membership: a new one is not disruptive and applies with its preview.
	set := map[string]any{"share_id": sh.ID, "node_id": n1.ID, "action": "set", "path": "/srv/media", "role": "read_write"}
	mp := call[change[mcpfleet.MemberImpact, mcpfleet.MemberResult]](t, cs, "eridian_share_member", set)
	if mp.Disruptive || mp.Impact.Exists || mp.Confirmation == "" || !strings.Contains(mp.Impact.Change, "place share media") {
		t.Fatalf("member preview = %+v", mp)
	}
	mr := call[change[mcpfleet.MemberImpact, mcpfleet.MemberResult]](t, cs, "eridian_share_member", apply(set, mp.Confirmation))
	if !mr.Applied || mr.Result.Member == nil || mr.Result.Member.Path != "/srv/media" {
		t.Fatalf("member apply = %+v", mr)
	}
	set2 := map[string]any{"share_id": sh.ID, "node_id": n2.ID, "action": "set", "path": "/srv/media", "role": "receive_only"}
	mp = call[change[mcpfleet.MemberImpact, mcpfleet.MemberResult]](t, cs, "eridian_share_member", set2)
	call[change[mcpfleet.MemberImpact, mcpfleet.MemberResult]](t, cs, "eridian_share_member", apply(set2, mp.Confirmation))
	// Changing the folder is disruptive.
	move := map[string]any{"share_id": sh.ID, "node_id": n2.ID, "action": "set", "path": "/srv/media2"}
	mp = call[change[mcpfleet.MemberImpact, mcpfleet.MemberResult]](t, cs, "eridian_share_member", move)
	if !mp.Disruptive || mp.Impact.Before == nil || mp.Impact.After.Role != apiv1.ShareReceiveOnly {
		t.Fatalf("move preview = %+v", mp)
	}
	withRev := apply(move, "")
	withRev["revision"] = mp.Impact.Revision
	if e := callErr(t, cs, "eridian_share_member", withRev); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("disruptive member change without confirmation: %+v", e)
	}

	sg := call[mcpfleet.ShareGetOutput](t, cs, "eridian_share_get", map[string]any{"share_id": sh.ID})
	if sg.Share.ID != sh.ID || len(sg.Members) != 2 || sg.MemberStates["pending"] != 2 {
		t.Fatalf("share_get = %+v", sg)
	}
	sl := call[mcpserver.Page[apiv1.Share]](t, cs, "eridian_share_list", map[string]any{})
	if len(sl.Items) != 1 || sl.Items[0].Name != "media" {
		t.Fatalf("share_list = %+v", sl)
	}

	// Scoped policy edit: shorter retention, new exclusion and placement
	// are disruptive; the preview shows each change and a placement plan.
	edit := map[string]any{"share_id": sh.ID, "retention": map[string]any{"days": 7}, "add_exclusions": []any{"*.tmp"},
		"placement": map[string]any{"copies": 1}}
	up := call[change[mcpfleet.ShareImpact, apiv1.Share]](t, cs, "eridian_share_update", edit)
	if !up.Disruptive || len(up.DisruptiveReasons) != 3 || len(up.Impact.Changes) != 3 || up.Impact.PlacementAfter == nil ||
		up.Impact.PlacementAfter.Mode != "hashed" || up.Impact.PlacementBefore == nil || up.Impact.PlacementBefore.Mode != "full" || up.Impact.Members != 2 {
		t.Fatalf("update preview = %+v", up)
	}
	var cur apiv1.Share
	_, body = f.do("GET", "/api/v1/shares/"+sh.ID, nil, "")
	_ = json.Unmarshal(body, &cur)
	if cur.Revision != sh.Revision || cur.Policy.Retention.Days != 14 {
		t.Fatal("preview changed the share")
	}
	ua := call[change[mcpfleet.ShareImpact, apiv1.Share]](t, cs, "eridian_share_update", apply(edit, up.Confirmation))
	if !ua.Applied || ua.Result.Policy.Retention.Days != 7 || ua.Result.Policy.Retention.Versions != 10 ||
		!slices.Equal(ua.Result.Policy.Exclusions, []string{"*.tmp"}) || ua.Result.Policy.Placement == nil || ua.Result.Policy.Placement.Copies != 1 ||
		ua.Result.Policy.Schedule.Mode != apiv1.ScheduleContinuous {
		t.Fatalf("update apply = %+v", ua)
	}
	// A non-disruptive edit applies with the revision; a stale one fails.
	desc := map[string]any{"share_id": sh.ID, "description": "renders", "mode": "apply", "revision": sh.Revision}
	if e := callErr(t, cs, "eridian_share_update", desc); e.Code != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale revision: %+v", e)
	}
	desc["revision"] = ua.Result.Revision
	d := call[change[mcpfleet.ShareImpact, apiv1.Share]](t, cs, "eridian_share_update", desc)
	if d.Disruptive || !d.Applied || d.Result.Description != "renders" || d.Result.Policy.Retention.Days != 7 {
		t.Fatalf("description edit = %+v", d)
	}
	if e := callErr(t, cs, "eridian_share_update", map[string]any{"share_id": sh.ID, "remove_exclusions": []any{"*.nope"}}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown exclusion: %+v", e)
	}
	if e := callErr(t, cs, "eridian_share_update", map[string]any{"share_id": sh.ID, "placement": map[string]any{"copies": 99}}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("copies bound: %+v", e)
	}

	// Placement reads and dry runs.
	pl := call[apiv1.SharePlacementStatus](t, cs, "eridian_share_placement", map[string]any{"share_id": sh.ID})
	if pl.Mode != apiv1.PlacementHashed || pl.Placement.Copies != 1 {
		t.Fatalf("placement = %+v", pl)
	}
	dry := call[apiv1.SharePlacementStatus](t, cs, "eridian_share_placement", map[string]any{"share_id": sh.ID, "full_replication": true})
	if dry.Mode != apiv1.PlacementFull {
		t.Fatalf("dry run = %+v", dry)
	}

	// Pause is disruptive; resume applies directly.
	pause := map[string]any{"share_id": sh.ID, "paused": true, "reason": "maintenance window"}
	pp := call[change[mcpfleet.PauseImpact, mcpfleet.PauseResult]](t, cs, "eridian_share_pause", pause)
	if !pp.Disruptive || pp.Impact.Members != 2 || pp.Confirmation == "" {
		t.Fatalf("pause preview = %+v", pp)
	}
	pa := call[change[mcpfleet.PauseImpact, mcpfleet.PauseResult]](t, cs, "eridian_share_pause", apply(pause, pp.Confirmation))
	if !pa.Applied || pa.Result.Share == nil || !pa.Result.Share.Paused || pa.Result.Share.PauseReason != "maintenance window" {
		t.Fatalf("pause apply = %+v", pa)
	}
	resume := map[string]any{"share_id": sh.ID, "paused": false, "mode": "apply", "revision": pa.Result.Share.Revision}
	rs := call[change[mcpfleet.PauseImpact, mcpfleet.PauseResult]](t, cs, "eridian_share_pause", resume)
	if rs.Disruptive || !rs.Applied || rs.Result.Share.Paused {
		t.Fatalf("resume = %+v", rs)
	}

	// Transfers: links between the share's members and their backlog.
	tl := call[mcpfleet.TransferListOutput](t, cs, "eridian_transfer_list", map[string]any{"share_id": sh.ID, "state": "failing"})
	if tl.Items == nil || tl.Backlog == nil || len(tl.Backlog.Members) != 2 {
		t.Fatalf("transfers = %+v", tl)
	}
	if e := callErr(t, cs, "eridian_transfer_list", map[string]any{"state": "flapping"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("bad state: %+v", e)
	}
	// Site-to-site links (GET /api/v1/telemetry/site-links).
	if sl := call[mcpfleet.TransferListOutput](t, cs, "eridian_transfer_list", map[string]any{"sites": true}); sl.Items == nil || sl.Backlog != nil {
		t.Fatalf("site links = %+v", sl)
	}
	if e := callErr(t, cs, "eridian_transfer_list", map[string]any{"sites": true, "share_id": sh.ID}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("sites with share_id: %+v", e)
	}
	// Telemetry.
	tf := call[mcpfleet.TelemetryOutput](t, cs, "eridian_telemetry", map[string]any{"scope": "fleet", "range": "6h", "include_points": true})
	if tf.Fleet == nil || tf.Range != "6h" || tf.BucketSeconds == 0 || tf.Totals.Buckets == 0 || len(tf.NodePoints) != tf.Totals.Buckets {
		t.Fatalf("fleet telemetry = %+v", tf)
	}
	tn := call[mcpfleet.TelemetryOutput](t, cs, "eridian_telemetry", map[string]any{"scope": "node", "node_id": n1.ID})
	if tn.Node == nil || tn.Node.NodeID != n1.ID || tn.NodePoints != nil {
		t.Fatalf("node telemetry = %+v", tn)
	}
	if e := callErr(t, cs, "eridian_telemetry", map[string]any{"scope": "link", "from": n1.ID}); e.Code != apiv1.CodeInvalidArgument || e.Field != "to" {
		t.Fatalf("link without to: %+v", e)
	}
	if e := callErr(t, cs, "eridian_telemetry", map[string]any{"scope": "fleet", "range": "7d"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("bad range: %+v", e)
	}

	// Removing a membership is disruptive; with the confirmation it is gone.
	rm := map[string]any{"share_id": sh.ID, "node_id": n2.ID, "action": "remove"}
	rp := call[change[mcpfleet.MemberImpact, mcpfleet.MemberResult]](t, cs, "eridian_share_member", rm)
	if !rp.Disruptive || !strings.Contains(rp.Impact.Change, "files stay") {
		t.Fatalf("remove preview = %+v", rp)
	}
	ra := call[change[mcpfleet.MemberImpact, mcpfleet.MemberResult]](t, cs, "eridian_share_member", apply(rm, rp.Confirmation))
	if !ra.Result.Removed {
		t.Fatalf("remove = %+v", ra)
	}
	if r, _ := f.do("GET", "/api/v1/shares/"+sh.ID+"/members/"+n2.ID, nil, ""); r.StatusCode != 404 {
		t.Fatalf("membership still there: %d", r.StatusCode)
	}
}

// TestAlertsJobsAndRedaction: alerts opened by a real automation rule are
// listed, read and acknowledged as the owner; ops jobs are listed, read
// with secrets redacted, canceled (confirmed) and retried.
func TestAlertsJobsAndRedaction(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}
	a, b := f.enroll("ops-01"), f.enroll("ops-02")
	for _, n := range []apiv1.NodeIdentity{a, b} {
		if _, err := f.en.Approve(f.ctx, owner, n.ID, n.Revision, n.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.ops.CreateRule(f.ctx, owner, apiv1.AutomationRuleRequest{Schema: apiv1.SchemaAutomationRuleRequest,
		AutomationRuleSpec: apiv1.AutomationRuleSpec{Name: "Failing links", Enabled: true, Condition: apiv1.CondLinkFailing,
			Action: apiv1.ActionAlert, Consecutive: 1}}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.links = []apiv1.LinkHealth{{FromNodeID: a.ID, ToNodeID: b.ID, State: apiv1.LinkFailing, WindowSeconds: 900, Requests: 100,
		Failures: 90, Reason: "90 of 100 requests failed"}}
	f.mu.Unlock()
	if err := f.ops.Evaluate(f.ctx); err != nil {
		t.Fatal(err)
	}
	al := call[mcpfleet.AlertListOutput](t, cs, "eridian_alert_list", map[string]any{"state": "open"})
	if len(al.Items) != 1 || al.Counts.Open != 1 || al.Items[0].Source != apiv1.AlertSourceRule {
		t.Fatalf("alerts = %+v", al)
	}
	id := al.Items[0].ID
	if g := call[apiv1.Alert](t, cs, "eridian_alert_get", map[string]any{"alert_id": id}); g.ID != id || g.AcknowledgedAt != nil {
		t.Fatalf("alert_get = %+v", g)
	}
	ack := call[apiv1.Alert](t, cs, "eridian_alert_acknowledge", map[string]any{"alert_id": id})
	if ack.AcknowledgedAt == nil || ack.AcknowledgedBy != f.owner.ID {
		t.Fatalf("ack = %+v", ack)
	}
	if e := callErr(t, cs, "eridian_alert_list", map[string]any{"source": "email"}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("bad source: %+v", e)
	}

	// An ops job whose payload carries secrets (a misbehaving producer).
	secret := apiv1.APICredentialTokenPrefix + strings.Repeat("Z", 43)
	payload, _ := json.Marshal(map[string]any{"node_id": a.ID, "password": "hunter2", "note": "use " + secret,
		"nested": map[string]any{"smtp_token": "abc", "port": 25}})
	j, err := f.st.Enqueue(f.ctx, store.JobSpec{Type: ops.JobAction, Payload: payload, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	jl := call[mcpfleet.JobListOutput](t, cs, "eridian_job_list", map[string]any{"type": "ops."})
	if len(jl.Items) == 0 || jl.Counts.Queued == 0 {
		t.Fatalf("jobs = %+v", jl)
	}
	res, raw := callRaw(t, cs, "eridian_job_get", map[string]any{"job_id": j.ID})
	if res.IsError || strings.Contains(raw, "hunter2") || strings.Contains(raw, secret) || strings.Contains(raw, `"abc"`) ||
		!strings.Contains(raw, a.ID) || !strings.Contains(raw, mcpfleet.Redacted) || !strings.Contains(raw, `"port":25`) {
		t.Fatalf("job_get not redacted: %s", raw)
	}
	var jd mcpfleet.JobDetail
	_ = json.Unmarshal([]byte(raw), &jd)
	if !jd.Cancelable || jd.Subject == nil || jd.Subject.ID != a.ID || len(jd.Timeline) == 0 {
		t.Fatalf("job detail = %+v", jd)
	}

	// Cancel: disruptive, confirmed; then retry applies directly.
	cancel := map[string]any{"job_id": j.ID, "action": "cancel"}
	cp := call[change[mcpfleet.JobImpact, mcpfleet.JobRow]](t, cs, "eridian_job_control", cancel)
	if !cp.Disruptive || cp.Confirmation == "" {
		t.Fatalf("cancel preview = %+v", cp)
	}
	if e := callErr(t, cs, "eridian_job_control", map[string]any{"job_id": j.ID, "action": "cancel", "mode": "apply"}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("cancel without confirmation: %+v", e)
	}
	ca := call[change[mcpfleet.JobImpact, mcpfleet.JobRow]](t, cs, "eridian_job_control",
		map[string]any{"job_id": j.ID, "action": "cancel", "mode": "apply", "confirmation": cp.Confirmation})
	if !ca.Applied || ca.Result.State != apiv1.JobCanceled {
		t.Fatalf("cancel = %+v", ca)
	}
	rt := call[change[mcpfleet.JobImpact, mcpfleet.JobRow]](t, cs, "eridian_job_control", map[string]any{"job_id": j.ID, "action": "retry", "mode": "apply"})
	if !rt.Applied || rt.Result.State != apiv1.JobQueued {
		t.Fatalf("retry = %+v", rt)
	}
	if e := callErr(t, cs, "eridian_job_control", map[string]any{"job_id": j.ID, "action": "retry"}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("retry of a queued job: %+v", e)
	}
	// A job owned by another feature is refused.
	other, _ := f.st.Enqueue(f.ctx, store.JobSpec{Type: "cloud.provision", Payload: json.RawMessage(`{}`)})
	if e := callErr(t, cs, "eridian_job_control", map[string]any{"job_id": other.ID, "action": "cancel"}); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("foreign job: %+v", e)
	}
}
