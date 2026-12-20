package clustersettings

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/secrets"
)

// TestImportRemoteFileCredential (card ST2): a remote enrollment
// password file is imported into a stored credential of kind
// remote.ssh_password, the targets using it are re-pointed in one
// settings revision and the projection resolves the stored ID; the
// stored credential cannot be deleted while a target names it.
func TestImportRemoteFileCredential(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := openStore(t, dir)
	pw := filepath.Join(dir, "deploy.pass")
	if err := os.WriteFile(pw, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pin := "SHA256:" + strings.Repeat("A", 43)
	cfg := &config.Config{Controller: &config.Controller{
		RemoteEnroll: &config.RemoteEnroll{CallbackURL: "https://ctl.example.com:7404", PackageDir: "/srv/pkg",
			TrustedKeys: []string{"ed25519:" + strings.Repeat("A", 43) + "="},
			Credentials: []config.RemoteCredential{{Name: "deploy", Kind: config.CredSSHPassword, User: "ops", PasswordFile: pw}},
			Targets: []config.RemoteTarget{{Name: "sfo-07", Transport: apiv1.RemoteSSH, Address: "10.0.0.7:22", HostKey: pin,
				Credential: "deploy", Package: "eridian_1.0.0_amd64.deb"}}},
	}}
	s := New(auth.Static(st), Options{FileSeed: FileSeed(cfg), Base: cfg.Controller})
	sec := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(dir, "secrets")})
	RegisterKinds(sec)
	s.Attach(sec, nil)
	if _, err := s.Import(ctx); err != nil {
		t.Fatal(err)
	}
	fc, _ := s.FileCredentials(ctx)
	if len(fc.Items) != 1 || fc.Items[0].Kind != apiv1.CredentialKindRemoteSSHPass || len(fc.Items[0].UsedBy) != 1 {
		t.Fatalf("listed %+v", fc.Items)
	}
	res, err := s.ImportFileCredential(ctx, owner, apiv1.FileCredentialImport{Source: apiv1.FileCredentialRemote, Name: "deploy", StoredName: "deploy-ssh"}, "password")
	if err != nil {
		t.Fatal(err)
	}
	if res.Credential.Kind != apiv1.CredentialKindRemoteSSHPass || len(res.Repointed) != 1 || res.SettingsRevision == 0 {
		t.Fatalf("imported %+v", res)
	}
	re := s.RemoteEnroll()
	tg, cred, ok := re.Target("sfo-07")
	if !ok || tg.Credential != res.Credential.ID || tg.User != "ops" || cred != nil {
		t.Fatalf("target %+v cred %+v", tg, cred)
	}
	b, err := sec.Read(ctx, res.Credential.ID, apiv1.CredentialKindRemoteSSHPass)
	var data map[string]string
	if err != nil || json.Unmarshal(b, &data) != nil || data["password"] != "hunter2" || data["username"] != "ops" {
		t.Fatalf("stored %v %v", data, err)
	}
	if err := sec.Delete(ctx, owner, res.Credential.ID, 0); err == nil {
		t.Fatal("deleted a credential a target still names")
	}
}
