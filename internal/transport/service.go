// Package transport manages the cluster-wide peer transport settings
// (card 36): one versioned document (resource "transport", ID
// apiv1.TransportResourceID) holding the current settings and a bounded
// history of earlier versions. Changes are validated before they are
// stored (POST /api/v1/transport/validate answers the same checks without
// writing), every write is conditional on the revision the operator saw,
// and a rollback stores an earlier version again as a new revision, so the
// history only grows forward. The control stream delivers the current
// settings to every approved node (control.Options.Transport = Read) and
// reports per-node acknowledgments (Acks), which the view turns into
// applied / pending / offline / failed.
package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/publish"
	"meridian/internal/store"
)

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Changed is called after every committed write so snapshots are
	// rebuilt at once (control.Service.Notify).
	Changed func()
	// Acks returns every node's desired/applied transport revision
	// (control.Service.TransportAcks). nil: progress unknown.
	Acks func() map[string]publish.NodeAck
	Now  func() time.Time
}

// Service is the controller side of the transport settings.
type Service struct {
	src  auth.StoreSource
	opts Options
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{src: src, opts: opts}
}

// stored is the resource document.
type stored struct {
	Current apiv1.TransportSettings `json:"current"`
	// History are earlier versions, newest first, at most
	// apiv1.MaxTransportHistory.
	History []apiv1.TransportSettings `json:"history"`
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

// load reads the document; ok false while the settings were never changed.
func load(r *store.ReadTx) (doc stored, ok bool, err error) {
	res, err := r.Get(apiv1.ResourceTransport, apiv1.TransportResourceID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return stored{Current: apiv1.DefaultTransportSettings()}, false, nil
	}
	if err != nil {
		return doc, false, err
	}
	if err := json.Unmarshal(res.Data, &doc); err != nil {
		return doc, false, apiv1.Wrap(apiv1.CodeInternal, err, "decode transport settings")
	}
	doc.Current.Schema, doc.Current.Revision = apiv1.SchemaTransportSettings, res.Revision
	return doc, true, nil
}

// Read returns the settings snapshots carry (control.Options.Transport):
// nil while they were never changed, or when the stored record is invalid
// (nodes then keep their built-in defaults rather than losing every
// snapshot).
func Read(r *store.ReadTx) (*apiv1.TransportSettings, error) {
	doc, ok, err := load(r)
	if err != nil || !ok {
		return nil, err
	}
	if doc.Current.Validate() != nil {
		return nil, nil
	}
	return &doc.Current, nil
}

// Get returns the settings view with every approved node's progress.
func (s *Service) Get(ctx context.Context) (apiv1.Transport, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.Transport{}, err
	}
	var (
		doc   stored
		nodes []apiv1.NodeIdentity
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if doc, _, err = load(r); err != nil {
			return err
		}
		nodes, err = approved(r)
		return err
	}); err != nil {
		return apiv1.Transport{}, err
	}
	out := apiv1.Transport{Schema: apiv1.SchemaTransport, Current: doc.Current, Defaults: apiv1.DefaultTransportSettings(),
		History: doc.History, Nodes: make([]apiv1.TransportNode, 0, len(nodes))}
	if out.History == nil {
		out.History = []apiv1.TransportSettings{}
	}
	var acks map[string]publish.NodeAck
	if s.opts.Acks != nil {
		acks = s.opts.Acks()
	}
	for _, n := range nodes {
		tn := progress(n, doc.Current.Revision, acks)
		switch tn.State {
		case apiv1.TransportApplied:
			out.Counts.Applied++
		case apiv1.TransportPending:
			out.Counts.Pending++
		case apiv1.TransportFailed:
			out.Counts.Failed++
		default:
			out.Counts.Offline++
		}
		out.Nodes = append(out.Nodes, tn)
	}
	return out, nil
}

// progress judges one approved node against revision want.
func progress(n apiv1.NodeIdentity, want uint64, acks map[string]publish.NodeAck) apiv1.TransportNode {
	tn := apiv1.TransportNode{NodeID: n.ID, Hostname: n.Hostname, SiteID: n.SiteID, Conn: apiv1.ConnUnknown}
	a, ok := acks[n.ID]
	if !ok {
		tn.State = apiv1.TransportOffline
		return tn
	}
	tn.Conn, tn.AppliedRevision, tn.AppliedKnown = a.Conn, a.Applied, a.AppliedKnown
	switch {
	case a.AppliedKnown && a.Applied == want && a.Desired == want:
		tn.State = apiv1.TransportApplied
	case a.ApplyError != "":
		tn.State, tn.Error = apiv1.TransportFailed, a.ApplyError
	case a.Conn != apiv1.ConnOnline:
		tn.State = apiv1.TransportOffline
	default:
		tn.State = apiv1.TransportPending
	}
	return tn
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

// Validate answers what storing next would do, without writing.
func (s *Service) Validate(ctx context.Context, next apiv1.TransportSettings) (apiv1.TransportValidation, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.TransportValidation{}, err
	}
	var (
		doc   stored
		nodes []apiv1.NodeIdentity
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if doc, _, err = load(r); err != nil {
			return err
		}
		nodes, err = approved(r)
		return err
	}); err != nil {
		return apiv1.TransportValidation{}, err
	}
	return s.validation(doc.Current, next, nodes), nil
}

func (s *Service) validation(cur, next apiv1.TransportSettings, nodes []apiv1.NodeIdentity) apiv1.TransportValidation {
	errs, warns := next.Problems()
	v := apiv1.TransportValidation{Schema: apiv1.SchemaTransportValidation, Valid: len(errs) == 0,
		Errors: errs, Warnings: warns, Changes: cur.Diff(&next), BaseRevision: cur.Revision, Targets: len(nodes)}
	if v.Errors == nil {
		v.Errors = []apiv1.TransportProblem{}
	}
	if v.Warnings == nil {
		v.Warnings = []apiv1.TransportProblem{}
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
	return v
}

// Put stores next as the new current settings. expected is the revision
// the caller saw (If-Match; none only while the settings were never
// changed). Values identical to the current ones are refused: they would
// add a revision that changes nothing.
func (s *Service) Put(ctx context.Context, actor apiv1.Actor, expected uint64, next apiv1.TransportSettings) (apiv1.Transport, error) {
	if err := next.Validate(); err != nil {
		return apiv1.Transport{}, err
	}
	if err := s.write(ctx, actor, expected, func(doc stored) (apiv1.TransportSettings, string, error) {
		if doc.Current.SameValues(&next) {
			return next, "", apiv1.NewError(apiv1.CodeFailedPrecondition, "the settings already have these values")
		}
		return next, apiv1.TransportSummary(doc.Current.Diff(&next)), nil
	}); err != nil {
		return apiv1.Transport{}, err
	}
	return s.Get(ctx)
}

// Rollback stores the version with revision rb.Revision (0: built-in
// defaults) again as a new revision.
func (s *Service) Rollback(ctx context.Context, actor apiv1.Actor, expected uint64, rb apiv1.TransportRollback) (apiv1.Transport, error) {
	if err := s.write(ctx, actor, expected, func(doc stored) (apiv1.TransportSettings, string, error) {
		var target *apiv1.TransportSettings
		if rb.Revision == 0 {
			d := apiv1.DefaultTransportSettings()
			target = &d
		}
		for i := range doc.History {
			if target == nil && doc.History[i].Revision == rb.Revision {
				target = &doc.History[i]
			}
		}
		if target == nil {
			return apiv1.TransportSettings{}, "", apiv1.Errorf(apiv1.CodeNotFound,
				"transport settings revision %d is not in the history", rb.Revision).WithField("revision")
		}
		next := *target
		next.Note = rb.Note
		if next.Note == "" {
			next.Note = fmt.Sprintf("rollback to r%d", rb.Revision)
		}
		if doc.Current.SameValues(&next) {
			return next, "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "the current settings already equal revision %d", rb.Revision)
		}
		return next, fmt.Sprintf("rollback to r%d: %s", rb.Revision, apiv1.TransportSummary(doc.Current.Diff(&next))), nil
	}); err != nil {
		return apiv1.Transport{}, err
	}
	return s.Get(ctx)
}

func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

// write runs one conditional change: change maps the stored document to
// the next settings and a summary. The replaced version joins the
// history.
func (s *Service) write(ctx context.Context, actor apiv1.Actor, expected uint64,
	change func(doc stored) (apiv1.TransportSettings, string, error)) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		doc, exists, err := load(&tx.ReadTx)
		if err != nil {
			return err
		}
		if exists || expected != 0 {
			if err := apiv1.CheckRevision(apiv1.ResourceTransport, apiv1.TransportResourceID, expected, doc.Current.Revision); err != nil {
				return err
			}
		}
		next, summary, err := change(doc)
		if err != nil {
			return err
		}
		now := s.now().UTC().Truncate(time.Second)
		next.Schema, next.UpdatedAt, next.UpdatedBy = apiv1.SchemaTransportSettings, &now, actor.ID
		next.Revision = doc.Current.Revision + 1 // Create starts at 1, Update adds 1
		hist := append([]apiv1.TransportSettings{doc.Current}, doc.History...)
		if len(hist) > apiv1.MaxTransportHistory {
			hist = slices.Clone(hist[:apiv1.MaxTransportHistory])
		}
		data, _ := json.Marshal(stored{Current: next, History: hist})
		ch := store.Change{Actor: actor, Summary: summary}
		if exists {
			_, err = tx.Update(apiv1.ResourceTransport, apiv1.TransportResourceID, doc.Current.Revision, data, ch)
		} else {
			_, err = tx.Create(apiv1.ResourceTransport, apiv1.TransportResourceID, data, ch)
		}
		return err
	})
	if apiv1.CodeOf(err) == apiv1.CodeAlreadyExists { // a concurrent first write won
		return apiv1.Errorf(apiv1.CodeRevisionMismatch, "transport %s changed: reload and retry", apiv1.TransportResourceID)
	}
	if err != nil {
		return err
	}
	s.opts.Logger.Info("peer transport settings changed", "actor", actor.ID)
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	return nil
}
