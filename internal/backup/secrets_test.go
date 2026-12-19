package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

const storedPlain = "backup-fixture-stored-secret-0001"

func secretsService(st *store.Store, ctrl string) *secrets.Service {
	s := secrets.New(auth.Static(st), secrets.Options{Dir: filepath.Join(ctrl, secrets.DirName)})
	s.Register(secrets.Kind{Name: "test.kind", Prepare: func(d json.RawMessage) ([]byte, error) {
		var v struct {
			Secret string `json:"secret"`
		}
		err := json.Unmarshal(d, &v)
		return []byte(v.Secret), err
	}})
	return s
}

// Stored credentials travel only sealed with the passphrase (master key and
// files) and come back as 0600 files that decrypt; archives without keys
// leave them out and an in-place restore keeps the ones already there.
func TestStoredCredentialsBackup(t *testing.T) {
	ctx := context.Background()
	src := newController(t)
	ctrl := ControllerDir(src.dataDir)
	e, _, err := secretsService(src.st, ctrl).Create(ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)},
		apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "test.kind", Name: "Key",
			Data: json.RawMessage(`{"secret":"` + storedPlain + `"}`)}, "password")
	if err != nil {
		t.Fatal(err)
	}
	masterKey, _ := os.ReadFile(filepath.Join(ctrl, secrets.DirName, secrets.KeyFileName))

	archive, m := src.backup(t, CreateOptions{Passphrase: pass})
	if !hasMember(m, memberSecrets) || len(m.Files) != 4 {
		t.Fatalf("manifest: %+v", m.Files)
	}
	raw, _ := os.ReadFile(archive)
	if bytes.Contains(raw, []byte(storedPlain)) || bytes.Contains(raw, masterKey) {
		t.Fatal("stored credential or master key in clear")
	}
	if r, err := Verify(ctx, archive, VerifyOptions{}); err != nil || !r.OK || r.StoredCredentials != 0 {
		t.Fatalf("verify without passphrase: %+v %v", r, err)
	}
	if r, err := Verify(ctx, archive, VerifyOptions{Passphrase: pass}); err != nil || r.StoredCredentials != 1 {
		t.Fatalf("verify with passphrase: %+v %v", r, err)
	}
	noKeys, nm := src.backup(t, CreateOptions{NoKeys: true})
	if hasMember(nm, memberSecrets) {
		t.Fatal("stored credentials in an archive without keys")
	}

	dst := t.TempDir()
	if _, err := Restore(ctx, archive, RestoreOptions{DataDir: dst, Passphrase: pass}); err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		d := filepath.Join(ControllerDir(dst), secrets.DirName)
		if runtime.GOOS != "windows" {
			for _, p := range []string{d, filepath.Join(d, secrets.KeyFileName), filepath.Join(d, e.ID+secrets.FileExt)} {
				fi, err := os.Stat(p)
				want := os.FileMode(0o600)
				if p == d {
					want = 0o700
				}
				if err != nil || fi.Mode().Perm() != want {
					t.Fatalf("%s: %s mode %v %v", what, p, fi, err)
				}
			}
		}
		if _, err := os.Stat(filepath.Join(ControllerDir(dst), "secrets.enc")); err == nil {
			t.Fatalf("%s: sealed member left in place", what)
		}
		st, err := store.Open(ctx, store.Path(dst), store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		got, err := secretsService(st, ControllerDir(dst)).Read(ctx, e.ID, "test.kind")
		if err != nil || string(got) != storedPlain {
			t.Fatalf("%s: restored credential %q %v", what, got, err)
		}
	}
	check("full restore")
	if _, err := Restore(ctx, noKeys, RestoreOptions{DataDir: dst, Force: true, Now: clockFrom(m.CreatedAt)}); err != nil {
		t.Fatal(err)
	}
	check("no-keys restore")
}
