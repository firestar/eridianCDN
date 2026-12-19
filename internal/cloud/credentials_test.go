package cloud_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Fixture secrets for stored credentials; the fake accepts secrets shaped
// "good-<account>-<anything>" and reports <account>.
const (
	consoleSecret   = "good-111122223333-first-secret-value"
	rotatedSecret   = "good-111122223333-rotated-secret-value"
	otherAcctSecret = "good-999988887777-other-account-secret"
	badSecret       = "bad-secret-value-not-accepted"
)

func awsData(secret string) json.RawMessage {
	b, _ := json.Marshal(apiv1.CloudAWSSecret{AccessKeyID: "AKIAFIXTURE00000001", SecretAccessKey: secret})
	return b
}

// consoleFixture is newFixture with the fake registered as "aws" accepting
// AWS-format credential files, and a stored-credential service.
func consoleFixture(t *testing.T) (*fixture, *secrets.Service) {
	f := newFixture(t)
	f.fp.ProviderName = apiv1.CloudAWS
	f.fp.Accept = func(data []byte) (string, bool) {
		var c struct {
			Secret string `json:"secret_access_key"`
		}
		if json.Unmarshal(data, &c) != nil || !strings.HasPrefix(c.Secret, "good-") {
			return "", false
		}
		return strings.SplitN(c.Secret, "-", 3)[1], true
	}
	f.cfg.Credentials = append(f.cfg.Credentials, config.CloudCredential{Name: "aws-config", Provider: apiv1.CloudAWS,
		File: f.secretFile("aws-config.json", `{"account":"acct-0009","secret":"`+fakeSecret+`"}`, 0o600)})
	sec := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(f.dir, "controller", secrets.DirName)})
	f.opts.Secrets = sec
	f.start()
	return f, sec
}

func (f *fixture) storeCred(sec *secrets.Service, name, secret string) (apiv1.StoredCredential, error) {
	e, _, err := sec.Create(f.ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: apiv1.CredentialKindAWS, Name: name, Data: awsData(secret)}, "password")
	return e, err
}

func (f *fixture) connect(name, ref string) (apiv1.CloudAccount, error) {
	return f.svc.CreateAccount(f.ctx, f.owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudAWS, Name: name, CredentialRef: ref})
}

func noSecretIn(t *testing.T, what string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	for _, s := range []string{consoleSecret, rotatedSecret, otherAcctSecret, badSecret, "AKIAFIXTURE"} {
		if strings.Contains(string(b), s) {
			t.Fatalf("%s carries secret material: %s", what, b)
		}
	}
}

func TestStoredCloudCredentialLifecycle(t *testing.T) {
	f, sec := consoleFixture(t)

	// Test connection through the cloud kind: adapter Validate, nothing stored.
	chk, err := sec.Test(f.ctx, f.owner, apiv1.CredentialKindAWS, awsData(consoleSecret))
	if err != nil || !chk.OK || chk.Account != "111122223333" {
		t.Fatalf("test: %+v %v", chk, err)
	}
	chk, err = sec.Test(f.ctx, f.owner, apiv1.CredentialKindAWS, awsData(badSecret))
	if err != nil || chk.OK || chk.ErrorCode != apiv1.CodePermissionDenied {
		t.Fatalf("test bad: %+v %v", chk, err)
	}
	// Shape validation names data fields, never values.
	_, err = sec.Test(f.ctx, f.owner, apiv1.CredentialKindAWS, json.RawMessage(`{"access_key_id":"lower-`+consoleSecret+`","secret_access_key":"x"}`))
	if apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || strings.Contains(err.Error(), consoleSecret) || !strings.Contains(err.Error(), "data.access_key_id") {
		t.Fatalf("shape: %v", err)
	}
	if _, err := sec.Test(f.ctx, f.owner, apiv1.CredentialKindAWS, json.RawMessage(`{"secret":"x","extra":1}`)); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("unknown fields: %v", err)
	}

	// A failing check stores nothing.
	if _, err := f.storeCred(sec, "Bad", badSecret); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("bad create: %v", err)
	}

	e, err := f.storeCred(sec, "AWS prod key", consoleSecret)
	if err != nil {
		t.Fatal(err)
	}
	// The stored bytes are the adapter's file format.
	b, err := sec.Read(f.ctx, e.ID, apiv1.CredentialKindAWS)
	var file apiv1.CloudAWSSecret
	if err != nil || json.Unmarshal(b, &file) != nil || file.SecretAccessKey != consoleSecret {
		t.Fatalf("stored format: %v", err)
	}

	a, err := f.connect("Prod Account", e.ID)
	if err != nil || a.Status != apiv1.CloudConnected || a.CredentialSource != apiv1.CredentialFromConsole || a.LastCheck.ProviderAccount != "111122223333" {
		t.Fatalf("connect: %+v %v", a, err)
	}
	noSecretIn(t, "account", a)
	// Wrong provider for the kind, and unknown refs, are refused.
	if _, err := f.svc.CreateAccount(f.ctx, f.owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudFake, Name: "Wrong", CredentialRef: e.ID}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("wrong provider: %v", err)
	}
	if _, err := f.connect("Missing", apiv1.NewID(apiv1.PrefixStoredCredential)); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("missing ref: %v", err)
	}
	// Config refs keep working next to stored ones.
	cfgAcc, err := f.connect("Config Account", "aws-config")
	if err != nil || cfgAcc.CredentialSource != apiv1.CredentialFromConfig {
		t.Fatalf("config account: %+v %v", cfgAcc, err)
	}
	if _, err := f.svc.Catalog(f.ctx, a.ID); err != nil {
		t.Fatalf("catalog via stored credential: %v", err)
	}
	if g, _ := sec.Get(f.ctx, e.ID); g.UsedBy != 1 {
		t.Fatalf("used_by %d", g.UsedBy)
	}

	// Rotation: another provider account is refused; same account passes
	// and is recorded on the account.
	rot := func(secret string, rev uint64) (apiv1.StoredCredential, error) {
		e2, _, err := sec.Rotate(f.ctx, f.owner, e.ID, rev, apiv1.StoredCredentialRotation{Schema: apiv1.SchemaStoredCredentialRotation, Data: awsData(secret)}, "password")
		return e2, err
	}
	_, err = rot(otherAcctSecret, e.Revision)
	var ae *apiv1.Error
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !asErr(err, &ae) || ae.Details["reason"] != "provider_account_changed" {
		t.Fatalf("rotate other account: %v", err)
	}
	if e, err = rot(rotatedSecret, e.Revision); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if b, _ := sec.Read(f.ctx, e.ID, apiv1.CredentialKindAWS); !strings.Contains(string(b), rotatedSecret) {
		t.Fatal("rotation did not replace the secret")
	}
	if len(f.events("cloud_account.credentials_rotated")) != 1 {
		t.Fatal("rotation not recorded on the account")
	}

	// In use: the stored credential cannot be deleted on its own.
	if err := sec.Delete(f.ctx, f.owner, e.ID, e.Revision); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("delete in use: %v", err)
	}

	// Restart: a new engine and secrets service on the same store and dir.
	f.stop()
	sec2 := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(f.dir, "controller", secrets.DirName)})
	f.opts.Secrets = sec2
	f.start()
	a, err = f.svc.CheckAccount(f.ctx, f.owner, a.ID, 0)
	if err != nil || a.Status != apiv1.CloudConnected || a.CredentialSource != apiv1.CredentialFromConsole {
		t.Fatalf("after restart: %+v %v", a, err)
	}

	f.assertNoConsoleSecrets()

	// Deleting the last account using it deletes the stored credential.
	if err := f.svc.DeleteAccount(f.ctx, f.owner, a.ID, a.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := sec2.Get(f.ctx, e.ID); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("stored credential survived its last account: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "controller", secrets.DirName, e.ID+secrets.FileExt)); !os.IsNotExist(err) {
		t.Fatalf("file survived: %v", err)
	}
	f.assertNoConsoleSecrets()
}

// A stored credential shared by two accounts outlives the first delete.
func TestStoredCloudCredentialShared(t *testing.T) {
	f, sec := consoleFixture(t)
	e, err := f.storeCred(sec, "Shared", consoleSecret)
	if err != nil {
		t.Fatal(err)
	}
	a, err := f.connect("One", e.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.connect("Two", e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteAccount(f.ctx, f.owner, a.ID, a.Revision); err != nil {
		t.Fatal(err)
	}
	if g, err := sec.Get(f.ctx, e.ID); err != nil || g.UsedBy != 1 {
		t.Fatalf("shared credential: %+v %v", g, err)
	}
	if err := f.svc.DeleteAccount(f.ctx, f.owner, b.ID, b.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := sec.Get(f.ctx, e.ID); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("unused credential kept: %v", err)
	}
}

func (f *fixture) assertNoConsoleSecrets() {
	f.t.Helper()
	f.assertNoSecrets()
	var blobs []string
	for _, ev := range f.events("") {
		b, _ := json.Marshal(ev)
		blobs = append(blobs, string(b))
	}
	_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
		list, err := r.List(apiv1.ResourceStoredCredential, "", 1000)
		for _, res := range list {
			blobs = append(blobs, string(res.Data))
		}
		return err
	})
	for _, b := range blobs {
		for _, s := range []string{consoleSecret, rotatedSecret, otherAcctSecret, badSecret} {
			if strings.Contains(b, s) {
				f.t.Fatalf("console secret leaked into %s", b)
			}
		}
	}
}

func asErr(err error, target **apiv1.Error) bool {
	e, ok := err.(*apiv1.Error)
	if ok {
		*target = e
	}
	return ok
}
