// Command acmefixture starts an isolated, private controller for browser
// testing the Domains page's ACME challenges (card PD5): a local ACME CA
// (internal/certs/acmetest) and mock DNS providers (internal/acmedns/
// dnstest: Cloudflare, Route 53, Azure DNS and Google Cloud DNS APIs plus
// an RFC 2136 nameserver) on 127.0.0.1. The controller is the real one
// (controller.ServicesExtra) with no node listener; only the DNS provider
// API base URLs point at the mocks. Seeded: services, a Cloudflare and an
// RFC 2136 provider (stored credentials), a wildcard certificate issued
// over DNS-01 and an HTTP-01 certificate that waits for edges. Nothing
// leaves 127.0.0.1.
//
//	go run ./tools/acmefixture -dir .fixture/acme -listen 127.0.0.81:7591
//
// Mock credentials for the console: Cloudflare API token
// cf-test-token-0123456789; RFC 2136 key acme-update. with secret
// MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=; zones example.test and
// example.net; nameserver printed at start.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns/dnstest"
	"eridian/internal/auth"
	"eridian/internal/certs/acmetest"
	"eridian/internal/config"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
)

var (
	dir      = flag.String("dir", ".fixture/acme", "fixture directory (wiped first)")
	listen   = flag.String("listen", "127.0.0.81:7591", "console/API listener (the controller has no node listener)")
	email    = flag.String("email", "owner@acme.test", "owner email")
	password = flag.String("password", "acme-fixture-password", "owner password (fixture only)")
)

// tb lets the test mocks run outside go test.
type tb struct{}

func (tb) Helper()           {}
func (tb) Cleanup(func())    {}
func (tb) Fatal(args ...any) { log.Fatal(args...) }

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	abs, err := filepath.Abs(*dir)
	must(err)
	must(os.RemoveAll(abs))
	must(os.MkdirAll(abs, 0o700))
	data := filepath.Join(abs, "data")

	dns := dnstest.New(tb{}, "example.test", "example.net")
	ca := acmetest.New(tb{})
	ca.LookupTXT = func(name string) ([]string, error) { return dns.TXT(name), nil }
	// No edge answers HTTP-01 here (none is enrolled): the CA's fetch
	// fails like an unreachable port 80.
	ca.Fetch = func(domain, path string) (string, error) { return "", errors.New("connection refused") }

	cfgDoc := map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": data,
		"log": map[string]string{"level": "warn"},
		"controller": map[string]any{
			"listen": *listen, "public_url": "http://" + *listen,
			"acme": map[string]any{"directory_url": ca.URL(), "accept_terms": true, "email": "ops@acme.test"},
		},
	}
	cfgPath := filepath.Join(abs, "controller.json")
	b, _ := json.MarshalIndent(cfgDoc, "", "  ")
	must(os.WriteFile(cfgPath, b, 0o600))
	cfg, err := config.Load(cfgPath, nil)
	must(err)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	svcs := controller.ServicesExtra(cfg, logger, controller.Extras{ACMEDNSEndpoints: dns.Endpoints()})
	done := make(chan error, 1)
	go func() { done <- (&lifecycle.Group{Logger: logger, ShutdownTimeout: 10 * time.Second}).Run(ctx, svcs...) }()

	api := "http://" + *listen
	waitHealthy(api)
	c := newClient(api)
	token, err := os.ReadFile(filepath.Join(data, "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	c.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: *email, DisplayName: "ACME Owner", Password: *password}, &sess)
	c.csrf = sess.CSRFToken
	finishSetup(c)

	service := func(name, domain string, https bool) apiv1.Service {
		req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: name, Domains: []string{domain}, PathPrefix: "/",
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
				{Name: "origin", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.org"}}}}
		if https {
			req.Listeners = append(req.Listeners, apiv1.ListenerHTTPS)
		}
		var sv apiv1.Service
		c.mustDo("POST", "/api/v1/services", req, &sv)
		return sv
	}
	service("www", "www.example.test", true)
	shop := service("shop", "shop.example.test", true)
	service("assets", "cdn.example.net", false)

	credential := func(kind, name string, data map[string]string) string {
		d, _ := json.Marshal(data)
		var e apiv1.StoredCredential
		c.mustDo("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: kind, Name: name, Data: d,
			CredentialReauth: apiv1.CredentialReauth{Password: *password}}, &e)
		return e.ID
	}
	provider := func(req apiv1.DNSProviderRequest) apiv1.DNSProvider {
		req.Schema = apiv1.SchemaDNSProviderRequest
		var p apiv1.DNSProvider
		c.mustDo("POST", "/api/v1/dns-providers", req, &p)
		c.mustDo("POST", "/api/v1/dns-providers/"+p.ID+"/test", nil, &p)
		return p
	}
	cf := provider(apiv1.DNSProviderRequest{Name: "cloudflare-main", Kind: apiv1.DNSCloudflare,
		AuthRef: credential("dns.cloudflare", "Cloudflare DNS", dns.Credential("cloudflare")), Zones: []string{"example.test"},
		Nameservers: []string{dns.DNSAddr()}, PropagationSeconds: 30})
	provider(apiv1.DNSProviderRequest{Name: "bind-lab", Kind: apiv1.DNSRFC2136,
		AuthRef: credential("dns.rfc2136", "BIND TSIG", dns.Credential("rfc2136")), Zones: []string{"example.net"},
		Settings: apiv1.DNSProviderSettings{Server: dns.TCPAddr(), TSIGKeyName: dns.TSIGName}, Nameservers: []string{dns.DNSAddr()}})

	var wild, www apiv1.Certificate
	c.mustDo("POST", "/api/v1/certificates", apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "wildcard", Source: apiv1.CertificateManaged,
		Domains: []string{"example.test", "*.example.test"}, Challenges: []apiv1.CertificateChallenge{
			{Domain: "example.test", Type: apiv1.ChallengeDNS01, DNSProviderID: cf.ID}, {Domain: "*.example.test", Type: apiv1.ChallengeDNS01, DNSProviderID: cf.ID}}}, &wild)
	c.mustDo("POST", "/api/v1/certificates", apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "www", Source: apiv1.CertificateManaged,
		Domains: []string{"www.example.test"}}, &www)
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		c.mustDo("GET", "/api/v1/certificates/"+wild.ID, nil, &wild)
		if wild.State == apiv1.CertificateActive {
			break
		}
	}
	log.Printf("wildcard certificate: %s (%s)", wild.State, wild.ID)
	// The shop service presents the wildcard certificate.
	sreq := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: shop.Name, Domains: shop.Domains, PathPrefix: shop.PathPrefix, Listeners: shop.Listeners,
		Origin: shop.Origin, TLS: &apiv1.ServiceTLS{CertificateID: wild.ID, RedirectHTTP: true, HTTP2: true}}
	if err := c.do("PUT", "/api/v1/services/"+shop.ID, sreq, nil, map[string]string{"If-Match": apiv1.ETag(shop.Revision)}); err != nil {
		log.Printf("attach wildcard certificate: %v", err)
	}

	log.Printf("mock DNS nameserver %s (TCP %s); mock provider APIs %s", dns.DNSAddr(), dns.TCPAddr(), dns.Endpoints().Cloudflare)
	log.Printf("console: %s  owner: %s  password: %s", api, *email, *password)
	fmt.Println("FIXTURE READY")
	if err := <-done; err != nil {
		log.Fatal(err)
	}
}

func finishSetup(c *client) {
	var w apiv1.SetupWizard
	c.mustDo("GET", "/api/v1/setup/wizard", nil, &w)
	ifMatch := func() map[string]string {
		if w.Revision == 0 {
			return nil
		}
		return map[string]string{"If-Match": apiv1.ETag(w.Revision)}
	}
	if err := c.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "ACME fixture"}, &w, ifMatch()); err != nil {
		log.Printf("name cluster: %v", err)
		return
	}
	if err := c.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, &w, ifMatch()); err != nil {
		log.Printf("complete setup: %v", err)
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

func (c *client) mustDo(method, path string, body, out any) { must(c.do(method, path, body, out, nil)) }

func waitHealthy(base string) {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		res, err := http.Get(base + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return
			}
		}
	}
	log.Fatal("controller did not become healthy")
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
