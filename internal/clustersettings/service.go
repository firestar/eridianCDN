// Package clustersettings manages runtime settings (card ST1): the rule
// "no file-only configuration" — every setting is managed through the
// console, the API and MCP. It generalizes the peer transport settings
// pattern (internal/transport): one versioned document per scope
// (resource "settings", ID apiv1.SettingsScopeCluster) holding values by
// catalog key (apiv1.ClusterSettingKeys) with a bounded history; validate,
// conditional PUT (If-Match) and rollback (a new revision). Approved nodes
// get the document's revision and node values in their ClusterSnapshot
// (control.Options.Settings = Read) and acknowledge it like any snapshot
// (control.Service.SettingsAcks).
//
// The document does not exist until the first write, so snapshots and
// their hashes do not change on upgrade. The first controller start
// after an upgrade imports configuration-file values (FileSeed) once per
// key as a revision by "system:import"; afterwards those file values are
// seeds only (the effective-value report flags them as shadowed) and are
// never deleted, so a downgrade still finds them.
//
// Controller-side consumers read live values (Value, OriginNetworks) or
// subscribe with OnChange instead of holding startup *config pointers.
package clustersettings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/publish"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Changed is called after every committed write so snapshots are
	// rebuilt at once (control.Service.Notify).
	Changed func()
	// Acks returns every node's desired/applied settings revision
	// (control.Service.SettingsAcks). nil: progress unknown.
	Acks func() map[string]publish.NodeAck
	// FileSeed are this controller's configuration-file values by setting
	// key (FileSeed(cfg)); imported once, then seeds only.
	FileSeed map[string]json.RawMessage
	// Keys is the catalog (default apiv1.ClusterSettingKeys()).
	Keys []apiv1.SettingKey
	Now  func() time.Time
	// Base is the configuration file's controller section (card ST2):
	// bootstrap values (public_url, node_listen) and the deprecated file
	// credential lists the live projection keeps. nil: empty.
	Base *config.Controller
	// Reauth confirms the signed-in user for changes to keys with
	// SettingKey.Reauth (fresh password, MFA code). nil: such changes are
	// refused over HTTP.
	Reauth func(r *http.Request, password, code string) (factor string, err error)
}

// Service is the controller side of the runtime settings.
type Service struct {
	src  auth.StoreSource
	opts Options
	idx  map[string]apiv1.SettingKey
	// nameserverCheck: SetNameserverCheck.
	nameserverCheck func(ctx context.Context, r *store.ReadTx, id string) (string, error)

	mu       sync.RWMutex
	live     *stored // last committed document; nil until loaded or absent
	proj     *config.Controller
	sec      *secrets.Service
	cloud    CloudImporter
	loaded   bool
	watchers []func()
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Keys == nil {
		opts.Keys = apiv1.ClusterSettingKeys()
	}
	return &Service{src: src, opts: opts, idx: apiv1.KeyIndex(opts.Keys)}
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.settings" }

// Run imports file values once the store is open, loads the live
// document and then waits for shutdown.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	if _, err := s.Import(ctx); err != nil {
		s.opts.Logger.Error("importing file settings failed; file values stay in effect", "err", err)
	}
	if err := s.refresh(ctx); err != nil {
		s.opts.Logger.Error("loading settings failed", "err", err)
	}
	<-ctx.Done()
	return nil
}

// stored is the resource document.
type stored struct {
	Current apiv1.SettingsDocument `json:"current"`
	// History are earlier versions, newest first, at most
	// apiv1.MaxSettingsHistory.
	History []apiv1.SettingsDocument `json:"history"`
	// Imported are the keys imported from the file (never again).
	Imported []string `json:"imported,omitempty"`
}

func emptyDoc() apiv1.SettingsDocument {
	return apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: apiv1.SettingsScopeCluster,
		Values: map[string]json.RawMessage{}}
}

func (s *Service) store() (*store.Store, error) {
	select {
	case <-s.src.Ready():
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

// load reads the document; ok false while it was never written.
func load(r *store.ReadTx) (doc stored, ok bool, err error) {
	res, err := r.Get(apiv1.ResourceSettings, apiv1.SettingsScopeCluster)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return stored{Current: emptyDoc()}, false, nil
	}
	if err != nil {
		return doc, false, err
	}
	if err := json.Unmarshal(res.Data, &doc); err != nil {
		return doc, false, apiv1.Wrap(apiv1.CodeInternal, err, "decode settings")
	}
	doc.Current.Schema, doc.Current.Revision = apiv1.SchemaSettingsDocument, res.Revision
	if doc.Current.Values == nil {
		doc.Current.Values = map[string]json.RawMessage{}
	}
	// Keys a newer version retired (e.g. remote.callback_url, card PD4)
	// are dropped so the document can be saved again.
	for k := range doc.Current.Values {
		if apiv1.RetiredSettingKeys[k] {
			delete(doc.Current.Values, k)
		}
	}
	return doc, true, nil
}

// Read returns what approved nodes get (control.Options.Settings): nil
// while the document does not exist, else its revision and the values of
// keys applying to nodes.
func Read(r *store.ReadTx) (*apiv1.NodeClusterSettings, error) {
	doc, ok, err := load(r)
	if err != nil || !ok {
		return nil, err
	}
	out := &apiv1.NodeClusterSettings{Revision: doc.Current.Revision}
	idx := apiv1.KeyIndex(apiv1.ClusterSettingKeys())
	for k, v := range doc.Current.Values {
		if idx[k].AppliesTo == apiv1.SettingsAppliesNodes {
			if out.Values == nil {
				out.Values = map[string]json.RawMessage{}
			}
			out.Values[k] = v
		}
	}
	return out, nil
}

// ---- live values ----

func (s *Service) refresh(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	var (
		doc stored
		ok  bool
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		doc, ok, err = load(r)
		return err
	}); err != nil {
		return err
	}
	s.setLive(doc, ok)
	return nil
}

func (s *Service) setLive(doc stored, exists bool) {
	s.mu.Lock()
	// Concurrent writes may report out of order: never go back to an
	// older revision than the one already live.
	if exists && (s.live == nil || doc.Current.Revision >= s.live.Current.Revision) {
		d := doc
		s.live = &d
	} else if !exists {
		s.live = nil
	}
	s.proj = nil
	s.loaded = true
	ws := slices.Clone(s.watchers)
	s.mu.Unlock()
	for _, w := range ws {
		w()
	}
}

// OnChange registers fn, called after the live document changed (after
// the start-up load and every write through this Service).
func (s *Service) OnChange(fn func()) {
	s.mu.Lock()
	s.watchers = append(s.watchers, fn)
	s.mu.Unlock()
}

// effective resolves one key: the document, else the file seed when it
// was never imported, else the default.
func (s *Service) effective(k apiv1.SettingKey, doc *stored) (json.RawMessage, string) {
	if doc != nil {
		if v, ok := doc.Current.Values[k.Key]; ok {
			return v, apiv1.SettingSourceCluster
		}
	}
	if v, ok := s.opts.FileSeed[k.Key]; ok && (doc == nil || !slices.Contains(doc.Imported, k.Key)) {
		return v, apiv1.SettingSourceFile
	}
	return k.Default, apiv1.SettingSourceDefault
}

// Value returns key's live effective value and its source.
func (s *Service) Value(key string) (json.RawMessage, string) {
	k, ok := s.idx[key]
	if !ok {
		return nil, ""
	}
	s.mu.RLock()
	doc := s.live
	s.mu.RUnlock()
	return s.effective(k, doc)
}

// OriginNetworks is the live origins.allow_networks
// (publish.Options.OriginNetworks).
func (s *Service) OriginNetworks() []netip.Prefix {
	raw, _ := s.Value("origins.allow_networks")
	var nets []string
	if json.Unmarshal(raw, &nets) != nil {
		return nil
	}
	ps, err := apiv1.ParseOriginNetworks(nets)
	if err != nil {
		return nil
	}
	return ps
}

// ---- view ----

// Get returns the view with every approved node's progress.
func (s *Service) Get(ctx context.Context) (apiv1.Settings, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.Settings{}, err
	}
	var (
		doc    stored
		exists bool
		nodes  []apiv1.NodeIdentity
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if doc, exists, err = load(r); err != nil {
			return err
		}
		nodes, err = approved(r)
		return err
	}); err != nil {
		return apiv1.Settings{}, err
	}
	out := apiv1.Settings{Schema: apiv1.SchemaSettings, Scope: apiv1.SettingsScopeCluster, Current: doc.Current,
		History: doc.History, Imported: doc.Imported, Effective: []apiv1.SettingValue{}, Nodes: make([]apiv1.SettingsNode, 0, len(nodes)),
		Suggested: s.Suggested()}
	if out.History == nil {
		out.History = []apiv1.SettingsDocument{}
	}
	if out.Imported == nil {
		out.Imported = []string{}
	}
	var dp *stored
	if exists {
		dp = &doc
	}
	for _, k := range s.opts.Keys {
		if k.Scope != apiv1.SettingsScopeCluster {
			continue
		}
		v, src := s.effective(k, dp)
		sv := apiv1.SettingValue{Key: k.Key, Value: v, Source: src}
		if fv, ok := s.opts.FileSeed[k.Key]; ok {
			sv.FileValue, sv.FileShadowed = fv, !bytes.Equal(fv, v)
		}
		out.Effective = append(out.Effective, sv)
	}
	var acks map[string]publish.NodeAck
	if s.opts.Acks != nil {
		acks = s.opts.Acks()
	}
	for _, n := range nodes {
		sn := progress(n, doc.Current.Revision, acks)
		switch sn.State {
		case apiv1.TransportApplied:
			out.Counts.Applied++
		case apiv1.TransportPending:
			out.Counts.Pending++
		case apiv1.TransportFailed:
			out.Counts.Failed++
		default:
			out.Counts.Offline++
		}
		out.Nodes = append(out.Nodes, sn)
	}
	return out, nil
}

// progress judges one approved node against revision want.
func progress(n apiv1.NodeIdentity, want uint64, acks map[string]publish.NodeAck) apiv1.SettingsNode {
	sn := apiv1.SettingsNode{NodeID: n.ID, Hostname: n.Hostname, SiteID: n.SiteID, Conn: apiv1.ConnUnknown}
	a, ok := acks[n.ID]
	if !ok {
		sn.State = apiv1.TransportOffline
		return sn
	}
	sn.Conn, sn.AppliedRevision, sn.AppliedKnown = a.Conn, a.Applied, a.AppliedKnown
	switch {
	case a.AppliedKnown && a.Applied == want && a.Desired == want:
		sn.State = apiv1.TransportApplied
	case a.ApplyError != "":
		sn.State, sn.Error = apiv1.TransportFailed, a.ApplyError
	case a.Conn != apiv1.ConnOnline:
		sn.State = apiv1.TransportOffline
	default:
		sn.State = apiv1.TransportPending
	}
	return sn
}

// approved lists approved nodes in ID order.
func approved(r *store.ReadTx) ([]apiv1.NodeIdentity, error) {
	var out []apiv1.NodeIdentity
	after := ""
	for {
		page, err := r.List(apiv1.ResourceNode, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, res := range page {
			var n apiv1.NodeIdentity
			if json.Unmarshal(res.Data, &n) == nil && n.Membership == apiv1.MembershipApproved {
				out = append(out, n)
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// Catalog returns the key catalog.
func (s *Service) Catalog() apiv1.SettingsCatalog {
	return apiv1.SettingsCatalog{Schema: apiv1.SchemaSettingsCatalog, Sections: apiv1.SettingSections(), Keys: slices.Clone(s.opts.Keys)}
}

// ---- writes ----

// Validate answers what storing next would do, without writing.
func (s *Service) Validate(ctx context.Context, next apiv1.SettingsDocument) (apiv1.SettingsValidation, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.SettingsValidation{}, err
	}
	var (
		doc   stored
		nodes []apiv1.NodeIdentity
		// Referenced resources (contract v50).
		refErrs, refWarns []apiv1.SettingsProblem
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if doc, _, err = load(r); err != nil {
			return err
		}
		if nodes, err = approved(r); err != nil {
			return err
		}
		refErrs, refWarns, err = s.checkResourceRefs(ctx, r, next.Values)
		return err
	}); err != nil {
		return apiv1.SettingsValidation{}, err
	}
	if next.Scope == "" {
		next.Scope = apiv1.SettingsScopeCluster
	}
	if next.Values == nil {
		next.Values = map[string]json.RawMessage{}
	}
	errs, warns := next.Problems(s.opts.Keys)
	if len(errs) == 0 {
		ce, cw := s.crossCheck(next)
		errs, warns = append(append(errs, ce...), refErrs...), append(append(warns, cw...), refWarns...)
	}
	v := apiv1.SettingsValidation{Schema: apiv1.SchemaSettingsValidation, Valid: len(errs) == 0, Errors: errs, Warnings: warns,
		Changes: apiv1.DiffSettings(doc.Current.Values, next.Values), BaseRevision: doc.Current.Revision, Targets: len(nodes)}
	if v.Errors == nil {
		v.Errors = []apiv1.SettingsProblem{}
	}
	if v.Warnings == nil {
		v.Warnings = []apiv1.SettingsProblem{}
	}
	var acks map[string]publish.NodeAck
	if s.opts.Acks != nil {
		acks = s.opts.Acks()
	}
	for _, n := range nodes {
		if a, ok := acks[n.ID]; !ok || a.Conn != apiv1.ConnOnline {
			v.Offline++
		}
	}
	return v, nil
}

// Put stores next as the new document. expected is the revision the
// caller saw (If-Match; none only while the document does not exist).
// A document identical to the current one is refused.
func (s *Service) Put(ctx context.Context, actor apiv1.Actor, expected uint64, next apiv1.SettingsDocument) (apiv1.Settings, error) {
	if next.Scope == "" {
		next.Scope = apiv1.SettingsScopeCluster
	}
	if next.Values == nil {
		next.Values = map[string]json.RawMessage{}
	}
	if err := next.Validate(s.opts.Keys); err != nil {
		return apiv1.Settings{}, err
	}
	if errs, _ := s.crossCheck(next); len(errs) > 0 {
		return apiv1.Settings{}, apiv1.NewError(apiv1.CodeInvalidArgument, errs[0].Field+": "+errs[0].Message).WithField(errs[0].Field)
	}
	next.Reauth = nil
	if err := s.write(ctx, actor, expected, func(doc stored) (apiv1.SettingsDocument, string, error) {
		ch := apiv1.DiffSettings(doc.Current.Values, next.Values)
		if len(ch) == 0 {
			return next, "", apiv1.NewError(apiv1.CodeFailedPrecondition, "the settings already have these values")
		}
		return next, apiv1.SettingsSummary(ch), nil
	}); err != nil {
		return apiv1.Settings{}, err
	}
	return s.Get(ctx)
}

// Rollback stores the version with revision rb.Revision (0: the empty
// document, every key at its default) again as a new revision.
func (s *Service) Rollback(ctx context.Context, actor apiv1.Actor, expected uint64, rb apiv1.SettingsRollback) (apiv1.Settings, error) {
	if err := s.write(ctx, actor, expected, func(doc stored) (apiv1.SettingsDocument, string, error) {
		var target *apiv1.SettingsDocument
		if rb.Revision == 0 {
			d := emptyDoc()
			target = &d
		}
		for i := range doc.History {
			if target == nil && doc.History[i].Revision == rb.Revision {
				target = &doc.History[i]
			}
		}
		if target == nil {
			return apiv1.SettingsDocument{}, "", apiv1.Errorf(apiv1.CodeNotFound,
				"settings revision %d is not in the history", rb.Revision).WithField("revision")
		}
		next := *target
		next.Values = cloneValues(target.Values)
		next.Note = rb.Note
		if next.Note == "" {
			next.Note = fmt.Sprintf("rollback to r%d", rb.Revision)
		}
		ch := apiv1.DiffSettings(doc.Current.Values, next.Values)
		if len(ch) == 0 {
			return next, "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "the current settings already equal revision %d", rb.Revision)
		}
		return next, fmt.Sprintf("rollback to r%d: %s", rb.Revision, apiv1.SettingsSummary(ch)), nil
	}); err != nil {
		return apiv1.Settings{}, err
	}
	return s.Get(ctx)
}

// Import stores the file values of keys never imported before as one
// revision by system:import (audited). Values equal to the default and
// keys already imported are skipped; nothing is written when nothing is
// left, so a cluster without file values keeps no document. It returns
// the imported keys. Idempotent.
func (s *Service) Import(ctx context.Context) ([]string, error) {
	var keys []string
	for _, k := range s.opts.Keys {
		if _, ok := s.opts.FileSeed[k.Key]; ok && k.Scope == apiv1.SettingsScopeCluster && k.FileKey != "" {
			keys = append(keys, k.Key)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	sort.Strings(keys)
	var imported []string
	actor := apiv1.Actor{Kind: apiv1.ActorSystem, ID: apiv1.SettingsImportActor}
	err := s.write(ctx, actor, 0, func(doc stored) (apiv1.SettingsDocument, string, error) {
		next := doc.Current
		next.Values = cloneValues(doc.Current.Values)
		imported = nil
		for _, key := range keys {
			if slices.Contains(doc.Imported, key) {
				continue
			}
			imported = append(imported, key)
			v, err := s.idx[key].CheckValue(s.opts.FileSeed[key])
			if err != nil {
				return next, "", err
			}
			if _, set := next.Values[key]; !set && !bytes.Equal(v, s.idx[key].Default) {
				next.Values[key] = v
			}
		}
		if len(imported) == 0 {
			return next, "", errNothing
		}
		next.Note = "imported from the configuration file"
		return next, "import from configuration file: " + apiv1.SettingsSummary(apiv1.DiffSettings(doc.Current.Values, next.Values)), nil
	}, func(doc *stored) bool {
		doc.Imported = append(doc.Imported, imported...)
		sort.Strings(doc.Imported)
		// Values all at their defaults: remember the import only when a
		// document exists anyway (no document keeps snapshots unchanged).
		return len(apiv1.DiffSettings(doc.History[0].Values, doc.Current.Values)) > 0 || doc.Current.Revision > 1
	})
	if err == errNothing {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.opts.Logger.Info("imported settings from the configuration file", "keys", imported)
	return imported, nil
}

var errNothing = apiv1.NewError(apiv1.CodeFailedPrecondition, "nothing to import")

func cloneValues(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

// write runs one conditional change: change maps the stored document to
// the next one and a summary; the replaced version joins the history.
// keep (optional) adjusts the record before it is stored and may veto
// the write (false: nothing is stored, errNothing returned).
func (s *Service) write(ctx context.Context, actor apiv1.Actor, expected uint64,
	change func(doc stored) (apiv1.SettingsDocument, string, error), keep ...func(doc *stored) bool) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	var committed stored
	err = st.Update(ctx, func(tx *store.Tx) error {
		doc, exists, err := load(&tx.ReadTx)
		if err != nil {
			return err
		}
		if len(keep) == 0 && (exists || expected != 0) {
			if err := apiv1.CheckRevision(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, expected, doc.Current.Revision); err != nil {
				return err
			}
		}
		next, summary, err := change(doc)
		if err != nil {
			return err
		}
		if err := checkDNSEdit(ctx, doc.Current.Values, next.Values); err != nil {
			return err
		}
		if err := checkRefs(&tx.ReadTx, s.idx, next.Values); err != nil {
			return err
		}
		if err := checkListRefs(&tx.ReadTx, next.Values); err != nil {
			return err
		}
		now := s.now().UTC().Truncate(time.Second)
		updater := actor.ID
		if actor.Kind == apiv1.ActorSystem {
			updater = "system:" + actor.ID
		}
		next.Schema, next.Scope, next.UpdatedAt, next.UpdatedBy = apiv1.SchemaSettingsDocument, apiv1.SettingsScopeCluster, &now, updater
		next.Revision = doc.Current.Revision + 1 // Create starts at 1, Update adds 1
		hist := append([]apiv1.SettingsDocument{doc.Current}, doc.History...)
		if len(hist) > apiv1.MaxSettingsHistory {
			hist = slices.Clone(hist[:apiv1.MaxSettingsHistory])
		}
		rec := stored{Current: next, History: hist, Imported: slices.Clone(doc.Imported)}
		if !exists {
			rec.History = []apiv1.SettingsDocument{}
		}
		if len(keep) > 0 {
			chk := rec
			chk.History = hist
			if !keep[0](&chk) {
				return errNothing
			}
			rec.Imported = chk.Imported
		}
		data, _ := json.Marshal(rec)
		ch := store.Change{Actor: actor, Summary: summary}
		if exists {
			_, err = tx.Update(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, doc.Current.Revision, data, ch)
		} else {
			_, err = tx.Create(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, data, ch)
		}
		committed = rec
		return err
	})
	if apiv1.CodeOf(err) == apiv1.CodeAlreadyExists { // a concurrent first write won
		return apiv1.Errorf(apiv1.CodeRevisionMismatch, "settings %s changed: reload and retry", apiv1.SettingsScopeCluster)
	}
	if err != nil {
		return err
	}
	s.opts.Logger.Info("settings changed", "actor", actor.ID, "revision", committed.Current.Revision)
	s.setLive(committed, true)
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	return nil
}
