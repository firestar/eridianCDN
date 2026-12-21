package controller

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/certs"
	"eridian/internal/certs/acmetest"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/publish"
	"eridian/internal/reach"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// TestACMEPrivateControllerEndToEnd (card PD5): the controller has no node
// listener and nothing reaches it; the only inbound path is the CA to the
// edge's HTTP listener ("port 80") and the CA's DNS lookups. An edge the
// controller dials gets its HTTP-01 challenge over the control connection
// the controller opened (card PD1) and answers it; readiness names the
// edge and the port-80 requirement. A wildcard is validated over DNS-01
// with a Cloudflare provider managed through the API (mock API and
// nameserver); the TXT records are removed afterwards.
func TestACMEPrivateControllerEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	pin, err := en.CAPin()
	if err != nil {
		t.Fatal(err)
	}
	ca := acmetest.New(t)
	dns := dnstest.New(t, "example.test")
	ca.LookupTXT = func(name string) ([]string, error) { return dns.TXT(name), nil }

	// Controller: control stream with TLS material, certificates, DNS
	// providers, reach dialer; no node listener at all.
	var crt *certs.Service
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: time.Second, StaleAfter: 3 * time.Second,
		OfflineAfter: 6 * time.Second, Reach: reach.Read, TLS: func(r *store.ReadTx) (*certs.Delivery, error) { return crt.ReadDelivery(r) }})
	opts := CertOptions(&config.Config{Controller: &config.Controller{}}, ctl, en, slog.New(slog.DiscardHandler))
	opts.ACME = &certs.ACME{DirectoryURL: ca.URL(), Email: "ops@example.com"}
	opts.Propagation = 10 * time.Second
	crt = certs.New(auth.Static(st), opts)
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "controller", secrets.DirName)})
	dnsp := acmedns.New(auth.Static(st), acmedns.Options{Secrets: sec, Changed: ctl.Notify, Endpoints: dns.Endpoints(), Poll: 20 * time.Millisecond})
	dnsp.Register()
	crt.SetDNS(dnsp)
	pubOpts := PublishOptions(ctl, slog.New(slog.DiscardHandler))
	pub := publish.New(auth.Static(st), pubOpts)
	nodeRoutes := NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(ctl, en))
	rd := &reach.Dialer{Cert: en.ControllerCertificate, Identify: en.IdentifyKey, OnShutdown: ctl.BeginShutdown, Logger: reachLog(t, "dialer")}
	rs := reach.New(auth.Static(st), reach.Options{Enroll: en, Control: ctl, Dialer: rd, Changed: ctl.Notify, SyncEvery: 100 * time.Millisecond})
	rd.Seen, rd.Handler = rs.Seen, rs.NodeHandler(nodeRoutes)
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		pub.Routes(mux, a)
		crt.Routes(mux, a)
		dnsp.Routes(mux, a)
		rs.Routes(mux, a)
	}))
	defer api.Close()
	cctx, cstop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for _, run := range []func(context.Context) error{ctl.Run, pub.Run, rd.Run, rs.Run} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = run(cctx) }()
	}
	defer func() { cstop(); wg.Wait() }()
	<-ctl.Ready()
	<-rd.Ready()

	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// A controller-dialed edge: enrolled and controlled over connections
	// the controller opens to its control listener.
	listen := freeTCP(t)
	node := startReachNode(t, filepath.Join(dir, "node"), listen, pin)
	defer node.close()
	r = owner.do("POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: listen, Name: "edge-private"}, nil)
	var re apiv1.ReachEnrollment
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaReachEnrollment, &re) != nil {
		t.Fatalf("reach enrollment: %d %s", r.status, r.body)
	}
	until(t, "enrolled over the controller's connection", 15*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/reach/enrollments/"+re.ID, nil, nil)
		return json.Unmarshal([]byte(r.body), &re) == nil && re.State == apiv1.ReachEnrollEnrolled
	})
	nodeID := re.NodeID
	ni, _ := en.GetNode(ctx, nodeID)
	if _, err := en.Approve(ctx, ownerActor, nodeID, ni.Revision, ni.Fingerprint); err != nil {
		t.Fatal(err)
	}
	until(t, "control stream online over controller-opened connections", 15*time.Second, func() bool {
		s, ok := node.ag.Snapshot()
		return slices.Contains(ctl.OnlineNodes(), nodeID) && ok && s.Reach != nil && s.Reach.Mode == apiv1.ReachControllerDials
	})
	// The edge's HTTP listener: what the CA reaches on port 80.
	proxy := &publish.Proxy{Dir: filepath.Join(dir, "edgecache"), Snapshots: node.ag,
		Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
	edge := &publish.Edge{Snapshots: node.ag, Proxy: proxy, LastContact: func() time.Time { return node.ag.Status().LastContact }}
	httpSrv := httptest.NewServer(edge.Handler(apiv1.ListenerHTTP))
	defer httpSrv.Close()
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

	sreq := proxyReq("www_site", "www.example.test", "https://origin.example.test/o", "", nil)
	sreq.Targets = apiv1.ServiceTargets{NodeIDs: []string{nodeID}}
	if r = owner.do("POST", "/api/v1/services", sreq, nil); r.status != 201 {
		t.Fatalf("service: %d %s", r.status, r.body)
	}
	ni, _ = en.GetNode(ctx, nodeID)
	if r := owner.do("POST", "/api/v1/nodes/"+nodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
		map[string]string{"If-Match": apiv1.ETag(ni.Revision)}); r.status != 200 {
		t.Fatalf("delivery: %d %s", r.status, r.body)
	}
	until(t, "service on the edge", 10*time.Second, func() bool {
		s, _ := node.ag.Snapshot()
		return len(s.Services) == 1
	})

	// DNS provider through the API; the secret is a stored credential.
	data, _ := json.Marshal(dns.Credential("cloudflare"))
	cred, _, err := sec.Create(ctx, ownerActor, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "cloudflare", Data: data}, "password")
	if err != nil {
		t.Fatal(err)
	}
	var kinds apiv1.DNSProviderKindList
	if r = owner.do("GET", "/api/v1/dns-provider-kinds", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &kinds) != nil || len(kinds.Kinds) != 5 {
		t.Fatalf("kinds: %d %s", r.status, r.body)
	}
	preq := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cf", Kind: apiv1.DNSCloudflare, AuthRef: cred.ID,
		Zones: []string{"example.test"}, Nameservers: []string{dns.DNSAddr()}, PropagationSeconds: 10}
	var p apiv1.DNSProvider
	if r = owner.do("POST", "/api/v1/dns-providers", preq, nil); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaDNSProvider, &p) != nil {
		t.Fatalf("dns provider: %d %s", r.status, r.body)
	}
	if strings.Contains(r.body, dns.CloudflareToken) {
		t.Fatal("provider response carries the API token")
	}
	if r = owner.do("POST", "/api/v1/dns-providers/"+p.ID+"/test", nil, nil); r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaDNSProvider, &p) != nil ||
		p.LastTest == nil || !p.LastTest.OK {
		t.Fatalf("test provider: %d %s", r.status, r.body)
	}
	owner.do("PUT", "/api/v1/dns-providers/"+p.ID, preq, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition) // If-Match required

	// Readiness before creating: www over HTTP-01 through the
	// controller-dialed edge, the wildcard over DNS-01.
	ch := []apiv1.CertificateChallenge{{Domain: "*.example.test", Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID}}
	var rdy apiv1.CertificateReadiness
	r = owner.do("POST", "/api/v1/certificates/readiness", apiv1.CertificateReadinessRequest{Schema: apiv1.SchemaCertificateReadinessRequest,
		Domains: []string{"www.example.test", "*.example.test"}, Challenges: ch}, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &rdy) != nil || !rdy.Ready || len(rdy.Domains) != 2 {
		t.Fatalf("readiness: %d %s", r.status, r.body)
	}
	www, wild := rdy.Domains[0], rdy.Domains[1]
	if www.Challenge != apiv1.ChallengeHTTP01 || www.Checks[0].ID != "edges" || www.Checks[0].Status != apiv1.ReadyOK ||
		!strings.Contains(www.Checks[0].Detail, "dialed by the controller") || www.Checks[1].ID != "port80" || www.Checks[1].Status != apiv1.ReadyWarning {
		t.Fatalf("www readiness %+v", www)
	}
	if wild.Challenge != apiv1.ChallengeDNS01 || wild.Status != apiv1.ReadyOK {
		t.Fatalf("wildcard readiness %+v", wild)
	}
	// Recording the edge's public port 80 clears the warning.
	var rst apiv1.ReachStatus
	if r := owner.do("GET", "/api/v1/nodes/"+nodeID+"/reach", nil, nil); json.Unmarshal([]byte(r.body), &rst) != nil {
		t.Fatalf("reach: %d %s", r.status, r.body)
	}
	if r := owner.do("PUT", "/api/v1/nodes/"+nodeID+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Mode: apiv1.ReachControllerDials,
		Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleControl, LAN: listen}, {Role: apiv1.ReachRoleEdgeHTTP, Public: "203.0.113.10:80"}}},
		map[string]string{"If-Match": apiv1.ETag(rst.Record.Revision)}); r.status != 200 {
		t.Fatalf("reach addresses: %d %s", r.status, r.body)
	}
	until(t, "port 80 confirmed", 10*time.Second, func() bool {
		r := owner.do("POST", "/api/v1/certificates/readiness", apiv1.CertificateReadinessRequest{Schema: apiv1.SchemaCertificateReadinessRequest,
			Domains: []string{"www.example.test"}}, nil)
		return json.Unmarshal([]byte(r.body), &rdy) == nil && len(rdy.Domains) == 1 && rdy.Domains[0].Status == apiv1.ReadyOK
	})

	var cert apiv1.Certificate
	creq := apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "site", Source: apiv1.CertificateManaged,
		Domains: []string{"www.example.test", "*.example.test"}, Challenges: ch}
	if r = owner.do("POST", "/api/v1/certificates", creq, nil); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaCertificate, &cert) != nil {
		t.Fatalf("certificate: %d %s", r.status, r.body)
	}
	if r := owner.do("DELETE", "/api/v1/dns-providers/"+p.ID, nil, map[string]string{"If-Match": apiv1.ETag(p.Revision)}); r.status != 422 {
		t.Fatalf("delete provider in use: %d %s", r.status, r.body)
	}
	crt.Pass(ctx)
	if r = owner.do("GET", "/api/v1/certificates/"+cert.ID, nil, nil); apiv1.Decode([]byte(r.body), apiv1.SchemaCertificate, &cert) != nil ||
		cert.State != apiv1.CertificateActive {
		t.Fatalf("issued: %d %s", r.status, r.body)
	}
	if ca.Validated("http-01") != 1 || ca.Validated("dns-01") != 1 {
		t.Fatalf("validations http=%d dns=%d", ca.Validated("http-01"), ca.Validated("dns-01"))
	}
	if n := dns.Names(); len(n) != 0 {
		t.Fatalf("TXT records left: %v", n)
	}
	var list apiv1.CertificateReadinessList
	if r = owner.do("GET", "/api/v1/certificates/readiness", nil, nil); json.Unmarshal([]byte(r.body), &list) != nil || len(list.Items) != 1 ||
		list.Items[0].CertificateID != cert.ID {
		t.Fatalf("readiness list: %d %s", r.status, r.body)
	}
	if len(ctl.ControllerDialedNodes()) != 1 {
		t.Fatal("edge is not controller-dialed")
	}
}
