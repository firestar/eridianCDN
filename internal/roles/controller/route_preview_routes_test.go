package controller

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/routing"
	"eridian/internal/tenancy"
)

// TestRoutePreviewAccess (card PG1): POST /api/v1/zones/{id}/route-preview
// needs a session with CSRF and cluster.read; customer-scoped users (no
// cluster.read) are refused, unknown zones are not_found and bodies are
// validated before any lookup is asked.
func TestRoutePreviewAccess(t *testing.T) {
	ctx := context.Background()
	a, st := testAuth(t, t.TempDir())
	ten := tenancy.New(auth.Static(st), tenancy.Options{})
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rt := routing.New(auth.Static(st), routing.Options{TraceSigner: func() (crypto.Signer, error) { return key, nil }})
	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		ten.Routes(mux, a)
		rt.Routes(mux, a)
	}))
	t.Cleanup(srv.Close)
	f := &secFixture{t: t, st: st, anon: &apiCall{t: t, base: srv.URL}}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := f.anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	f.owner = &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	f.decode(f.owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Alpha",
		Email: "ops@alpha.test", Domains: []string{"alpha.test"}}, nil), apiv1.SchemaCustomer, &f.custA)

	zone := apiv1.NewID(apiv1.PrefixZone)
	path := "/api/v1/zones/" + zone + "/route-preview"
	body := apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest, Paths: []string{"/a.txt"}}

	f.anon.do("POST", path, body, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	noCSRF := *f.owner
	noCSRF.csrf = ""
	noCSRF.do("POST", path, body, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	f.owner.do("POST", path, body, nil).expectErr(t, 404, apiv1.CodeNotFound)
	f.owner.do("POST", path, apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest}, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	f.owner.do("POST", "/api/v1/zones/nope/route-preview", body, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	f.scopedOperator().do("POST", path, body, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
}
