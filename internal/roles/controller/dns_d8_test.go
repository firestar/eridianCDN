package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/auth"
	"eridian/internal/dnshost"
	"eridian/internal/httpapi"
	"eridian/internal/secrets"
)

// TestEridianProviderNeedsDNSEdit (card D8 security review): a DNS
// provider of kind eridian writes zone records and DNS-01 challenges into
// hosted domains, so creating or changing one needs dns.edit besides the
// provider routes' cluster.edit; an API credential with cluster.edit only
// cannot reach hosted DNS that way.
func TestEridianProviderNeedsDNSEdit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "controller", secrets.DirName)})
	dnsp := acmedns.New(auth.Static(st), acmedns.Options{Secrets: sec})
	dnsp.Register()
	dnsh := dnshost.New(auth.Static(st), dnshost.Options{})
	dnsp.UseHosted(dnsh)
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		dnsp.Routes(mux, a)
		dnsh.Routes(mux, a)
	}))
	defer api.Close()
	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const pw = "correct horse battery"
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: pw}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	if r := owner.do("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.com",
		Backend: apiv1.DNSBackendEridian}, nil); r.status != 201 {
		t.Fatalf("hosted domain: %d %s", r.status, r.body)
	}
	bearer := func(perms ...string) map[string]string {
		t.Helper()
		cr := owner.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest, Name: "agent " + perms[len(perms)-1],
			Permissions: perms, Password: pw}, nil)
		var s apiv1.APICredentialSecret
		if err := apiv1.Decode([]byte(cr.body), apiv1.SchemaAPICredentialSecret, &s); err != nil {
			t.Fatalf("credential: %d %s", cr.status, cr.body)
		}
		return map[string]string{"Authorization": "Bearer " + s.Token}
	}
	req := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "eridian-nameservers", Kind: apiv1.DNSEridian, Zones: []string{"example.com"}}
	clusterOnly := bearer("cluster.read", "cluster.edit")
	anon.do("POST", "/api/v1/dns-providers", req, clusterOnly).expectErr(t, 403, apiv1.CodePermissionDenied)
	both := bearer("cluster.read", "cluster.edit", "dns.read", "dns.edit")
	created := anon.do("POST", "/api/v1/dns-providers", req, both)
	var p apiv1.DNSProvider
	if created.status != 201 || apiv1.Decode([]byte(created.body), apiv1.SchemaDNSProvider, &p) != nil {
		t.Fatalf("with dns.edit: %d %s", created.status, created.body)
	}
	hdr := map[string]string{"Authorization": clusterOnly["Authorization"], "If-Match": apiv1.ETag(p.Revision)}
	anon.do("PUT", "/api/v1/dns-providers/"+p.ID, req, hdr).expectErr(t, 403, apiv1.CodePermissionDenied)
	// Other kinds keep needing cluster.edit only (unchanged).
	other := apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "rfc", Kind: apiv1.DNSRFC2136, Zones: []string{"example.net"}}
	if r := anon.do("POST", "/api/v1/dns-providers", other, clusterOnly); r.status == 403 {
		t.Errorf("non-eridian provider refused for cluster.edit: %s", r.body)
	}
}
