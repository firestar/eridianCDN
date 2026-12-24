// Package dnsmovefixture is an isolated, private controller for browser
// testing card D4 gaps: DNS provider kind eridian in the console and
// moving a zone's managed records from a provider to a hosted domain
// (remove_previous). It runs as a test so it can seed a hosted domain with
// the real nameserver engines of internal/acmedns/hostedtest; it skips
// unless ERIDIAN_FIXTURE_DIR is set:
//
//	ERIDIAN_FIXTURE_DIR=$PWD/.fixture/dnsmove go test ./tools/dnsmovefixture -run TestFixture -timeout 0 -v
//
// Seeded: hosted domain example.test (one nameserver, a user set www A
// 198.51.100.99 so the zone's record conflicts after the move), a site with
// one lookup and one edge (reach 192.0.2.10 / 192.0.2.11), a mock
// Cloudflare provider for example.test (internal/acmedns/dnstest) and a
// zone www.example.test managing its records there. Nothing leaves
// 127.0.0.1.
package dnsmovefixture

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/acmedns/hostedtest"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
	"eridian/internal/store"
)

const password = "dnsmove-fixture-password"

func TestFixture(t *testing.T) {
	dir := os.Getenv("ERIDIAN_FIXTURE_DIR")
	if dir == "" {
		t.Skip("browser fixture: set ERIDIAN_FIXTURE_DIR")
	}
	listen := os.Getenv("ERIDIAN_FIXTURE_LISTEN")
	if listen == "" {
		listen = "127.0.0.82:7592"
	}
	abs, err := filepath.Abs(dir)
	must(t, err)
	must(t, os.RemoveAll(abs))
	must(t, os.MkdirAll(abs, 0o700))
	data := filepath.Join(abs, "data")
	dns := dnstest.New(t, "example.test")

	// Seed the store before the controller opens it.
	ctx := context.Background()
	must(t, os.MkdirAll(filepath.Dir(store.Path(data)), 0o700))
	st, err := store.Open(ctx, store.Path(data), store.Options{})
	must(t, err)
	env := hostedtest.New(t, st, "example.test", 1)
	must(t, env.UserSet("www", apiv1.RecordA, "198.51.100.99"))
	site, lk, edge := apiv1.NewID(apiv1.PrefixSite), apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode)
	system := apiv1.Actor{Kind: apiv1.ActorSystem, ID: "fixture"}
	node := func(id, name string, role apiv1.Role) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: id, Name: name, Hostname: name, Fingerprint: "sha256:" + strings.Repeat("ab", 32),
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{role}, SiteID: site, Membership: apiv1.MembershipApproved,
			Delivery: apiv1.DeliveryHeld, Version: "fixture", EnrolledAt: time.Now().UTC()}
	}
	must(t, st.Update(ctx, func(tx *store.Tx) error {
		for _, p := range []struct {
			k  apiv1.ResourceKind
			id string
			v  any
		}{
			{apiv1.ResourceSite, site, apiv1.Site{Schema: apiv1.SchemaSite, ID: site, Name: "sfo"}},
			{apiv1.ResourceNode, lk, node(lk, "sfo-lookup-01", apiv1.RoleLookup)},
			{apiv1.ResourceNode, edge, node(edge, "sfo-edge-01", apiv1.RoleEdge)},
		} {
			b, _ := json.Marshal(p.v)
			if _, err := tx.Create(p.k, p.id, b, store.Change{Actor: system}); err != nil {
				return err
			}
		}
		return nil
	}))
	must(t, st.Close())

	cfgDoc := map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": data,
		"log":        map[string]string{"level": "warn"},
		"controller": map[string]any{"listen": listen, "public_url": "http://" + listen},
	}
	cfgPath := filepath.Join(abs, "controller.json")
	b, _ := json.MarshalIndent(cfgDoc, "", "  ")
	must(t, os.WriteFile(cfgPath, b, 0o600))
	cfg, err := config.Load(cfgPath, nil)
	must(t, err)
	sctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	svcs := controller.ServicesExtra(cfg, logger, controller.Extras{ACMEDNSEndpoints: dns.Endpoints()})
	done := make(chan error, 1)
	go func() {
		done <- (&lifecycle.Group{Logger: logger, ShutdownTimeout: 10 * time.Second}).Run(sctx, svcs...)
	}()

	api := "http://" + listen
	waitHealthy(t, api)
	c := newClient(api)
	token, err := os.ReadFile(filepath.Join(data, "controller", auth.TokenFileName))
	must(t, err)
	var sess apiv1.Session
	c.mustDo(t, "POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: "owner@dnsmove.test", DisplayName: "DNS Owner", Password: password}, &sess)
	c.csrf = sess.CSRFToken
	var w apiv1.SetupWizard
	c.mustDo(t, "GET", "/api/v1/setup/wizard", nil, &w)
	hdr := func() map[string]string {
		if w.Revision == 0 {
			return nil
		}
		return map[string]string{"If-Match": apiv1.ETag(w.Revision)}
	}
	if err := c.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "DNS move fixture"}, &w, hdr()); err != nil {
		t.Logf("name cluster: %v", err)
	}
	if err := c.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, &w, hdr()); err != nil {
		t.Logf("complete setup: %v", err)
	}

	for id, a := range map[string]apiv1.ReachAddress{lk: {Role: apiv1.ReachRoleLookupHTTP, Public: "192.0.2.10:80"},
		edge: {Role: apiv1.ReachRoleEdgeHTTP, Public: "192.0.2.11:80"}} {
		c.mustDo(t, "PUT", "/api/v1/nodes/"+id+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Addresses: []apiv1.ReachAddress{a}}, nil)
	}
	var sv apiv1.Service
	c.mustDo(t, "POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "www", Domains: []string{"www.example.test"},
		PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
			{Name: "origin", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.org"}}}}, &sv)
	cd, _ := json.Marshal(dns.Credential("cloudflare"))
	var cred apiv1.StoredCredential
	c.mustDo(t, "POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.cloudflare",
		Name: "Cloudflare DNS", Data: cd, CredentialReauth: apiv1.CredentialReauth{Password: password}}, &cred)
	var cf apiv1.DNSProvider
	c.mustDo(t, "POST", "/api/v1/dns-providers", apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "cloudflare-main",
		Kind: apiv1.DNSCloudflare, AuthRef: cred.ID, Zones: []string{"example.test"}}, &cf)
	c.mustDo(t, "POST", "/api/v1/dns-providers/"+cf.ID+"/test", nil, &cf)
	var z apiv1.ZoneRoute
	c.mustDo(t, "POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: site,
		Hostname: "www.example.test", EdgeDomain: "cdn.example.test", LookupNodeIDs: []string{lk}, DNS: &apiv1.ZoneDNS{ProviderID: cf.ID}}, &z)
	var zs apiv1.ZoneDNSStatus
	c.mustDo(t, "POST", "/api/v1/zones/"+z.ID+"/dns/sync", nil, &zs)
	t.Logf("zone %s: %d in sync at cloudflare (%v)", z.ID, zs.InSync, dns.AddressNames())
	t.Logf("hosted domain %s (%s); console %s owner owner@dnsmove.test password %s", env.Domain.Name, env.Domain.ID, api, password)
	fmt.Println("FIXTURE READY")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type client struct {
	base string
	hc   *http.Client
	csrf string
}

func newClient(base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{base: base, hc: &http.Client{Jar: jar, Timeout: 2 * time.Minute}}
}

func (c *client) do(method, path string, body, out any, hdr map[string]string) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *client) mustDo(t *testing.T, method, path string, body, out any) {
	t.Helper()
	must(t, c.do(method, path, body, out, nil))
}

func waitHealthy(t *testing.T, base string) {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		res, err := http.Get(base + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return
			}
		}
	}
	t.Fatal("controller did not become healthy")
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
