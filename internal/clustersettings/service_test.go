package clustersettings

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/store"
)

func openStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

var owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}

func doc(values map[string]string) apiv1.SettingsDocument {
	d := apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: apiv1.SettingsScopeCluster, Values: map[string]json.RawMessage{}}
	for k, v := range values {
		d.Values[k] = json.RawMessage(v)
	}
	return d
}

func readDocument(t *testing.T, st *store.Store) (stored, bool) {
	t.Helper()
	var (
		d  stored
		ok bool
	)
	if err := st.View(context.Background(), func(r *store.ReadTx) error {
		var err error
		d, ok, err = load(r)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return d, ok
}

func nodeDelivery(t *testing.T, st *store.Store) *apiv1.NodeClusterSettings {
	t.Helper()
	var out *apiv1.NodeClusterSettings
	if err := st.View(context.Background(), func(r *store.ReadTx) error {
		var err error
		out, err = Read(r)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestVersioningConflictsRollback: no document until the first write;
// If-Match is enforced afterwards; unchanged values are refused; history
// is bounded at 20; rollback writes a new revision; live values follow.
func TestVersioningConflictsRollback(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, t.TempDir())
	changed := 0
	s := New(auth.Static(st), Options{Changed: func() { changed++ }})
	notified := 0
	s.OnChange(func() { notified++ })

	v, err := s.Get(ctx)
	if err != nil || v.Current.Revision != 0 || len(v.History) != 0 || nodeDelivery(t, st) != nil {
		t.Fatalf("initial %+v %v", v, err)
	}
	if got := s.OriginNetworks(); len(got) != 0 {
		t.Fatalf("default networks %v", got)
	}
	// Validation reports every problem and writes nothing.
	val, err := s.Validate(ctx, doc(map[string]string{"origins.allow_networks": `["nope"]`, "bogus.key": `1`}))
	if err != nil || val.Valid || len(val.Errors) != 2 {
		t.Fatalf("validate bad %+v %v", val, err)
	}
	val, err = s.Validate(ctx, doc(map[string]string{"origins.allow_networks": `["0.0.0.0/0"]`}))
	if err != nil || !val.Valid || len(val.Warnings) != 1 || len(val.Changes) != 1 {
		t.Fatalf("validate warn %+v %v", val, err)
	}
	if _, err := s.Put(ctx, owner, 0, doc(map[string]string{"origins.allow_networks": `["10.1.2.3/8"]`, "bogus": `1`})); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("invalid put %v", err)
	}
	if _, ok := readDocument(t, st); ok {
		t.Fatal("invalid document stored")
	}

	// First write: no If-Match needed; canonicalized (masked, deduplicated).
	v, err = s.Put(ctx, owner, 0, doc(map[string]string{"origins.allow_networks": `["10.1.2.3/8", "10.0.0.0/8"]`}))
	if err != nil || v.Current.Revision != 1 || string(v.Current.Values["origins.allow_networks"]) != `["10.0.0.0/8"]` ||
		v.Current.UpdatedBy != owner.ID || len(v.History) != 0 {
		t.Fatalf("put r1 %+v %v", v, err)
	}
	if got := s.OriginNetworks(); len(got) != 1 || got[0].String() != "10.0.0.0/8" || changed != 1 || notified != 1 {
		t.Fatalf("live after r1 %v changed=%d notified=%d", got, changed, notified)
	}
	if e := v.Effective[0]; e.Key != "origins.allow_networks" || e.Source != apiv1.SettingSourceCluster {
		t.Fatalf("effective %+v", e)
	}
	if d := nodeDelivery(t, st); d == nil || d.Revision != 1 || len(d.Values) != 0 {
		t.Fatalf("node delivery %+v (controller keys are not sent to nodes)", d)
	}

	// Conditional writes.
	next := doc(map[string]string{"origins.allow_networks": `["192.168.0.0/16"]`})
	if _, err := s.Put(ctx, owner, 0, next); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("missing If-Match %v", err)
	}
	if _, err := s.Put(ctx, owner, 7, next); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale If-Match %v", err)
	}
	if _, err := s.Put(ctx, owner, 1, doc(map[string]string{"origins.allow_networks": `["10.0.0.0/8"]`})); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unchanged values %v", err)
	}
	if v, err = s.Put(ctx, owner, 1, next); err != nil || v.Current.Revision != 2 || len(v.History) != 1 || v.History[0].Revision != 1 {
		t.Fatalf("put r2 %+v %v", v, err)
	}

	// Rollback: unknown revision, stale If-Match, defaults (r0), then r1.
	rb := apiv1.SettingsRollback{Schema: apiv1.SchemaSettingsRollback}
	if _, err := s.Rollback(ctx, owner, 2, apiv1.SettingsRollback{Schema: apiv1.SchemaSettingsRollback, Revision: 99}); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("rollback unknown %v", err)
	}
	if _, err := s.Rollback(ctx, owner, 1, rb); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("rollback stale %v", err)
	}
	if v, err = s.Rollback(ctx, owner, 2, rb); err != nil || v.Current.Revision != 3 || len(v.Current.Values) != 0 ||
		v.Current.Note != "rollback to r0" || v.Effective[0].Source != apiv1.SettingSourceDefault {
		t.Fatalf("rollback r0 %+v %v", v, err)
	}
	if len(s.OriginNetworks()) != 0 {
		t.Fatal("live value not back at default")
	}
	if v, err = s.Rollback(ctx, owner, 3, apiv1.SettingsRollback{Schema: apiv1.SchemaSettingsRollback, Revision: 1, Note: "again"}); err != nil ||
		v.Current.Revision != 4 || string(v.Current.Values["origins.allow_networks"]) != `["10.0.0.0/8"]` || v.Current.Note != "again" {
		t.Fatalf("rollback r1 %+v %v", v, err)
	}

	// History is bounded.
	for i := 0; i < 25; i++ {
		rev := v.Current.Revision
		if v, err = s.Put(ctx, owner, rev, doc(map[string]string{"origins.allow_networks": fmt.Sprintf(`["10.%d.0.0/16"]`, i)})); err != nil {
			t.Fatal(err)
		}
	}
	if len(v.History) != apiv1.MaxSettingsHistory || v.History[0].Revision != v.Current.Revision-1 {
		t.Fatalf("history %d newest %d", len(v.History), v.History[0].Revision)
	}
}

// TestImport: file values are imported once as revision 1 by
// system:import; a second start imports nothing; operator changes are
// never overwritten; the file stays a (shadowed) seed; a file without
// non-default values writes no document.
func TestImport(t *testing.T) {
	ctx := context.Background()

	// No file values (or only defaults): no document.
	st0 := openStore(t, t.TempDir())
	cfg := &config.Config{Controller: &config.Controller{}}
	s0 := New(auth.Static(st0), Options{FileSeed: FileSeed(cfg)})
	if keys, err := s0.Import(ctx); err != nil || keys != nil {
		t.Fatalf("empty import %v %v", keys, err)
	}
	if _, ok := readDocument(t, st0); ok {
		t.Fatal("document written without file values")
	}

	dir := t.TempDir()
	st := openStore(t, dir)
	cfg = &config.Config{Controller: &config.Controller{AllowOriginNetworks: []string{"10.9.0.0/16", "172.16.0.0/12"}}}
	seed := FileSeed(cfg)
	if string(seed["origins.allow_networks"]) != `["10.9.0.0/16","172.16.0.0/12"]` {
		t.Fatalf("seed %s", seed["origins.allow_networks"])
	}
	s := New(auth.Static(st), Options{FileSeed: seed})
	// Before the import the file value is in effect.
	if v, src := s.Value("origins.allow_networks"); src != apiv1.SettingSourceFile || string(v) != string(seed["origins.allow_networks"]) {
		t.Fatalf("pre-import %s %s", v, src)
	}
	keys, err := s.Import(ctx)
	if err != nil || len(keys) != 1 {
		t.Fatalf("import %v %v", keys, err)
	}
	d, ok := readDocument(t, st)
	if !ok || d.Current.Revision != 1 || d.Current.UpdatedBy != apiv1.SettingsImportUpdater ||
		string(d.Current.Values["origins.allow_networks"]) != `["10.9.0.0/16","172.16.0.0/12"]` || len(d.Imported) != 1 {
		t.Fatalf("imported %+v", d)
	}
	// Audited as the system import actor.
	var found bool
	if err := st.View(ctx, func(r *store.ReadTx) error {
		evs, err := r.Events(store.EventQuery{Subject: apiv1.Subject{Kind: apiv1.ResourceSettings}, Limit: 1000})
		for _, e := range evs {
			if e.Subject.Kind == apiv1.ResourceSettings && e.Actor.Kind == apiv1.ActorSystem && e.Actor.ID == apiv1.SettingsImportActor {
				found = true
			}
		}
		return err
	}); err != nil || !found {
		t.Fatalf("import audit event found=%v err=%v", found, err)
	}

	// Idempotent: a restart imports nothing.
	s2 := New(auth.Static(st), Options{FileSeed: seed})
	if keys, err := s2.Import(ctx); err != nil || keys != nil {
		t.Fatalf("second import %v %v", keys, err)
	}
	if d, _ := readDocument(t, st); d.Current.Revision != 1 {
		t.Fatalf("second import wrote r%d", d.Current.Revision)
	}

	// An operator change wins; the file becomes a shadowed seed and is
	// not re-imported on the next start, even with a different value.
	if _, err := s2.Put(ctx, owner, 1, doc(map[string]string{"origins.allow_networks": `["10.0.0.0/8"]`})); err != nil {
		t.Fatal(err)
	}
	cfg.Controller.AllowOriginNetworks = []string{"192.168.0.0/16"}
	s3 := New(auth.Static(st), Options{FileSeed: FileSeed(cfg)})
	if keys, err := s3.Import(ctx); err != nil || keys != nil {
		t.Fatalf("third import %v %v", keys, err)
	}
	v, err := s3.Get(ctx)
	if err != nil || v.Current.Revision != 2 {
		t.Fatalf("after third start %+v %v", v.Current, err)
	}
	e := v.Effective[0]
	if e.Source != apiv1.SettingSourceCluster || string(e.Value) != `["10.0.0.0/8"]` || !e.FileShadowed || string(e.FileValue) != `["192.168.0.0/16"]` {
		t.Fatalf("effective %+v", e)
	}
}

// TestSecretRefKey: secret_ref values must name an existing stored
// credential of the key's kind; the document never holds secrets.
func TestSecretRefKey(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, t.TempDir())
	keys := append(apiv1.ClusterSettingKeys(), apiv1.SettingKey{Key: "smtp.password_ref", Section: "origins",
		Scope: apiv1.SettingsScopeCluster, Type: apiv1.SettingSecretRef, SecretKind: apiv1.CredentialKindSMTPPassword,
		Default: json.RawMessage(`""`), AppliesTo: apiv1.SettingsAppliesController})
	s := New(auth.Static(st), Options{Keys: keys})
	if _, err := s.Put(ctx, owner, 0, doc(map[string]string{"smtp.password_ref": `"hunter2"`})); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("plain secret accepted: %v", err)
	}
	missing := `"` + apiv1.NewID(apiv1.PrefixStoredCredential) + `"`
	if _, err := s.Put(ctx, owner, 0, doc(map[string]string{"smtp.password_ref": missing})); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("missing credential accepted: %v", err)
	}
	if _, err := prepareSecret(apiv1.CredentialKindRemoteWinRMBasic, json.RawMessage(`{"username":"a"}`)); err == nil {
		t.Fatal("winrm without password accepted")
	}
	if _, err := prepareSecret(apiv1.CredentialKindOriginS3, json.RawMessage(`{"access_key_id":"a","secret_access_key":"b","x":"c"}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
	if b, err := prepareSecret(apiv1.CredentialKindSMTPPassword, json.RawMessage(`{"password":"p"}`)); err != nil || string(b) != `{"password":"p"}` {
		t.Fatalf("smtp prepare %s %v", b, err)
	}
}
