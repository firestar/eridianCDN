package controller

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/certs"
	"meridian/internal/certs/acmetest"
	"meridian/internal/config"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/httpapi"
	"meridian/internal/publish"
	"meridian/internal/store"
)

// TestManagedCertificateEndToEnd drives card 27 through the real control
// stream with a local ACME CA (no public DNS or CA): a managed
// certificate's HTTP-01 challenge reaches the enrolled edge in its
// snapshot and is answered on the edge's HTTP listener; the issued
// certificate is delivered to the edge, which serves the service over
// HTTPS (h2) and redirects HTTP. A failed renewal leaves the served
// certificate untouched; a successful one rotates it; rollback restores
// the previous version on the edge.
func TestManagedCertificateEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("enrolls a linux node")
	}
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ca := acmetest.New(t)
	var crt *certs.Service
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond,
		TLS: func(r *store.ReadTx) (*certs.Delivery, error) { return crt.ReadDelivery(r) }})
	opts := CertOptions(&config.Config{Controller: &config.Controller{}}, ctl, en, slog.New(slog.DiscardHandler))
	opts.ACME = &certs.ACME{DirectoryURL: ca.URL(), Email: "ops@example.com"}
	opts.Propagation = 10 * time.Second
	crt = certs.New(auth.Static(st), opts)
	pub := publish.New(auth.Static(st), PublishOptions(ctl, slog.New(slog.DiscardHandler)))
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		ctl.Routes(mux, a)
		pub.Routes(mux, a)
		crt.Routes(mux, a)
	}))
	defer api.Close()
	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", TLSConfig: en.ServerTLSConfig(),
		Handler: NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(ctl, en)), OnShutdown: ctl.BeginShutdown}
	nctx, nstop := context.WithCancel(ctx)
	ndone := make(chan error, 1)
	go func() { ndone <- nodes.Run(nctx) }()
	defer func() { nstop(); <-ndone }()
	var addr net.Addr
	for addr == nil {
		time.Sleep(time.Millisecond)
		addr = nodes.BoundAddr()
	}
	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// Edge-only node with HTTP and HTTPS listeners.
	inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	nodeData := filepath.Join(dir, "nodedata")
	c := enroll.NewClient(filepath.Join(nodeData, "node", enroll.IdentityDir), "https://"+addr.String(), nil)
	roles := []apiv1.Role{apiv1.RoleEdge}
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "edge-tls-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: roles, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	ag := control.NewAgent(c, filepath.Join(nodeData, "node", control.Dir), "test", roles, nil)
	ag.MaxBackoff = 200 * time.Millisecond
	proxy := &publish.Proxy{Dir: filepath.Join(nodeData, "edge", "cache"), Snapshots: ag,
		Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}}
	edge := &publish.Edge{Snapshots: ag, Proxy: proxy, LastContact: func() time.Time { return ag.Status().LastContact }}
	ag.InFlight = edge.InFlight
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag.Run(actx)
	go proxy.Run(actx)
	httpSrv := httptest.NewServer(edge.Handler(apiv1.ListenerHTTP))
	defer httpSrv.Close()
	et := &publish.EdgeTLS{Snapshots: ag}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", et.ServerConfig())
	if err != nil {
		t.Fatal(err)
	}
	edge.HTTPSPort = ln.Addr().(*net.TCPAddr).Port
	tlsSrv := &http.Server{Handler: edge.Handler(apiv1.ListenerHTTPS), ErrorLog: log.New(io.Discard, "", 0)}
	go tlsSrv.Serve(ln)
	defer tlsSrv.Close()
	// The CA validates against the edge's HTTP listener ("port 80").
	ca.Fetch = func(domain, path string) (string, error) {
		rq, _ := http.NewRequest("GET", httpSrv.URL+path, nil)
		rq.Host = domain
		res, err := http.DefaultClient.Do(rq)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b), nil
	}

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "origin:"+r.URL.Path) }))
	defer up.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(up.URL, "http://"), ":")
	sreq := proxyReq("tls_site", "cdn.example.test", "http://localhost:"+port+"/o", "", nil)
	sreq.Listeners = []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}
	sreq.Targets = apiv1.ServiceTargets{NodeIDs: []string{e.NodeID}}
	var svc apiv1.Service
	if r = owner.do("POST", "/api/v1/services", sreq, nil); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaService, &svc) != nil {
		t.Fatalf("service: %d %s", r.status, r.body)
	}
	if r := owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
		map[string]string{"If-Match": apiv1.ETag(2)}); r.status != 200 {
		t.Fatalf("delivery: %d %s", r.status, r.body)
	}

	// Managed certificate; a certificate that does not cover the domain
	// is refused for the service.
	var cert, other apiv1.Certificate
	creq := apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "cdn", Source: apiv1.CertificateManaged, Domains: []string{"cdn.example.test"}}
	if r = owner.do("POST", "/api/v1/certificates", creq, nil); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaCertificate, &cert) != nil {
		t.Fatalf("certificate: %d %s", r.status, r.body)
	}
	creq.Name, creq.Domains = "other", []string{"other.example.test"}
	if r = owner.do("POST", "/api/v1/certificates", creq, nil); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaCertificate, &other) != nil {
		t.Fatalf("other certificate: %d %s", r.status, r.body)
	}
	sreq.TLS = &apiv1.ServiceTLS{CertificateID: other.ID}
	owner.do("PUT", "/api/v1/services/"+svc.ID, sreq, map[string]string{"If-Match": apiv1.ETag(svc.Revision)}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)
	sreq.TLS = &apiv1.ServiceTLS{CertificateID: cert.ID, RedirectHTTP: true, HTTP2: true}
	if r = owner.do("PUT", "/api/v1/services/"+svc.ID, sreq, map[string]string{"If-Match": apiv1.ETag(svc.Revision)}); r.status != 200 {
		t.Fatalf("attach certificate: %d %s", r.status, r.body)
	}
	if r := owner.do("DELETE", "/api/v1/certificates/"+other.ID, nil, map[string]string{"If-Match": apiv1.ETag(other.Revision)}); r.status != 204 {
		t.Fatalf("delete unused: %d %s", r.status, r.body)
	}

	// Issue through the control stream.
	crt.Pass(ctx)
	if r = owner.do("GET", "/api/v1/certificates/"+cert.ID, nil, nil); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaCertificate, &cert) != nil ||
		cert.State != apiv1.CertificateActive || strings.Contains(r.body, "PRIVATE KEY") {
		t.Fatalf("issued: %d %s", r.status, r.body)
	}
	v1 := cert.Current.Fingerprint
	waitServed := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			tr := &http.Transport{TLSClientConfig: &tls.Config{ServerName: "cdn.example.test", RootCAs: ca.CA.Pool()}, ForceAttemptHTTP2: true}
			rq, _ := http.NewRequest("GET", "https://"+ln.Addr().String()+"/assets/x.js", nil)
			rq.Host = "cdn.example.test"
			res, err := (&http.Client{Transport: tr}).Do(rq)
			got := ""
			if err == nil {
				b, _ := io.ReadAll(res.Body)
				res.Body.Close()
				sum := sha256.Sum256(res.TLS.PeerCertificates[0].Raw)
				got = hex.EncodeToString(sum[:])
				if got == want && (res.StatusCode != 200 || string(b) != "origin:/o/x.js" || res.Proto != "HTTP/2.0") {
					t.Fatalf("https: %d %q %s", res.StatusCode, b, res.Proto)
				}
			}
			tr.CloseIdleConnections()
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("edge serves %q (err %v), want %s", got, err, want)
			}
		}
	}
	waitServed(v1)
	// Challenges are withdrawn after the attempt (next snapshot revision).
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		snap, _ := ag.Snapshot()
		if len(snap.Challenges) == 0 && len(snap.Certificates) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("snapshot: %d challenges, %d certificates", len(snap.Challenges), len(snap.Certificates))
		}
	}
	rq, _ := http.NewRequest("GET", httpSrv.URL+"/assets/x.js?v=1", nil)
	rq.Host = "cdn.example.test"
	res, err := http.DefaultTransport.RoundTrip(rq)
	if err != nil || res.StatusCode != 308 || !strings.HasPrefix(res.Header.Get("Location"), "https://cdn.example.test:") ||
		!strings.HasSuffix(res.Header.Get("Location"), "/assets/x.js?v=1") {
		t.Fatalf("http redirect: %v %+v", err, res)
	}
	res.Body.Close()

	// Renewal failure: the edge keeps serving v1.
	ca.Set(true, false)
	if r := owner.do("POST", "/api/v1/certificates/"+cert.ID+"/renew", nil, nil); r.status != 202 {
		t.Fatalf("renew: %d %s", r.status, r.body)
	}
	crt.Pass(ctx)
	r = owner.do("GET", "/api/v1/certificates/"+cert.ID, nil, nil)
	apiv1.Decode([]byte(r.body), apiv1.SchemaCertificate, &cert)
	if cert.Current.Fingerprint != v1 || cert.Renewal.Failures != 1 || !strings.Contains(cert.Renewal.LastError, "domain validation failed") {
		t.Fatalf("failed renewal: %s", r.body)
	}
	waitServed(v1)
	owner.do("POST", "/api/v1/certificates/"+cert.ID+"/rollback", nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("POST", "/api/v1/certificates/"+cert.ID+"/rollback", nil, map[string]string{"If-Match": apiv1.ETag(cert.Revision)}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition) // no previous version yet

	// Successful renewal rotates the edge; rollback restores v1 there.
	ca.Set(false, false)
	owner.do("POST", "/api/v1/certificates/"+cert.ID+"/renew", nil, nil)
	crt.Pass(ctx)
	r = owner.do("GET", "/api/v1/certificates/"+cert.ID, nil, nil)
	apiv1.Decode([]byte(r.body), apiv1.SchemaCertificate, &cert)
	if cert.Current.Version != 2 || cert.Previous.Fingerprint != v1 {
		t.Fatalf("renewed: %s", r.body)
	}
	waitServed(cert.Current.Fingerprint)
	if r = owner.do("POST", "/api/v1/certificates/"+cert.ID+"/rollback", nil, map[string]string{"If-Match": apiv1.ETag(cert.Revision)}); r.status != 200 {
		t.Fatalf("rollback: %d %s", r.status, r.body)
	}
	waitServed(v1)
	owner.do("DELETE", "/api/v1/certificates/"+cert.ID, nil, map[string]string{"If-Match": apiv1.ETag(cert.Revision + 1)}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition) // in use
}
