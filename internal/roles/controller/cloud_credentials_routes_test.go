package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// TestStoredCredentialsThroughControllerRoutes enters AWS credentials via
// the generic /api/v1/credentials API (fresh password required), connects a
// cloud account with the stored credential, rotates and deletes, checking
// CSRF, re-authentication, If-Match and that no response, event or log line
// carries the secret.
func TestStoredCredentialsThroughControllerRoutes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	const secret = "good-route-secret-value-0001"
	const rotated = "good-route-secret-value-0002"
	const password = "correct horse battery"
	fp := fake.New("unused-fake-secret")
	defer fp.Close()
	fp.ProviderName = apiv1.CloudAWS
	fp.Accept = func(data []byte) (string, bool) {
		var c struct {
			Secret string `json:"secret_access_key"`
		}
		return "123456789012", json.Unmarshal(data, &c) == nil && strings.HasPrefix(c.Secret, "good-")
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	secDir := filepath.Join(dir, "controller", secrets.DirName)
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: secDir, Logger: logger,
		Reauth: func(r *http.Request, pw, code string) (string, error) {
			p, _ := auth.PrincipalFrom(r.Context())
			return a.Reauthenticate(r.Context(), p, pw, code, auth.Client(r))
		}})
	cl := cloud.New(auth.Static(st), en, &config.Cloud{LegacyCallbackURL: "https://ctl.example.internal:7404"},
		cloud.Options{Providers: []cloud.Provider{fp}, Secrets: sec, Poll: 20 * time.Millisecond, Logger: logger})
	cctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = cl.Run(cctx) }()

	health := httpapi.NewHealth(apiv1.RoleController)
	api := httptest.NewServer(Handler(health, a, func(mux *http.ServeMux) { en.Routes(mux, a); cl.Routes(mux, a); sec.Routes(mux, a) }))
	defer api.Close()
	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: password}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	noCSRF := &apiCall{t: t, base: api.URL, cookie: owner.cookie}
	var bodies []string
	keep := func(r reply) reply { bodies = append(bodies, r.body); return r }

	data := func(s string) json.RawMessage {
		b, _ := json.Marshal(apiv1.CloudAWSSecret{AccessKeyID: "AKIAROUTEFIXTURE0001", SecretAccessKey: s})
		return b
	}
	r = keep(owner.do("GET", "/api/v1/credential-kinds", nil, nil))
	if r.status != 200 || !strings.Contains(r.body, `"cloud.aws"`) {
		t.Fatalf("kinds: %d %s", r.status, r.body)
	}

	test := apiv1.StoredCredentialTest{Schema: apiv1.SchemaStoredCredentialTest, Kind: apiv1.CredentialKindAWS, Data: data(secret)}
	anon.do("POST", "/api/v1/credentials/test", test, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	noCSRF.do("POST", "/api/v1/credentials/test", test, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	var chk apiv1.CredentialCheck
	r = keep(owner.do("POST", "/api/v1/credentials/test", test, nil))
	if r.status != 200 || json.Unmarshal([]byte(r.body), &chk) != nil || !chk.OK || chk.Account != "123456789012" {
		t.Fatalf("test: %d %s", r.status, r.body)
	}

	req := apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: apiv1.CredentialKindAWS, Name: "AWS prod key", Data: data(secret)}
	noCSRF.do("POST", "/api/v1/credentials", req, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	owner.do("POST", "/api/v1/credentials", req, nil).expectErr(t, 400, apiv1.CodeInvalidArgument) // no password
	req.Password = "wrong password!!"
	keep(owner.do("POST", "/api/v1/credentials", req, nil)).expectErr(t, 403, apiv1.CodePermissionDenied)
	if ents, _ := os.ReadDir(secDir); len(ents) != 0 {
		t.Fatalf("stored without re-auth: %v", ents)
	}
	req.Password = password
	r = keep(owner.do("POST", "/api/v1/credentials", req, nil))
	var e apiv1.StoredCredential
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaStoredCredential, &e) != nil || r.res.Header.Get("ETag") == "" {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	if fi, err := os.Stat(filepath.Join(secDir, e.ID+secrets.FileExt)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stored file: %v %v", fi, err)
	}

	r = keep(owner.do("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudAWS, Name: "Prod", CredentialRef: e.ID}, nil))
	var acc apiv1.CloudAccount
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaCloudAccount, &acc) != nil || acc.CredentialSource != apiv1.CredentialFromConsole {
		t.Fatalf("connect: %d %s", r.status, r.body)
	}

	rot := apiv1.StoredCredentialRotation{Schema: apiv1.SchemaStoredCredentialRotation, Data: data(rotated)}
	rot.Password = password
	owner.do("POST", "/api/v1/credentials/"+e.ID+"/rotate", rot, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition) // If-Match required
	rot.Password = ""
	owner.do("POST", "/api/v1/credentials/"+e.ID+"/rotate", rot, map[string]string{"If-Match": apiv1.ETag(e.Revision)}).
		expectErr(t, 400, apiv1.CodeInvalidArgument)
	rot.Password = password
	r = keep(owner.do("POST", "/api/v1/credentials/"+e.ID+"/rotate", rot, map[string]string{"If-Match": apiv1.ETag(e.Revision)}))
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaStoredCredential, &e) != nil || e.RotatedAt == nil {
		t.Fatalf("rotate: %d %s", r.status, r.body)
	}

	r = keep(owner.do("GET", "/api/v1/credentials?kind=cloud.aws", nil, nil))
	var list apiv1.Page[apiv1.StoredCredential]
	if r.status != 200 || json.Unmarshal([]byte(r.body), &list) != nil || len(list.Items) != 1 || list.Items[0].UsedBy != 1 {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	keep(owner.do("GET", "/api/v1/credentials/"+e.ID, nil, nil))
	owner.do("DELETE", "/api/v1/credentials/"+e.ID, nil, map[string]string{"If-Match": apiv1.ETag(e.Revision)}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition) // in use
	keep(owner.do("GET", "/api/v1/cloud-accounts", nil, nil))
	r = keep(owner.do("GET", "/api/v1/cloud-accounts/"+acc.ID, nil, nil))
	_ = apiv1.Decode([]byte(r.body), apiv1.SchemaCloudAccount, &acc)
	keep(owner.do("GET", "/api/v1/events?limit=1000", nil, nil))
	r = owner.do("DELETE", "/api/v1/cloud-accounts/"+acc.ID, nil, map[string]string{"If-Match": apiv1.ETag(acc.Revision)})
	if r.status != 204 {
		t.Fatalf("delete account: %d %s", r.status, r.body)
	}
	if _, err := os.Stat(filepath.Join(secDir, e.ID+secrets.FileExt)); !os.IsNotExist(err) {
		t.Fatalf("stored credential kept after its last account: %v", err)
	}

	evs, err := st.Events(ctx, store.EventQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	evb, _ := json.Marshal(evs)
	bodies = append(bodies, string(evb), logs.String())
	for _, b := range bodies {
		for _, s := range []string{secret, rotated, "AKIAROUTEFIXTURE", password} {
			if strings.Contains(b, s) {
				t.Fatalf("secret material in %s", b)
			}
		}
	}
	if !strings.Contains(string(evb), `"user.reauth_failed"`) {
		t.Error("failed re-auth not audited")
	}
}
