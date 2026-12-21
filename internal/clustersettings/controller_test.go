package clustersettings

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
)

// controllerFixture is a settings service over a file with every ST2
// controller section set.
func controllerFixture(t *testing.T) (*Service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	st := openStore(t, dir)
	pw := filepath.Join(dir, "smtp.pass")
	if err := os.WriteFile(pw, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dyn := false
	cfg := &config.Config{Controller: &config.Controller{
		PublicURL: "https://ctl.example.com", NodeListen: "0.0.0.0:7404",
		Cloud: &config.Cloud{LegacyCallbackURL: "https://ctl.example.com:7404", Concurrency: 6, EnrollTimeout: config.Duration(45 * time.Minute),
			Credentials: []config.CloudCredential{{Name: "aws-file", Provider: apiv1.CloudAWS, File: "/etc/eridian/aws.json"}}},
		SMTP:              &config.SMTP{Host: "smtp.example.com", From: "Eridian <alerts@example.com>", Username: "eridian", PasswordFile: pw},
		MCP:               &config.MCP{Enabled: true, DynamicRegistration: &dyn, Clients: []config.MCPClient{{ID: "agent-one", Name: "Agent", RedirectURIs: []string{"http://127.0.0.1:9/cb"}}}},
		ACME:              &config.ACME{DirectoryURL: "https://acme.example.com/dir", AcceptTerms: true, Email: "ops@example.com"},
		OriginCredentials: []config.CredentialOwners{{Name: "media-ro"}},
	}}
	s := New(auth.Static(st), Options{FileSeed: FileSeed(cfg), Base: cfg.Controller})
	return s, cfg
}

// TestControllerProjectionImportAndLiveApply: file sections are imported
// once, projected onto typed config, and a committed change is visible
// to consumers at once (no restart).
func TestControllerProjectionImportAndLiveApply(t *testing.T) {
	ctx := context.Background()
	s, _ := controllerFixture(t)
	// Before the import: file seeds are effective.
	if c := s.Cloud(); c.Concurrency != 6 || time.Duration(c.EnrollTimeout) != 45*time.Minute || len(c.Credentials) != 1 {
		t.Fatalf("cloud from seed %+v", c)
	}
	keys, err := s.Import(ctx)
	if err != nil || len(keys) == 0 {
		t.Fatalf("import %v %v", keys, err)
	}
	v, _ := s.Get(ctx)
	if v.Current.UpdatedBy != apiv1.SettingsImportUpdater || string(v.Current.Values["cloud.enroll_timeout"]) != `"45m"` {
		t.Fatalf("imported %+v", v.Current)
	}
	// The retired cloud callback URL is neither imported nor suggested
	// (card PD2).
	if _, ok := v.Current.Values["cloud.callback_url"]; ok || len(v.Suggested) != 0 {
		t.Fatalf("callback url imported %s or suggested %s", v.Current.Values["cloud.callback_url"], v.Suggested)
	}
	m := s.SMTP()
	if m == nil || m.Host != "smtp.example.com" || m.PasswordFile == "" || m.PasswordRef != "" {
		t.Fatalf("smtp %+v", m)
	}
	if mc := s.MCP(); !mc.Enabled || mc.DynamicRegistrationEnabled() || len(mc.Clients) != 1 {
		t.Fatalf("mcp %+v", mc)
	}
	if a := s.ACME(); a == nil || !a.AcceptTerms {
		t.Fatalf("acme %+v", a)
	}
	if reg := s.CredentialRegistry(); len(reg) != 1 {
		t.Fatalf("registry %v", reg)
	}

	// Live change: concurrency 12, email off, ACME off.
	next := v.Current
	next.Values = cloneValues(v.Current.Values)
	next.Values["cloud.concurrency"] = json.RawMessage(`12`)
	delete(next.Values, "smtp.host")
	delete(next.Values, "acme.directory_url")
	notified := 0
	s.OnChange(func() { notified++ })
	if _, err := s.Put(ctx, owner, v.Current.Revision, next); err != nil {
		t.Fatal(err)
	}
	if s.Cloud().Concurrency != 12 || s.SMTP() != nil || s.ACME() != nil || notified != 1 {
		t.Fatalf("live: %d %+v %+v %d", s.Cloud().Concurrency, s.SMTP(), s.ACME(), notified)
	}
}

// TestControllerCrossChecks: the configuration validators run on the
// proposed values and name setting keys; private egress addresses warn.
func TestControllerCrossChecks(t *testing.T) {
	ctx := context.Background()
	s, _ := controllerFixture(t)
	target := `[{"name":"sfo-07","transport":"ssh","address":"10.0.0.7:22","host_key":"SHA256:` + strings.Repeat("A", 43) + `","credential":"deploy","package":"eridian_1.0.0_amd64.deb"}]`
	val, err := s.Validate(ctx, doc(map[string]string{
		"remote.targets":         target,
		"cloud.egress_addresses": `["10.0.0.5", "not-an-ip"]`,
		"smtp.host":              `"smtp.example.com"`,
		"smtp.from":              `"not an address"`,
		"mcp.access_token_ttl":   `"12h"`,
		"mcp.refresh_token_ttl":  `"2h"`,
		"cloud.release_keys":     `["ed25519:bad"]`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"values.remote.package_dir", "values.remote.trusted_keys",
		"values.remote.targets[0].credential", "values.smtp.from", "values.mcp.refresh_token_ttl", "values.cloud.release_keys[0]"}
	for _, f := range want {
		found := false
		for _, e := range val.Errors {
			found = found || e.Field == f
		}
		if !found {
			t.Errorf("no error on %s: %+v", f, val.Errors)
		}
	}
	if !slices.ContainsFunc(val.Errors, func(e apiv1.SettingsProblem) bool { return e.Field == "values.cloud.egress_addresses[1]" }) {
		t.Errorf("no error on the bad egress address: %+v", val.Errors)
	}
	if val.Valid || len(val.Warnings) == 0 || val.Warnings[0].Field != "values.cloud.egress_addresses[0]" {
		t.Fatalf("warnings %+v", val.Warnings)
	}
	// Bad shapes are refused by type before the cross-check.
	val, _ = s.Validate(ctx, doc(map[string]string{"cloud.enroll_timeout": `"2m"`, "remote.targets": `[{"name":"x","bogus":1}]`,
		"acme.ca_pem": `"not pem"`}))
	if val.Valid || len(val.Errors) != 3 {
		t.Fatalf("shape errors %+v", val.Errors)
	}
	// A stored credential that does not exist is refused on write.
	ok := strings.Replace(target, `"deploy"`, `"`+apiv1.NewID(apiv1.PrefixStoredCredential)+`"`, 1)
	_, err = s.Put(ctx, owner, 0, doc(map[string]string{"remote.targets": ok, "remote.package_dir": `"/srv/pkg"`,
		"remote.trusted_keys": `["ed25519:` + strings.Repeat("A", 43) + `="]`}))
	if apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing stored credential: %v", err)
	}
}

// TestReauthRequired: trust and secret keys need a fresh password; a
// caller without one (API credential, MCP) is refused.
func TestReauthRequired(t *testing.T) {
	ctx := context.Background()
	s, _ := controllerFixture(t)
	if _, err := s.Import(ctx); err != nil {
		t.Fatal(err)
	}
	v, _ := s.Get(ctx)
	values := cloneValues(v.Current.Values)
	values["mcp.enabled"] = json.RawMessage(`false`)
	values["cloud.concurrency"] = json.RawMessage(`8`)
	keys, err := s.ReauthKeys(ctx, values)
	if err != nil || len(keys) != 1 || keys[0] != "mcp.enabled" {
		t.Fatalf("reauth keys %v %v", keys, err)
	}
	r := httptest.NewRequest(http.MethodPut, "/api/v1/settings/cluster", nil)
	if err := s.confirm(r, values, nil); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("no password: %v", err)
	}
	calls := 0
	s.opts.Reauth = func(_ *http.Request, password, _ string) (string, error) {
		calls++
		if password != "right" {
			return "", apiv1.NewError(apiv1.CodePermissionDenied, "current password is incorrect")
		}
		return "password", nil
	}
	if err := s.confirm(r, values, &apiv1.CredentialReauth{Password: "wrong"}); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("wrong password: %v", err)
	}
	if err := s.confirm(r, values, &apiv1.CredentialReauth{Password: "right"}); err != nil || calls != 2 {
		t.Fatalf("right password: %v %d", err, calls)
	}
	// Changing only plain keys needs nothing.
	plain := cloneValues(v.Current.Values)
	plain["cloud.concurrency"] = json.RawMessage(`8`)
	if err := s.confirm(r, plain, nil); err != nil {
		t.Fatalf("plain change: %v", err)
	}
	// The reauth secret is never stored.
	d := v.Current
	d.Values, d.Reauth = values, &apiv1.CredentialReauth{Password: "right"}
	if _, err := s.Put(ctx, owner, v.Current.Revision, d); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx)
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), `"right"`) || s.MCPEnabled() {
		t.Fatalf("stored reauth or MCP still on: %s", b)
	}
}

// TestFileCredentialsListed: deprecated file credentials are listed with
// what uses them; importing without the secret store is refused.
func TestFileCredentialsListed(t *testing.T) {
	ctx := context.Background()
	s, _ := controllerFixture(t)
	fc, err := s.FileCredentials(ctx)
	if err != nil || len(fc.Items) != 2 {
		t.Fatalf("file credentials %+v %v", fc, err)
	}
	for _, it := range fc.Items {
		if !it.Deprecated || (it.Source == apiv1.FileCredentialSMTP && (len(it.UsedBy) != 1 || it.Kind != apiv1.CredentialKindSMTPPassword)) {
			t.Fatalf("item %+v", it)
		}
	}
	_, err = s.ImportFileCredential(ctx, owner, apiv1.FileCredentialImport{Source: apiv1.FileCredentialSMTP, Name: "smtp"}, "password")
	if apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("no secret store: %v", err)
	}
	var e *apiv1.Error
	_ = errors.As(err, &e)
}

// TestPEMText: CA bundles are PEM certificates only.
func TestPEMText(t *testing.T) {
	k := apiv1.KeyIndex(apiv1.ClusterSettingKeys())["smtp.ca_pem"]
	if _, err := k.CheckValue(json.RawMessage(`"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----"`)); err == nil {
		t.Fatal("private key accepted as CA bundle")
	}
	d := apiv1.KeyIndex(apiv1.ClusterSettingKeys())["cloud.enroll_timeout"]
	if v, err := d.CheckValue(json.RawMessage(`"90m0s"`)); err != nil || string(v) != `"90m"` {
		t.Fatalf("duration canonical %s %v", v, err)
	}
}
