package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

const plain = "test-secret-value-never-in-clear-0001"

type fixture struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	dir   string
	svc   *Service
	owner apiv1.Actor
	used  map[string]int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(root, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{t: t, ctx: ctx, st: st, dir: filepath.Join(root, DirName),
		owner: apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}, used: map[string]int{}}
	f.svc = f.service()
	return f
}

// service returns a Service over the same store and directory with the
// test kind registered (a "restart" when called again).
func (f *fixture) service() *Service {
	s := New(auth.Static(f.st), Options{Dir: f.dir})
	s.Register(Kind{
		Name: "test.kind",
		Prepare: func(data json.RawMessage) ([]byte, error) {
			var v struct {
				Secret string `json:"secret"`
			}
			if json.Unmarshal(data, &v) != nil || v.Secret == "" {
				return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data.secret required").WithField("data.secret")
			}
			return []byte(v.Secret), nil
		},
		Check: func(_ context.Context, b []byte) apiv1.CredentialCheck {
			if bytes.HasPrefix(b, []byte("bad")) {
				return apiv1.CredentialCheck{ErrorCode: apiv1.CodePermissionDenied, Error: "rejected"}
			}
			acct := "acct-1"
			if bytes.HasPrefix(b, []byte("other")) {
				acct = "acct-2"
			}
			return apiv1.CredentialCheck{OK: true, Account: acct}
		},
		BeforeRotate: func(_ context.Context, _ apiv1.StoredCredential, chk apiv1.CredentialCheck) error {
			if chk.Account != "acct-1" {
				return precondition("provider_account_changed", "other account")
			}
			return nil
		},
		UsedBy: func(_ *store.ReadTx, id string) (int, error) { return f.used[id], nil },
	})
	return s
}

func data(secret string) json.RawMessage { return json.RawMessage(`{"secret":"` + secret + `"}`) }

func (f *fixture) create(name, secret string) apiv1.StoredCredential {
	f.t.Helper()
	e, chk, err := f.svc.Create(f.ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: "test.kind", Name: name, Data: data(secret)}, "password")
	if err != nil || chk == nil || !chk.OK {
		f.t.Fatalf("create: %+v %v", chk, err)
	}
	return e
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestStoredCredentialLifecycle(t *testing.T) {
	f := newFixture(t)

	// Check failure and bad shape store nothing.
	_, chk, err := f.svc.Create(f.ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: "test.kind", Name: "Bad", Data: data("bad-" + plain)}, "password")
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || chk == nil || chk.OK || strings.Contains(err.Error(), plain) {
		t.Fatalf("bad: %+v %v", chk, err)
	}
	if _, _, err := f.svc.Create(f.ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: "nope.kind", Name: "X", Data: data(plain)}, ""); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown kind: %v", err)
	}
	if _, _, err := f.svc.Create(f.ctx, apiv1.Actor{Kind: apiv1.ActorSystem, ID: "x"}, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: "test.kind", Name: "X", Data: data(plain)}, ""); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("system actor: %v", err)
	}
	if _, err := os.Stat(f.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed creates wrote to disk: %v", err)
	}

	e := f.create("Main", plain)
	if e.Kind != "test.kind" || e.Name != "Main" || apiv1.ValidateID(e.ID, apiv1.PrefixStoredCredential) != nil || e.Revision == 0 {
		t.Fatalf("entry: %+v", e)
	}
	// On disk: 0700 dir, 0600 key and file, never the plaintext.
	file := filepath.Join(f.dir, e.ID+FileExt)
	if runtime.GOOS != "windows" {
		if mode(t, f.dir) != 0o700 || mode(t, file) != 0o600 || mode(t, filepath.Join(f.dir, KeyFileName)) != 0o600 {
			t.Fatalf("modes dir %v file %v key %v", mode(t, f.dir), mode(t, file), mode(t, filepath.Join(f.dir, KeyFileName)))
		}
	}
	blob, _ := os.ReadFile(file)
	if bytes.Contains(blob, []byte(plain)) {
		t.Fatal("secret stored in clear")
	}
	got, err := f.svc.Read(f.ctx, e.ID, "test.kind")
	if err != nil || string(got) != plain {
		t.Fatalf("read: %q %v", got, err)
	}
	if _, err := f.svc.Read(f.ctx, e.ID, "other.kind"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("wrong kind: %v", err)
	}
	// A sealed file is bound to its ID: moved under another ID it fails.
	e2 := f.create("Second", "second-"+plain)
	b1, _ := os.ReadFile(file)
	if err := os.WriteFile(filepath.Join(f.dir, e2.ID+FileExt), b1, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Read(f.ctx, e2.ID, "test.kind"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("swapped file decrypted: %v", err)
	}
	// Group/other-readable files are refused.
	if runtime.GOOS != "windows" {
		os.Chmod(file, 0o644)
		if _, err := f.svc.Read(f.ctx, e.ID, "test.kind"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			t.Fatalf("open file accepted: %v", err)
		}
		os.Chmod(file, 0o600)
	}

	// Test stores nothing and reports the account.
	chk2, err := f.svc.Test(f.ctx, f.owner, "test.kind", data("x-"+plain))
	if err != nil || !chk2.OK || chk2.Account != "acct-1" || chk2.Schema != apiv1.SchemaCredentialCheck {
		t.Fatalf("test: %+v %v", chk2, err)
	}

	// Rotate: failing check and refused account keep the old secret.
	rot := func(secret string, rev uint64) error {
		_, _, err := f.svc.Rotate(f.ctx, f.owner, e.ID, rev, apiv1.StoredCredentialRotation{Schema: apiv1.SchemaStoredCredentialRotation, Data: data(secret)}, "totp")
		return err
	}
	if err := rot("bad-x", e.Revision); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("rotate bad: %v", err)
	}
	if err := rot("other-x", e.Revision); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("rotate other account: %v", err)
	}
	if err := rot("new-"+plain, e.Revision+3); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("rotate stale: %v", err)
	}
	if got, _ := f.svc.Read(f.ctx, e.ID, "test.kind"); string(got) != plain {
		t.Fatal("failed rotation changed the secret")
	}
	e, _, err = f.svc.Rotate(f.ctx, f.owner, e.ID, e.Revision, apiv1.StoredCredentialRotation{Schema: apiv1.SchemaStoredCredentialRotation, Data: data("new-" + plain)}, "totp")
	if err != nil || e.RotatedAt == nil {
		t.Fatalf("rotate: %+v %v", e, err)
	}
	if got, _ := f.svc.Read(f.ctx, e.ID, "test.kind"); string(got) != "new-"+plain {
		t.Fatalf("rotated read %q", got)
	}

	// Restart: a new Service on the same store and directory reads it.
	f.svc = f.service()
	if got, err := f.svc.Read(f.ctx, e.ID, "test.kind"); err != nil || string(got) != "new-"+plain {
		t.Fatalf("after restart: %q %v", got, err)
	}
	list, err := f.svc.List(f.ctx, "", nil)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}

	// In use: delete refused; DeleteIfUnused keeps it.
	f.used[e.ID] = 1
	if err := f.svc.Delete(f.ctx, f.owner, e.ID, e.Revision); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("delete in use: %v", err)
	}
	if ok, err := f.svc.DeleteIfUnused(f.ctx, f.owner, e.ID, "test"); ok || err != nil {
		t.Fatalf("delete-if-unused in use: %v %v", ok, err)
	}
	if g, _ := f.svc.Get(f.ctx, e.ID); g.UsedBy != 1 {
		t.Fatalf("used_by %d", g.UsedBy)
	}
	f.used[e.ID] = 0
	if ok, err := f.svc.DeleteIfUnused(f.ctx, f.owner, e.ID, "test"); !ok || err != nil {
		t.Fatalf("delete-if-unused: %v %v", ok, err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file kept: %v", err)
	}
	if err := f.svc.Delete(f.ctx, f.owner, e2.ID, e2.Revision+1); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale delete: %v", err)
	}

	// Audit: events name the kind and factor, never the secret.
	evs, err := f.st.Events(f.ctx, store.EventQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	all, _ := json.Marshal(evs)
	for _, s := range []string{plain, "bad-", "other-x", "second-"} {
		if strings.Contains(string(all), s) {
			t.Fatalf("secret %q in events", s)
		}
	}
	for _, typ := range []string{"stored_credential.created", "stored_credential.updated", "stored_credential.deleted", "stored_credential.check_failed", "stored_credential.rotate_failed", "stored_credential.tested"} {
		if !strings.Contains(string(all), `"`+typ+`"`) {
			t.Errorf("no %s event", typ)
		}
	}
	if !strings.Contains(string(all), `"factor":"totp"`) {
		t.Error("re-auth factor not audited")
	}
}

func TestMasterKeyMissing(t *testing.T) {
	f := newFixture(t)
	e := f.create("Main", plain)
	os.Remove(filepath.Join(f.dir, KeyFileName))
	f.svc = f.service()
	if _, err := f.svc.Read(f.ctx, e.ID, "test.kind"); err == nil || !strings.Contains(err.Error(), "master key") {
		t.Fatalf("read without key: %v", err)
	}
}

func TestBundleInstall(t *testing.T) {
	f := newFixture(t)
	e := f.create("Main", plain)
	key, files, err := Bundle(f.dir)
	if err != nil || len(key) != keyLen || len(files) != 1 {
		t.Fatalf("bundle: %d %d %v", len(key), len(files), err)
	}
	dst := filepath.Join(t.TempDir(), DirName)
	if err := Install(dst, key, files); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && (mode(t, dst) != 0o700 || mode(t, filepath.Join(dst, e.ID+FileExt)) != 0o600 || mode(t, filepath.Join(dst, KeyFileName)) != 0o600) {
		t.Fatal("installed modes")
	}
	s := New(auth.Static(f.st), Options{Dir: dst})
	if got, err := s.Read(f.ctx, e.ID, "test.kind"); err != nil || string(got) != plain {
		t.Fatalf("installed read: %q %v", got, err)
	}
	if k, fl, err := Bundle(filepath.Join(t.TempDir(), "none")); k != nil || fl != nil || err != nil {
		t.Fatal("empty bundle")
	}
}
