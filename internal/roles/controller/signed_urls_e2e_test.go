package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/nodesettings"
	"eridian/internal/publish"
	"eridian/internal/secrets"
	"eridian/internal/store"
	"eridian/internal/urlsign"
)

func signingData(b byte) json.RawMessage {
	return json.RawMessage(`{"key":"` + urlsign.FormatKey(bytes.Repeat([]byte{b}, 32)) + `"}`)
}

// TestSignedURLsEndToEnd: a key and a signed service made through the API,
// links through a real enrolled edge, key rotation, and the edge restarting
// with the controller up and down. Keys never reach the edge's disk.
func TestSignedURLsEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("enrolls a linux node")
	}
	const password = "correct horse battery"
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	var pub *publish.Service
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond,
		URLKey: func(ctx context.Context, id string) ([]byte, error) { return pub.URLSigningKey(ctx, id) }})
	pubOpts := PublishOptions(ctl, slog.New(slog.DiscardHandler))
	pubOpts.AllowOriginNetworks = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	pub = publish.New(auth.Static(st), pubOpts)
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "secrets"),
		Reauth: func(r *http.Request, password, code string) (string, error) {
			p, _ := auth.PrincipalFrom(r.Context())
			return a.Reauthenticate(r.Context(), p, password, code, auth.Client(r))
		}})
	pub.RegisterURLKeys(sec)
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		pub.Routes(mux, a)
		sec.Routes(mux, a)
	}))
	defer api.Close()

	// The node listener, which the test takes down and up again.
	addr := "127.0.0.1:0"
	listen := func() (stop func()) {
		srv := &httpapi.Server{Label: "controller.nodes", Addr: addr, TLSConfig: en.ServerTLSConfig(),
			Handler: NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(ctl, en)), Drain: 100 * time.Millisecond}
		nctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- srv.Run(nctx) }()
		for srv.BoundAddr() == nil {
			time.Sleep(time.Millisecond)
		}
		addr = srv.BoundAddr().String()
		return func() { cancel(); <-done }
	}
	stopNodes := listen()
	defer func() { stopNodes() }()

	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: password}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}
	decode := func(r reply, status int, schema string, v any) {
		t.Helper()
		if r.status != status || apiv1.Decode([]byte(r.body), schema, v) != nil {
			t.Fatalf("%s: %d %s", schema, r.status, r.body)
		}
	}
	rev := func(n uint64) map[string]string { return map[string]string{"If-Match": apiv1.ETag(n)} }

	inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	nodeData := filepath.Join(dir, "nodedata")
	roles := []apiv1.Role{apiv1.RoleEdge}
	c := enroll.NewClient(filepath.Join(nodeData, enroll.IdentityDir), "https://"+addr, nil)
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "fra-edge-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: roles, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if r := owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive}, rev(2)); r.status != 200 {
		t.Fatalf("delivery: %d %s", r.status, r.body)
	}

	var logs lockedBuffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// start runs the edge as roles/edge wires it, from what is on its disk.
	start := func() (base string, stop func()) {
		c := enroll.NewClient(filepath.Join(nodeData, enroll.IdentityDir), "https://"+addr, nil)
		if err := c.Load(); err != nil {
			t.Fatal(err)
		}
		ag := control.NewAgent(c, filepath.Join(nodeData, control.Dir), "test", roles, log)
		ag.MaxBackoff = 100 * time.Millisecond
		proxy := &publish.Proxy{Dir: filepath.Join(nodeData, "cache"), Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, Snapshots: ag, Log: log}
		edge := &publish.Edge{Snapshots: ag, Proxy: proxy, LastContact: func() time.Time { return ag.Status().LastContact }, Log: log}
		ag.EdgeReport = edge.Report
		ap := &nodesettings.Applier{Snapshots: ag, Log: log, RetryEvery: 50 * time.Millisecond, URLKeys: &nodesettings.URLKeys{}, URLKeySource: ag}
		edge.Keys = ap.URLKeys
		srv := httptest.NewServer(edge.Handler(apiv1.ListenerHTTP))
		actx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for _, run := range []func(context.Context) error{ag.Run, ap.Run} {
			wg.Add(1)
			go func() { defer wg.Done(); run(actx) }()
		}
		return srv.URL, func() { cancel(); wg.Wait(); srv.Close() }
	}
	edgeURL, stopEdge := start()
	defer func() { stopEdge() }()

	get := func(link string) (int, string) {
		t.Helper()
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("GET", edgeURL+u.RequestURI(), nil)
		req.Host = "s.example.test"
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	wait := func(what string, want int, link string) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			code, body := get(link)
			if code == want {
				return
			}
			if code == 200 && want == 503 { // without keys: not even once
				t.Fatalf("%s: served", what)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d %s, want %d", what, code, body, want)
			}
		}
	}

	// ---- keys: a fresh password, never shown again ----
	create := func(name string, b byte, pw string) reply {
		return owner.do("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: apiv1.CredentialKindURLSigning,
			Name: name, Data: signingData(b), CredentialReauth: apiv1.CredentialReauth{Password: pw}}, nil)
	}
	for _, pw := range []string{"", "wrong password"} {
		if r := create("one", 1, pw); r.status < 400 {
			t.Fatalf("key created with password %q: %s", pw, r.body)
		}
	}
	var k1, k2 apiv1.StoredCredential
	r = create("one", 1, password)
	decode(r, 201, apiv1.SchemaStoredCredential, &k1)
	decode(create("two", 2, password), 201, apiv1.SchemaStoredCredential, &k2)
	if strings.Contains(r.body, "AQEB") {
		t.Errorf("the key comes back: %s", r.body)
	}

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=300")
		fmt.Fprint(w, "origin ", r.URL)
	}))
	defer origin.Close()
	req := proxyReq("signed", "s.example.test", origin.URL, "", nil)
	req.Targets = apiv1.ServiceTargets{NodeIDs: []string{e.NodeID}}
	req.PathPrefix, req.Cache = "/", &apiv1.CachePolicy{}
	req.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{k1.ID}}
	var sv apiv1.Service
	decode(owner.do("POST", "/api/v1/services", req, nil), 201, apiv1.SchemaService, &sv)

	link := func() string {
		t.Helper()
		r := owner.do("POST", "/api/v1/services/"+sv.ID+"/signed-links", apiv1.SignedLinkRequest{Schema: apiv1.SchemaSignedLinkRequest, Path: "/a b.txt",
			Query: "v=2", ExpiresInSeconds: 600}, nil)
		var l apiv1.SignedLink
		decode(r, 201, apiv1.SchemaSignedLink, &l)
		if r.res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("a link may be cached: %v", r.res.Header)
		}
		return l.URL
	}
	first := link()
	wait("first link", 200, first)
	if code, body := get(first); code != 200 || body != "origin /a%20b.txt?v=2" {
		t.Errorf("%d %s", code, body)
	}
	if code, _ := get("http://s.example.test/a%20b.txt?v=2"); code != 403 {
		t.Errorf("unsigned: %d", code)
	}
	if code, _ := get(strings.Replace(first, "v=2", "v=3", 1)); code != 403 {
		t.Errorf("tampered: %d", code)
	}
	old := urlsign.Link{ServiceID: sv.ID, Expires: time.Now().Add(-2 * time.Minute).Unix(), Path: "/a b.txt"}
	if code, body := get("http://s.example.test" + old.Target(bytes.Repeat([]byte{1}, 32))); code != 403 || !strings.Contains(body, "link_expired") {
		t.Errorf("expired: %d %s", code, body)
	}
	// A misspelled restriction must not give an unrestricted link.
	owner.do("POST", "/api/v1/services/"+sv.ID+"/signed-links", map[string]any{"schema": apiv1.SchemaSignedLinkRequest, "path": "/a", "expires_in_seconds": 60,
		"clientip": "192.0.2.1"}, nil).expectReason(t, 400, apiv1.CodeInvalidArgument, "unknown_field")
	owner.do("POST", "/api/v1/credentials/"+k1.ID+"/rotate", apiv1.StoredCredentialRotation{Schema: apiv1.SchemaStoredCredentialRotation, Data: signingData(3),
		CredentialReauth: apiv1.CredentialReauth{Password: password}}, rev(k1.Revision)).expectReason(t, 422, apiv1.CodeFailedPrecondition, "credential_in_use")

	// ---- restart: with the controller, then without it ----
	stopEdge()
	edgeURL, stopEdge = start()
	wait("restart with the controller up", 200, first)
	stopEdge()
	stopNodes()
	edgeURL, stopEdge = start()
	wait("restart with the controller down", 503, first)
	time.Sleep(300 * time.Millisecond) // a few retries
	for _, l := range []string{first, "http://s.example.test/a%20b.txt?v=2"} {
		if code, _ := get(l); code != 503 {
			t.Errorf("without keys: %d", code)
		}
	}
	stopNodes = listen()
	wait("the controller is back", 200, first)

	// ---- rotation ----
	put := func(keys ...string) {
		t.Helper()
		req.SignedURLs = &apiv1.SignedURLs{KeyIDs: keys}
		decode(owner.do("PUT", "/api/v1/services/"+sv.ID, req, rev(sv.Revision)), 200, apiv1.SchemaService, &sv)
	}
	put(k2.ID, k1.ID)
	second := link() // signed with the new key
	wait("new key", 200, second)
	wait("old key, during rotation", 200, first)
	put(k2.ID)
	wait("old key, after rotation", 403, first)
	wait("new key alone", 200, second)
	if r := owner.do("DELETE", "/api/v1/credentials/"+k1.ID, nil, rev(k1.Revision)); r.status != 204 {
		t.Errorf("delete the retired key: %d %s", r.status, r.body)
	}

	// ---- nothing of it is written anywhere ----
	evs, err := st.Events(ctx, store.EventQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(evs)
	places := map[string]string{"events": string(b), "edge log": logs.String()}
	filepath.WalkDir(nodeData, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			places[p] = string(b)
		}
		return nil
	})
	for where, text := range places {
		for _, s := range []string{"eri_sig", urlsign.FormatKey(bytes.Repeat([]byte{1}, 32)), urlsign.FormatKey(bytes.Repeat([]byte{2}, 32))} {
			if strings.Contains(text, s) {
				t.Errorf("%s contains %.8s...", where, s)
			}
		}
	}
	if !strings.Contains(places["events"], "service.link_created") {
		t.Error("links are not audited")
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// TestScopedSigningKeys: a customer's operator may use, reorder and remove
// the signing keys of its service and make links, but only infrastructure
// scope may add a key.
func TestScopedSigningKeys(t *testing.T) {
	f := newSecFixture(t)
	keys := make([]string, 3)
	if err := f.st.Update(context.Background(), func(tx *store.Tx) error {
		for i := range keys {
			keys[i] = apiv1.NewID(apiv1.PrefixStoredCredential)
			b, _ := json.Marshal(apiv1.StoredCredential{Schema: apiv1.SchemaStoredCredential, ID: keys[i], Kind: apiv1.CredentialKindURLSigning, Name: fmt.Sprint("key ", i)})
			if _, err := tx.Create(apiv1.ResourceStoredCredential, keys[i], b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	spec := func(name, domain, cust string, ids ...string) apiv1.ServiceRequest {
		r := proxyReq(name, domain, "https://origin."+domain, cust, nil)
		if len(ids) > 0 {
			r.SignedURLs = &apiv1.SignedURLs{KeyIDs: ids}
		}
		return r
	}
	var sv, beta apiv1.Service
	f.decode(f.owner.do("POST", "/api/v1/services", spec("alpha", "cdn.alpha.test", f.custA.ID, keys[0], keys[1]), nil), apiv1.SchemaService, &sv)
	f.decode(f.owner.do("POST", "/api/v1/services", spec("beta", "cdn.beta.test", f.custB.ID, keys[2]), nil), apiv1.SchemaService, &beta)
	scoped := f.scopedOperator()
	put := func(ids ...string) reply {
		var cur apiv1.Service
		f.decode(f.owner.do("GET", "/api/v1/services/"+sv.ID, nil, nil), apiv1.SchemaService, &cur)
		return scoped.do("PUT", "/api/v1/services/"+sv.ID, spec("alpha", "cdn.alpha.test", f.custA.ID, ids...), map[string]string{"If-Match": apiv1.ETag(cur.Revision)})
	}
	// Adding: another key, one of another customer, one in a new service, one in a draft.
	put(keys[0], keys[2]).expectErr(t, 403, apiv1.CodePermissionDenied)
	put(keys[2]).expectErr(t, 403, apiv1.CodePermissionDenied)
	scoped.do("POST", "/api/v1/services", spec("new", "new.alpha.test", f.custA.ID, keys[0]), nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	bad, good := spec("alpha", "cdn.alpha.test", f.custA.ID, keys[2]), spec("alpha", "cdn.alpha.test", f.custA.ID, keys[1], keys[0])
	scoped.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: sv.ID, Spec: &bad}, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	var d apiv1.ServiceDraft
	f.decode(scoped.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: sv.ID, Spec: &good}, nil), apiv1.SchemaServiceDraft, &d)
	scoped.do("PUT", "/api/v1/drafts/"+d.ID, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: sv.ID, Spec: &bad},
		map[string]string{"If-Match": apiv1.ETag(d.Revision)}).expectErr(t, 403, apiv1.CodePermissionDenied)
	// Reordering, then removing one.
	for _, ids := range [][]string{{keys[1], keys[0]}, {keys[1]}} {
		var got apiv1.Service
		if f.decode(put(ids...), apiv1.SchemaService, &got); !slices.Equal(got.SignedURLs.KeyIDs, ids) {
			t.Errorf("keys %v, want %v", got.SignedURLs.KeyIDs, ids)
		}
	}
	put(keys[1], keys[0]).expectErr(t, 403, apiv1.CodePermissionDenied) // gone is gone
	put().expectReason(t, 422, apiv1.CodeFailedPrecondition, "unprotect")
	// Links: another customer's service does not exist for this caller. (The
	// keys here have no material, so its own fails later, not on access.)
	link := apiv1.SignedLinkRequest{Schema: apiv1.SchemaSignedLinkRequest, Path: "/assets/x", ExpiresInSeconds: 60}
	scoped.do("POST", "/api/v1/services/"+beta.ID+"/signed-links", link, nil).expectErr(t, 404, apiv1.CodeNotFound)
	scoped.do("POST", "/api/v1/services/"+sv.ID+"/signed-links", link, nil).expectErr(t, 503, apiv1.CodeUnavailable)
	f.anon.do("POST", "/api/v1/services/"+sv.ID+"/signed-links", link, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
}
