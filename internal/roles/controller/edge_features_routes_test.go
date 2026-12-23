package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/publish"
	"eridian/internal/store"
)

// TestEdgeFeatureRoutes drives contract v47's rules for service and draft
// writes over HTTP: unknown fields are reported and with strict refused,
// known wrong names are always refused, settings without a built step are
// refused, and protection goes only with allow_unprotect.
func TestEdgeFeatureRoutes(t *testing.T) {
	a, st := testAuth(t, t.TempDir())
	serve := func(opts publish.Options) string {
		pub := publish.New(auth.Static(st), opts)
		srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
			pub.Routes(mux, a)
			pub.RolloutRoutes(mux, a)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	base := serve(publish.Options{})
	token, err := a.EnsureBootstrapToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r := (&apiCall{t: t, base: base}).do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: base, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	// The same controller with every feature built.
	full := &apiCall{t: t, base: serve(publish.Options{BuiltFeatures: apiv1.EdgeFeatureList}), cookie: owner.cookie, csrf: owner.csrf}

	with := func(v any, extra map[string]any) map[string]any {
		b, _ := json.Marshal(v)
		m := map[string]any{}
		json.Unmarshal(b, &m)
		for k, x := range extra {
			m[k] = x
		}
		return m
	}
	type written struct {
		apiv1.Service
		UnknownFields []string `json:"unknown_fields"`
	}
	service := func(r reply, status int) written {
		t.Helper()
		var w written
		if r.status != status || json.Unmarshal([]byte(r.body), &w) != nil {
			t.Fatalf("got %d %s", r.status, r.body)
		}
		return w
	}
	rev := func(n uint64) map[string]string { return map[string]string{"If-Match": apiv1.ETag(n)} }
	req := proxyReq("web", "www.example.test", "https://origin.example.test", "", nil)

	// ---- unknown fields ----
	r = owner.do("POST", "/api/v1/services", with(req, map[string]any{"colour": 1, "weird, name\r\nX-Evil: 1": 2}), nil)
	sv := service(r, 201)
	if !slices.Equal(sv.UnknownFields, []string{"colour", "weird, name\r\nX-Evil: 1"}) || r.res.Header.Get("X-Evil") != "" ||
		r.res.Header.Get(apiv1.HeaderUnknownFields) != "colour, weird%2C%20name%0D%0AX-Evil:%201" {
		t.Errorf("unknown fields %q, header %q", sv.UnknownFields, r.res.Header.Get(apiv1.HeaderUnknownFields))
	}
	if r = owner.do("GET", "/api/v1/services/"+sv.ID, nil, nil); strings.Contains(r.body, "colour") || strings.Contains(r.body, "unknown_fields") {
		t.Errorf("stored: %s", r.body)
	}
	r = owner.do("PUT", "/api/v1/services/"+sv.ID, with(req, map[string]any{"description": "x"}), rev(1))
	if strings.Contains(r.body, "unknown_fields") || r.res.Header.Get(apiv1.HeaderUnknownFields) != "" {
		t.Errorf("a clean write reports unknown fields: %s", r.body)
	}
	sv = service(r, 200)
	owner.do("PUT", "/api/v1/services/"+sv.ID+"?strict=1", with(req, map[string]any{"colour": 1}), rev(2)).expectReason(t, 400, apiv1.CodeInvalidArgument, "unknown_field")
	service(owner.do("PUT", "/api/v1/services/"+sv.ID+"?strict=1", req, rev(2)), 200)

	// Names that look like protection but are none, whatever their value.
	for _, name := range []string{"deny_ips", "Allow_Countries", "redirects", "access_logs"} {
		r = owner.do("POST", "/api/v1/services", with(req, map[string]any{name: []string{"192.0.2.1"}, "name": "wrong"}), nil)
		r.expectReason(t, 400, apiv1.CodeInvalidArgument, "misnamed_field")
		spec := with(req, map[string]any{name: 1, "name": "wrong"})
		r = owner.do("POST", "/api/v1/drafts", map[string]any{"schema": apiv1.SchemaServiceDraftRequest, "spec": spec}, nil)
		r.expectReason(t, 400, apiv1.CodeInvalidArgument, "misnamed_field")
		if !strings.Contains(r.body, `"field":"spec.`+name+`"`) {
			t.Errorf("draft error names another field: %s", r.body)
		}
	}
	var d apiv1.ServiceDraft
	r = owner.do("POST", "/api/v1/drafts", map[string]any{"schema": apiv1.SchemaServiceDraftRequest, "service_id": sv.ID, "spec": with(req, map[string]any{"access": map[string]any{"deny_ip": 1}})}, nil)
	if r.status != 201 || json.Unmarshal([]byte(r.body), &d) != nil || !slices.Equal(d.UnknownFields, []string{"spec.access.deny_ip"}) {
		t.Fatalf("draft: %d %s", r.status, r.body)
	}
	if r = owner.do("GET", "/api/v1/drafts/"+d.ID+"/preview", nil, nil); !strings.Contains(r.body, `"field":"spec.access.deny_ip"`) {
		t.Errorf("preview: %s", r.body)
	}

	// ---- built features only ----
	signed := req
	signed.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{apiv1.NewID(apiv1.PrefixStoredCredential)}}
	key := signed.SignedURLs.KeyIDs[0]
	if err := st.Update(context.Background(), func(tx *store.Tx) error {
		b, _ := json.Marshal(apiv1.StoredCredential{Schema: apiv1.SchemaStoredCredential, ID: key, Kind: apiv1.CredentialKindURLSigning, Name: "key"})
		_, err := tx.Create(apiv1.ResourceStoredCredential, key, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	signed.Access = &apiv1.AccessRules{DenyIPs: []string{"192.0.2.7/24"}}
	bare := &apiCall{t: t, base: serve(publish.Options{BuiltFeatures: []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}}), cookie: owner.cookie, csrf: owner.csrf}
	bare.do("PUT", "/api/v1/services/"+sv.ID, signed, rev(3)).expectReason(t, 422, apiv1.CodeFailedPrecondition, "feature_not_built")
	owner.do("PUT", "/api/v1/services/"+sv.ID, with(req, map[string]any{"signed_urls": map[string]any{}}), rev(3)).expectErr(t, 400, apiv1.CodeInvalidArgument)
	r = full.do("PUT", "/api/v1/services/"+sv.ID, signed, rev(3))
	if sv = service(r, 200); sv.SignedURLs == nil || sv.SignedURLs.MaxLifetimeSeconds != apiv1.DefaultSignedLifetime || !slices.Equal(sv.Access.DenyIPs, []string{"192.0.2.0/24"}) {
		t.Errorf("stored %s", r.body)
	}

	// ---- protection goes only on purpose ----
	at := sv.Revision
	full.do("PUT", "/api/v1/services/"+sv.ID, req, rev(at)).expectReason(t, 422, apiv1.CodeFailedPrecondition, "unprotect")
	root := proxyReq("root", "www.example.test", "https://origin.example.test", "", nil)
	root.PathPrefix = "/"
	service(full.do("POST", "/api/v1/services", root, nil), 201)
	full.do("DELETE", "/api/v1/services/"+sv.ID, nil, rev(at)).expectReason(t, 422, apiv1.CodeFailedPrecondition, "unprotect")
	r = full.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: sv.ID, Spec: &req}, nil)
	if r.status != 201 || json.Unmarshal([]byte(r.body), &d) != nil {
		t.Fatalf("draft: %d %s", r.status, r.body)
	}
	start := apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest}
	full.do("POST", "/api/v1/drafts/"+d.ID+"/rollout", start, rev(d.Revision)).expectReason(t, 422, apiv1.CodeFailedPrecondition, "unprotect")
	if r = full.do("POST", "/api/v1/drafts/"+d.ID+"/rollout?allow_unprotect=1", start, rev(d.Revision)); r.status != 201 {
		t.Fatalf("rollout: %d %s", r.status, r.body)
	}
	var ro apiv1.ServiceRollout
	json.Unmarshal([]byte(r.body), &ro)
	if r = full.do("POST", "/api/v1/services/"+sv.ID+"/rollout/rollback", nil, rev(ro.Revision)); r.status != 200 { // back to the protected version
		t.Fatalf("rollback: %d %s", r.status, r.body)
	}
	sv = service(full.do("GET", "/api/v1/services/"+sv.ID, nil, nil), 200)
	if sv.SignedURLs == nil {
		t.Fatal("rollback did not restore the protection")
	}
	sv = service(full.do("PUT", "/api/v1/services/"+sv.ID+"?allow_unprotect=1", req, rev(sv.Revision)), 200)
	if sv.SignedURLs != nil || sv.Access != nil {
		t.Errorf("still protected: %+v", sv)
	}
	if r = full.do("DELETE", "/api/v1/services/"+sv.ID, nil, rev(sv.Revision)); r.status != 204 {
		t.Errorf("delete: %d %s", r.status, r.body)
	}
}
