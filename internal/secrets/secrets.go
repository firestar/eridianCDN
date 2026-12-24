// Package secrets keeps credentials entered in the console on the
// controller (v25): typed entries (kind, name, created, rotated) whose
// secret bytes are write-only. Metadata is a stored_credential resource;
// the bytes are sealed with AES-256-GCM under a controller master key and
// written to <data_dir>/controller/secrets/<id>.sec (directory 0700, files
// 0600, atomic replace). Consumers register a Kind (cloud.aws, ...) that
// validates the data, may test it and reports whether an entry is in use.
package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// File layout inside <data_dir>/controller.
const (
	DirName     = "secrets"
	KeyFileName = "master.key"
	FileExt     = ".sec"
	keyLen      = 32
	fileVersion = 1
)

// Kind is a consumer's credential type.
type Kind struct {
	Name string // e.g. "cloud.aws"
	// ReadPerm / EditPerm gate listing and writes of this kind (defaults
	// cluster.read / cluster.edit).
	ReadPerm, EditPerm auth.Permission
	// Prepare validates the write-only input and returns the bytes to
	// store and hand to the consumer later. Errors name fields, never
	// values.
	Prepare func(data json.RawMessage) ([]byte, error)
	// Check tests prepared bytes (Test connection). When set, create and
	// rotate store nothing unless it passes.
	Check func(ctx context.Context, data []byte) apiv1.CredentialCheck
	// BeforeRotate may refuse a replacement that passed Check (for example
	// one reaching another provider account).
	BeforeRotate func(ctx context.Context, e apiv1.StoredCredential, chk apiv1.CredentialCheck) error
	// Rotated runs after a rotation is committed.
	Rotated func(ctx context.Context, actor apiv1.Actor, e apiv1.StoredCredential, chk apiv1.CredentialCheck)
	// UsedBy counts consumer resources referencing id; delete is refused
	UsedBy func(r *store.ReadTx, id string) (int, error)
	// KeepInUse refuses a rotation too while UsedBy counts any.
	KeepInUse bool
	// Options returns the non-secret settings kept in data (v32); nil when
	// the kind has none. Must never return secret fields.
	Options func(data []byte) (json.RawMessage, error)
	// MergeOptions applies a patch of non-secret settings to data, refusing
	// secret or unknown fields, re-validates and returns the new data and
	// the names of the options that changed.
	MergeOptions func(data []byte, patch json.RawMessage) ([]byte, []string, error)
	// OptionsChanged runs after an options update is committed.
	OptionsChanged func(ctx context.Context, actor apiv1.Actor, e apiv1.StoredCredential, changed []string)
}

// Options configure the Service.
type Options struct {
	// Dir is <data_dir>/controller/secrets (empty: storing is refused).
	Dir    string
	Logger *slog.Logger
	// Reauth confirms the caller of an HTTP create/rotate (fresh password
	// and MFA code); nil refuses those requests.
	Reauth func(r *http.Request, password, code string) (factor string, err error)
}

// Service stores and serves credentials.
type Service struct {
	src   auth.StoreSource
	opts  Options
	log   *slog.Logger
	mu    sync.Mutex // serializes writes (files + resources)
	kinds map[string]Kind
	key   []byte
}

// New returns a Service.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{src: src, opts: opts, log: opts.Logger, kinds: map[string]Kind{}}
}

// Register adds a consumer kind (call before serving).
func (s *Service) Register(k Kind) {
	if k.ReadPerm == "" {
		k.ReadPerm = auth.PermClusterRead
	}
	if k.EditPerm == "" {
		k.EditPerm = auth.PermClusterEdit
	}
	s.kinds[k.Name] = k
}

// Kinds lists registered kind names.
func (s *Service) Kinds() []string {
	out := make([]string, 0, len(s.kinds))
	for k := range s.kinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *Service) kind(name string) (Kind, error) {
	k, ok := s.kinds[name]
	if !ok {
		return k, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown credential kind %q", name).WithField("kind")
	}
	return k, nil
}

func (s *Service) store() (*store.Store, error) {
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

func precondition(reason, format string, a ...any) *apiv1.Error {
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, format, a...).WithDetail("reason", reason)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// ---- encryption at rest ----

func (s *Service) enabled() error {
	if s.opts.Dir == "" {
		return precondition("secrets_unavailable", "this controller cannot store credentials")
	}
	return nil
}

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// masterKey loads or creates the controller master key (caller holds mu
// for creation; reads are cached).
func (s *Service) masterKey(create bool) ([]byte, error) {
	if s.key != nil {
		return s.key, nil
	}
	fail := func(err error) ([]byte, error) {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "credential master key")
	}
	path := filepath.Join(s.opts.Dir, KeyFileName)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !create {
		return fail(errors.New("master key file is missing; restore it from a full backup"))
	}
	if errors.Is(err, os.ErrNotExist) {
		if err := ensureDir(s.opts.Dir); err != nil {
			return fail(err)
		}
		k := make([]byte, keyLen)
		if _, err := rand.Read(k); err != nil {
			return fail(err)
		}
		if err := writeAtomic(s.opts.Dir, KeyFileName, k, true); err != nil {
			return fail(err)
		}
		s.key = k
		return k, nil
	}
	if err != nil {
		return fail(err)
	}
	if len(b) != keyLen {
		return fail(errors.New("master key file is damaged"))
	}
	if fi, err := os.Stat(path); err == nil && runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return fail(errors.New("master key file must be accessible only by its owner (chmod 600)"))
	}
	s.key = b
	return b, nil
}

func aad(id, kind string) []byte {
	return []byte("eridian.stored_credential/v1\x00" + id + "\x00" + kind)
}

func gcmFor(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func seal(key []byte, id, kind string, pt []byte) ([]byte, error) {
	g, err := gcmFor(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{fileVersion}, nonce...)
	return g.Seal(out, nonce, pt, aad(id, kind)), nil
}

func open(key []byte, id, kind string, blob []byte) ([]byte, error) {
	g, err := gcmFor(key)
	if err != nil {
		return nil, err
	}
	if len(blob) < 1+g.NonceSize()+g.Overhead() || blob[0] != fileVersion {
		return nil, errors.New("sealed credential is damaged")
	}
	n := 1 + g.NonceSize()
	return g.Open(nil, blob[1:n], blob[n:], aad(id, kind))
}

// writeAtomic replaces dir/name with data (0600): temp file, fsync,
// rename, fsync of the directory. exclusive refuses an existing file.
func writeAtomic(dir, name string, data []byte, exclusive bool) error {
	if err := ensureDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		f.Close()
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	dst := filepath.Join(dir, name)
	if exclusive {
		if err := os.Link(tmp, dst); err != nil {
			return err
		}
	} else if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // unsupported on some platforms; best effort
		d.Close()
	}
}

func (s *Service) path(id string) string { return filepath.Join(s.opts.Dir, id+FileExt) }

func (s *Service) writeSealed(id, kind string, pt []byte) error {
	key, err := s.masterKey(true)
	if err != nil {
		return err
	}
	blob, err := seal(key, id, kind, pt)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "seal credential")
	}
	if err := writeAtomic(s.opts.Dir, id+FileExt, blob, false); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "store credential")
	}
	return nil
}

func (s *Service) removeFile(id string) {
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Warn("remove stored credential file failed", "id", id, "err", err)
		return
	}
	syncDir(s.opts.Dir)
}

// ---- metadata ----

type doc struct {
	Kind      string     `json:"kind"`
	Name      string     `json:"name"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	RotatedAt *time.Time `json:"rotated_at,omitempty"`
	// OptionsUpdatedAt: v32.
	OptionsUpdatedAt *time.Time `json:"options_updated_at,omitempty"`
}

func decode(res store.Resource) (apiv1.StoredCredential, error) {
	var d doc
	if err := json.Unmarshal(res.Data, &d); err != nil {
		return apiv1.StoredCredential{}, apiv1.Wrap(apiv1.CodeInternal, err, "decode stored credential")
	}
	return apiv1.StoredCredential{Schema: apiv1.SchemaStoredCredential, ID: res.ID, Revision: res.Revision, Kind: d.Kind,
		Name: d.Name, CreatedBy: d.CreatedBy, CreatedAt: d.CreatedAt, RotatedAt: d.RotatedAt, OptionsUpdatedAt: d.OptionsUpdatedAt}, nil
}

func encode(e apiv1.StoredCredential) json.RawMessage {
	return mustJSON(doc{Kind: e.Kind, Name: e.Name, CreatedBy: e.CreatedBy, CreatedAt: e.CreatedAt, RotatedAt: e.RotatedAt,
		OptionsUpdatedAt: e.OptionsUpdatedAt})
}

// Lookup returns the entry id inside a read transaction (found=false when
// it does not exist).
func Lookup(r *store.ReadTx, id string) (apiv1.StoredCredential, bool, error) {
	if apiv1.ValidateID(id, apiv1.PrefixStoredCredential) != nil {
		return apiv1.StoredCredential{}, false, nil
	}
	res, err := r.Get(apiv1.ResourceStoredCredential, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.StoredCredential{}, false, nil
	}
	if err != nil {
		return apiv1.StoredCredential{}, false, err
	}
	e, err := decode(res)
	return e, err == nil, err
}

func (s *Service) usedBy(r *store.ReadTx, e apiv1.StoredCredential) (int, error) {
	if k, ok := s.kinds[e.Kind]; ok && k.UsedBy != nil {
		return k.UsedBy(r, e.ID)
	}
	return 0, nil
}

// Get returns one entry with its use count.
func (s *Service) Get(ctx context.Context, id string) (apiv1.StoredCredential, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixStoredCredential); err != nil {
		return apiv1.StoredCredential{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.StoredCredential{}, err
	}
	var e apiv1.StoredCredential
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceStoredCredential, id)
		if err != nil {
			return err
		}
		if e, err = decode(res); err != nil {
			return err
		}
		e.UsedBy, err = s.usedBy(r, e)
		return err
	})
	return e, err
}

// List returns entries (of kind when set) for which allow(kind) holds.
func (s *Service) List(ctx context.Context, kind string, allow func(kind string) bool) ([]apiv1.StoredCredential, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	out := []apiv1.StoredCredential{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		after := ""
		for {
			page, err := r.List(apiv1.ResourceStoredCredential, after, 1000)
			if err != nil {
				return err
			}
			for _, res := range page {
				e, err := decode(res)
				if err != nil {
					return err
				}
				if (kind != "" && e.Kind != kind) || (allow != nil && !allow(e.Kind)) {
					continue
				}
				if e.UsedBy, err = s.usedBy(r, e); err != nil {
					return err
				}
				out = append(out, e)
			}
			if len(page) < 1000 {
				return nil
			}
			after = page[len(page)-1].ID
		}
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, err
}

// Read returns the secret bytes of entry id, which must be of kind. For
// consumers only; never expose the result.
func (s *Service) Read(ctx context.Context, id, kind string) ([]byte, error) {
	if err := s.enabled(); err != nil {
		return nil, err
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var b []byte
	err = st.View(ctx, func(r *store.ReadTx) error {
		b, err = s.ReadTx(r, id, kind)
		return err
	})
	return b, err
}

// ReadTx is Read for a caller that is in a read transaction already.
func (s *Service) ReadTx(r *store.ReadTx, id, kind string) ([]byte, error) {
	if err := s.enabled(); err != nil {
		return nil, err
	}
	e, found, err := Lookup(r, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, precondition("credential_missing", "stored credential %s does not exist", id)
	}
	if e.Kind != kind {
		return nil, precondition("credential_kind", "stored credential %s is of kind %s, not %s", id, e.Kind, kind)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readLocked(id, kind)
}

// readLocked opens id's secret file (s.mu held).
func (s *Service) readLocked(id, kind string) ([]byte, error) {
	fi, err := os.Stat(s.path(id))
	if err != nil || !fi.Mode().IsRegular() {
		return nil, precondition("credential_unreadable", "stored credential %s has no secret file on this controller", id)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return nil, precondition("credential_permissions", "secret file of %s must be accessible only by its owner (chmod 600)", id)
	}
	blob, err := os.ReadFile(s.path(id))
	if err != nil {
		return nil, precondition("credential_unreadable", "secret file of %s is not readable", id)
	}
	key, err := s.masterKey(false)
	if err != nil {
		return nil, err
	}
	pt, err := open(key, id, kind, blob)
	if err != nil {
		return nil, precondition("credential_unreadable", "secret file of %s does not decrypt with this controller's master key", id)
	}
	return pt, nil
}

// ---- options (v32) ----

// optionsKind returns e's kind when it has options.
func (s *Service) optionsKind(e apiv1.StoredCredential) (Kind, error) {
	k, err := s.kind(e.Kind)
	if err != nil {
		return k, err
	}
	if k.Options == nil || k.MergeOptions == nil {
		return k, precondition("no_options", "credentials of kind %s have no editable options; use Rotate credentials", e.Kind)
	}
	return k, nil
}

func optionsOf(e apiv1.StoredCredential, opts json.RawMessage) apiv1.CredentialOptions {
	return apiv1.CredentialOptions{Schema: apiv1.SchemaCredentialOptions, ID: e.ID, Kind: e.Kind, Revision: e.Revision,
		Options: opts, OptionsUpdatedAt: e.OptionsUpdatedAt}
}

// Options returns entry id's non-secret settings.
func (s *Service) Options(ctx context.Context, id string) (apiv1.CredentialOptions, error) {
	if err := s.enabled(); err != nil {
		return apiv1.CredentialOptions{}, err
	}
	e, err := s.Get(ctx, id)
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	k, err := s.optionsKind(e)
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	s.mu.Lock()
	pt, err := s.readLocked(id, e.Kind)
	s.mu.Unlock()
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	opts, err := k.Options(pt)
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	return optionsOf(e, opts), nil
}

// UpdateOptions merges patch (non-secret settings) into entry id's sealed
// data without the caller seeing or sending the secret; expected is the
// entry's current revision (If-Match). Not limited to users (API
// credentials, MCP): no secret passes. An update that changes nothing
// writes nothing. The previous file is restored if the metadata write
// fails.
func (s *Service) UpdateOptions(ctx context.Context, actor apiv1.Actor, id string, expected uint64, patch json.RawMessage) (apiv1.CredentialOptions, error) {
	if err := s.enabled(); err != nil {
		return apiv1.CredentialOptions{}, err
	}
	e, err := s.Get(ctx, id)
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	if err := apiv1.CheckRevision(apiv1.ResourceStoredCredential, id, expected, e.Revision); err != nil {
		return apiv1.CredentialOptions{}, err
	}
	k, err := s.optionsKind(e)
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	// commit merges and writes under s.mu; hooks run after it is released.
	commit := func() ([]byte, []string, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		old, err := s.readLocked(id, e.Kind)
		if err != nil {
			return nil, nil, err
		}
		pt, changed, err := k.MergeOptions(old, patch)
		if err != nil || len(changed) == 0 {
			return old, nil, err
		}
		oldBlob, oerr := os.ReadFile(s.path(id))
		if err := s.writeSealed(id, e.Kind, pt); err != nil {
			return nil, nil, err
		}
		err = st.Update(ctx, func(tx *store.Tx) error {
			res, err := tx.Get(apiv1.ResourceStoredCredential, id)
			if err != nil {
				return err
			}
			cur, err := decode(res)
			if err != nil {
				return err
			}
			now := tx.Now()
			cur.OptionsUpdatedAt = &now
			rev, err := tx.Update(apiv1.ResourceStoredCredential, id, e.Revision, encode(cur), store.Change{Actor: actor,
				Summary: "credential options updated", EventData: mustJSON(map[string]any{"kind": cur.Kind, "name": cur.Name, "changed": changed})})
			if err != nil {
				return err
			}
			e, e.Revision = cur, rev.Number
			return nil
		})
		if err != nil {
			if oerr == nil {
				if rerr := writeAtomic(s.opts.Dir, id+FileExt, oldBlob, false); rerr != nil {
					s.log.Error("restore of previous stored credential failed", "id", id, "err", rerr)
				}
			}
			return nil, nil, err
		}
		return pt, changed, nil
	}
	pt, changed, err := commit()
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	if len(changed) > 0 && k.OptionsChanged != nil {
		k.OptionsChanged(ctx, actor, e, changed)
	}
	opts, err := k.Options(pt)
	if err != nil {
		return apiv1.CredentialOptions{}, err
	}
	out := optionsOf(e, opts)
	out.Changed = changed
	return out, nil
}

// ---- writes ----

func (s *Service) audit(ctx context.Context, ev apiv1.Event) {
	st, err := s.store()
	if err != nil {
		return
	}
	if _, err := st.Append(context.WithoutCancel(ctx), ev); err != nil {
		s.log.Error("audit write failed", "type", ev.Type, "err", err)
	}
}

func event(typ string, actor apiv1.Actor, id string, data map[string]any) apiv1.Event {
	return apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceStoredCredential, ID: id}, Data: mustJSON(data)}
}

func checkError(c apiv1.CredentialCheck) error {
	msg := c.Error
	if len(c.Missing) > 0 {
		// The check message only counts missing items (v28); name them.
		msg += ": " + strings.Join(c.Missing, ", ")
	}
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential check failed: %s", msg).
		WithDetail("reason", "check_failed").WithDetail("check_code", string(c.ErrorCode))
}

// prepare validates data for k and runs its check (when it has one).
func (s *Service) prepare(ctx context.Context, k Kind, data json.RawMessage) ([]byte, *apiv1.CredentialCheck, error) {
	if k.Prepare == nil {
		return nil, nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "credentials of kind %s cannot be entered", k.Name).WithField("kind")
	}
	pt, err := k.Prepare(data)
	if err != nil {
		return nil, nil, err
	}
	if k.Check == nil {
		return pt, nil, nil
	}
	chk := k.Check(ctx, pt)
	chk.Schema = apiv1.SchemaCredentialCheck
	if chk.CheckedAt.IsZero() {
		chk.CheckedAt = time.Now().UTC()
	}
	return pt, &chk, nil
}

// Test runs kind's check on data and stores nothing.
func (s *Service) Test(ctx context.Context, actor apiv1.Actor, kind string, data json.RawMessage) (apiv1.CredentialCheck, error) {
	k, err := s.kind(kind)
	if err != nil {
		return apiv1.CredentialCheck{}, err
	}
	if k.Check == nil {
		return apiv1.CredentialCheck{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "credentials of kind %s cannot be tested", kind)
	}
	_, chk, err := s.prepare(ctx, k, data)
	if err != nil {
		return apiv1.CredentialCheck{}, err
	}
	s.audit(ctx, event("stored_credential.tested", actor, "test", map[string]any{"kind": kind, "ok": chk.OK, "code": chk.ErrorCode, "account": chk.Account}))
	return *chk, nil
}

// Create stores a new entry after its check passes. factor is the
// re-authentication factor used (audited).
func (s *Service) Create(ctx context.Context, actor apiv1.Actor, req apiv1.StoredCredentialRequest, factor string) (apiv1.StoredCredential, *apiv1.CredentialCheck, error) {
	if err := req.Validate(); err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.StoredCredential{}, nil, apiv1.NewError(apiv1.CodePermissionDenied, "credentials are stored by users")
	}
	if err := s.enabled(); err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	k, err := s.kind(req.Kind)
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	pt, chk, err := s.prepare(ctx, k, req.Data)
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	e := apiv1.StoredCredential{Schema: apiv1.SchemaStoredCredential, ID: apiv1.NewID(apiv1.PrefixStoredCredential),
		Kind: req.Kind, Name: req.Name, CreatedBy: actor.ID}
	if chk != nil && !chk.OK {
		s.audit(ctx, event("stored_credential.check_failed", actor, e.ID, map[string]any{"kind": e.Kind, "name": e.Name, "code": chk.ErrorCode, "missing": chk.Missing}))
		return apiv1.StoredCredential{}, chk, checkError(*chk)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeSealed(e.ID, e.Kind, pt); err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		e.CreatedAt = tx.Now()
		data := map[string]any{"kind": e.Kind, "name": e.Name, "factor": factor}
		if chk != nil {
			data["account"] = chk.Account
		}
		rev, err := tx.Create(apiv1.ResourceStoredCredential, e.ID, encode(e), store.Change{Actor: actor, Summary: "credential stored", EventData: mustJSON(data)})
		e.Revision = rev.Number
		return err
	})
	if err != nil {
		s.removeFile(e.ID)
		return apiv1.StoredCredential{}, nil, err
	}
	return e, chk, nil
}

func rotateInUse(n int) error {
	return precondition("credential_in_use", "%d resources use this credential and would stop working; add a new one next to it and remove this one later", n).
		WithDetail("used_by", strconv.Itoa(n))
}

// Rotate replaces an entry's secret after the new data passes the check
// and the kind's BeforeRotate. The old secret is restored if the metadata
// write fails.
func (s *Service) Rotate(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.StoredCredentialRotation, factor string) (apiv1.StoredCredential, *apiv1.CredentialCheck, error) {
	if err := req.Validate(); err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.StoredCredential{}, nil, apiv1.NewError(apiv1.CodePermissionDenied, "credentials are rotated by users")
	}
	if err := s.enabled(); err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	e, err := s.Get(ctx, id)
	if err != nil {
		return e, nil, err
	}
	if err := apiv1.CheckRevision(apiv1.ResourceStoredCredential, id, expected, e.Revision); err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	k, err := s.kind(e.Kind)
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	if k.KeepInUse && e.UsedBy > 0 {
		return apiv1.StoredCredential{}, nil, rotateInUse(e.UsedBy)
	}
	pt, chk, err := s.prepare(ctx, k, req.Data)
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	fail := func(code string, err error) (apiv1.StoredCredential, *apiv1.CredentialCheck, error) {
		s.audit(ctx, event("stored_credential.rotate_failed", actor, id, map[string]any{"kind": e.Kind, "name": e.Name, "code": code}))
		return apiv1.StoredCredential{}, chk, err
	}
	if chk != nil && !chk.OK {
		return fail(string(chk.ErrorCode), checkError(*chk))
	}
	if k.BeforeRotate != nil && chk != nil {
		if err := k.BeforeRotate(ctx, e, *chk); err != nil {
			return fail("refused", err)
		}
	}
	st, err := s.store()
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, oerr := os.ReadFile(s.path(id))
	if err := s.writeSealed(id, e.Kind, pt); err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceStoredCredential, id)
		if err != nil {
			return err
		}
		cur, err := decode(res)
		if err != nil {
			return err
		}
		if k.KeepInUse { // used since the check above
			if n, err := s.usedBy(&tx.ReadTx, cur); err != nil {
				return err
			} else if n > 0 {
				return rotateInUse(n)
			}
		}
		now := tx.Now()
		cur.RotatedAt = &now
		data := map[string]any{"kind": cur.Kind, "name": cur.Name, "factor": factor}
		if chk != nil {
			data["account"] = chk.Account
		}
		rev, err := tx.Update(apiv1.ResourceStoredCredential, id, expected, encode(cur), store.Change{Actor: actor, Summary: "credential rotated", EventData: mustJSON(data)})
		if err != nil {
			return err
		}
		e, e.Revision = cur, rev.Number
		return nil
	})
	if err != nil {
		if oerr == nil {
			if rerr := writeAtomic(s.opts.Dir, id+FileExt, old, false); rerr != nil {
				s.log.Error("restore of previous stored credential failed", "id", id, "err", rerr)
			}
		}
		return apiv1.StoredCredential{}, nil, err
	}
	if k.Rotated != nil && chk != nil {
		k.Rotated(ctx, actor, e, *chk)
	}
	return e, chk, nil
}

// Delete removes an entry nothing uses (expected 0: current revision).
func (s *Service) Delete(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	_, err := s.delete(ctx, actor, id, expected, false, "")
	return err
}

// DeleteIfUnused removes id when it exists and nothing uses it (for
// example after the last consumer resource was deleted). It reports
// whether it was removed.
func (s *Service) DeleteIfUnused(ctx context.Context, actor apiv1.Actor, id, reason string) (bool, error) {
	return s.delete(ctx, actor, id, 0, true, reason)
}

func (s *Service) delete(ctx context.Context, actor apiv1.Actor, id string, expected uint64, quiet bool, reason string) (bool, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixStoredCredential); err != nil {
		if quiet {
			return false, nil
		}
		return false, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceStoredCredential, id)
		if quiet && apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if expected == 0 {
			expected = res.Revision
		} else if err := apiv1.CheckRevision(apiv1.ResourceStoredCredential, id, expected, res.Revision); err != nil {
			return err
		}
		e, err := decode(res)
		if err != nil {
			return err
		}
		n, err := s.usedBy(&tx.ReadTx, e)
		if err != nil {
			return err
		}
		if n > 0 {
			if quiet {
				return nil
			}
			return precondition("credential_in_use", "%d resources use this credential; remove them first", n).WithDetail("used_by", strconv.Itoa(n))
		}
		summary := "credential deleted"
		if reason != "" {
			summary += " (" + reason + ")"
		}
		_, err = tx.Delete(apiv1.ResourceStoredCredential, id, expected, store.Change{Actor: actor, Summary: summary,
			EventData: mustJSON(map[string]any{"kind": e.Kind, "name": e.Name})})
		removed = err == nil
		return err
	})
	if err == nil && removed {
		s.removeFile(id)
	}
	return removed, err
}

// ---- backups ----

// Bundle returns the master key and every sealed file in dir (nil, nil when
// nothing is stored). Files stay sealed with the master key.
func Bundle(dir string) (key []byte, files map[string][]byte, err error) {
	key, err = os.ReadFile(filepath.Join(dir, KeyFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	files = map[string][]byte{}
	for _, ent := range ents {
		name := ent.Name()
		id, ok := strings.CutSuffix(name, FileExt)
		if !ent.Type().IsRegular() || !ok || apiv1.ValidateID(id, apiv1.PrefixStoredCredential) != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, nil, err
		}
		files[name] = b
	}
	return key, files, nil
}

// Install writes a bundle into dir (0700) as 0600 files.
func Install(dir string, key []byte, files map[string][]byte) error {
	if len(key) != keyLen {
		return errors.New("credential master key in backup is damaged")
	}
	if err := ensureDir(dir); err != nil {
		return err
	}
	if err := writeAtomic(dir, KeyFileName, key, false); err != nil {
		return err
	}
	for name, b := range files {
		id, ok := strings.CutSuffix(name, FileExt)
		if !ok || apiv1.ValidateID(id, apiv1.PrefixStoredCredential) != nil {
			continue
		}
		if err := writeAtomic(dir, name, b, false); err != nil {
			return err
		}
	}
	return nil
}
