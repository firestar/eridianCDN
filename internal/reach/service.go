package reach

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// DefaultEnrollTTL is how long the controller keeps dialing an
// enrollment target.
const DefaultEnrollTTL = 24 * time.Hour

// Control is what the Service needs from the control stream
// (control.Service).
type Control interface {
	ReachObserved(id string) (control.ReachObservation, bool)
	SetAssignment(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.NodeAssignment) (apiv1.NodeIdentity, error)
}

// Options configure the Service.
type Options struct {
	Logger  *slog.Logger
	Enroll  *enroll.Service
	Control Control
	Dialer  *Dialer
	// Changed is called after every committed write (control.Service.Notify).
	Changed func()
	// Endpoint is the cluster's pushed controller endpoint
	// (listenctl.Service.Endpoint), shown for nodes without their own
	// controller URLs.
	Endpoint func() *apiv1.ControllerEndpoint
	// SyncEvery re-reads the targets (default 2s).
	SyncEvery time.Duration
	Now       func() time.Time
}

// Service manages reach records and controller-dialed enrollments and
// keeps the Dialer's targets in sync ("controller.reach").
type Service struct {
	src  auth.StoreSource
	opts Options
	kick chan struct{}

	mu      sync.Mutex
	tokens  map[string]heldToken // enrollment ID -> invitation token (memory only)
	noAddr  map[string]bool      // controller_dials nodes without a control address
	// dialed is the control address each node was last dialed at (the
	// node_dials handover keeps dialing it there).
	dialed map[string]string
	started chan struct{}
	once    sync.Once
}

type heldToken struct {
	invitationID string
	token        string
	expires      time.Time
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.SyncEvery <= 0 {
		opts.SyncEvery = 2 * time.Second
	}
	return &Service{src: src, opts: opts, kick: make(chan struct{}, 1), tokens: map[string]heldToken{}, noAddr: map[string]bool{}}
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.reach" }

func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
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

// Kick re-syncs the dialer targets soon.
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Service) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	s.Kick()
}

// Run keeps the dialer targets in sync until ctx ends.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	if s.opts.Dialer != nil {
		select {
		case <-s.opts.Dialer.Ready():
		case <-ctx.Done():
			return nil
		}
	}
	t := time.NewTicker(s.opts.SyncEvery)
	defer t.Stop()
	for {
		if err := s.sync(ctx); err != nil && ctx.Err() == nil {
			s.opts.Logger.Warn("reach targets not synced", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-s.kick:
		}
	}
}

// ---- records ----

func decodeRecord(res store.Resource) (apiv1.NodeReach, error) {
	var n apiv1.NodeReach
	if err := json.Unmarshal(res.Data, &n); err != nil {
		return n, apiv1.Wrap(apiv1.CodeInternal, err, "decode reach record")
	}
	n.Schema, n.Revision = apiv1.SchemaNodeReach, res.Revision
	return n, nil
}

// Read returns every reach record by node or group ID
// (control.Options.Reach). Invalid records are skipped.
func Read(r *store.ReadTx) (map[string]apiv1.NodeReach, error) {
	out := map[string]apiv1.NodeReach{}
	err := listAll(r, apiv1.ResourceNodeReach, func(res store.Resource) error {
		if n, err := decodeRecord(res); err == nil && n.Validate() == nil {
			out[res.ID] = n
		}
		return nil
	})
	return out, err
}

func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) error) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			if err := fn(res); err != nil {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func readNodes(r *store.ReadTx) ([]apiv1.NodeIdentity, error) {
	var out []apiv1.NodeIdentity
	err := listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
		var n apiv1.NodeIdentity
		if err := json.Unmarshal(res.Data, &n); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
		}
		n.Revision = res.Revision
		out = append(out, n)
		return nil
	})
	return out, err
}

// readSites reads the sites by ID (card PD3: their exposure).
func readSites(r *store.ReadTx) (map[string]apiv1.Site, error) {
	out := map[string]apiv1.Site{}
	err := listAll(r, apiv1.ResourceSite, func(res store.Resource) error {
		var st apiv1.Site
		if err := json.Unmarshal(res.Data, &st); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode site")
		}
		out[st.ID] = st
		return nil
	})
	return out, err
}

// linkSource is the control stream's view of delivered peer links (card
// PD3, control.Service).
type linkSource interface {
	PeerLinksOf(id string) []apiv1.PeerLink
}

func live(n apiv1.NodeIdentity) bool {
	return n.Membership == apiv1.MembershipPending || n.Membership == apiv1.MembershipApproved
}

func blank(scope, id string) apiv1.NodeReach {
	return apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: scope, ID: id}
}

// Group returns group id's record (revision 0: none).
func (s *Service) Group(ctx context.Context, id string) (apiv1.NodeReach, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixGroup); err != nil {
		return apiv1.NodeReach{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.NodeReach{}, err
	}
	out := blank(apiv1.ReachScopeGroup, id)
	err = st.View(ctx, func(r *store.ReadTx) error {
		if _, err := r.Get(apiv1.ResourceGroup, id); err != nil {
			return err
		}
		res, err := r.Get(apiv1.ResourceNodeReach, id)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		out, err = decodeRecord(res)
		return err
	})
	return out, err
}

// Put replaces node or group id's record; expected is the revision the
// caller saw (0: none existed). An empty request is stored as a record
// that inherits everything; Delete removes it.
func (s *Service) Put(ctx context.Context, actor apiv1.Actor, scope, id string, expected uint64, req apiv1.NodeReachRequest) (apiv1.NodeReach, error) {
	if err := req.Validate(scope); err != nil {
		return apiv1.NodeReach{}, err
	}
	kind, prefix := apiv1.ResourceNode, apiv1.PrefixNode
	if scope == apiv1.ReachScopeGroup {
		kind, prefix = apiv1.ResourceGroup, apiv1.PrefixGroup
	}
	if err := apiv1.ValidateID(id, prefix); err != nil {
		return apiv1.NodeReach{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.NodeReach{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	next := apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: scope, ID: id, Mode: req.Mode,
		Addresses: req.Addresses, Exposure: req.Exposure, UpdatedAt: &now, UpdatedBy: actor.ID}
	for _, u := range req.ControllerURLs {
		next.ControllerURLs = append(next.ControllerURLs, apiv1.TrimReachURL(u))
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if res, err := tx.Get(kind, id); err != nil {
			return err
		} else if scope == apiv1.ReachScopeNode {
			var n apiv1.NodeIdentity
			if json.Unmarshal(res.Data, &n) == nil && !live(n) {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "server %s is %s", id, n.Membership)
			}
		}
		cur, gerr := tx.Get(apiv1.ResourceNodeReach, id)
		exists := gerr == nil
		if gerr != nil && apiv1.CodeOf(gerr) != apiv1.CodeNotFound {
			return gerr
		}
		var curRev uint64
		if exists {
			curRev = cur.Revision
		}
		if exists || expected != 0 {
			if err := apiv1.CheckRevision(apiv1.ResourceNodeReach, id, expected, curRev); err != nil {
				return err
			}
		}
		next.Revision = curRev + 1
		data, _ := json.Marshal(next)
		ch := store.Change{Actor: actor, Summary: "reach " + string(next.Mode) + " for " + id}
		if exists {
			_, err := tx.Update(apiv1.ResourceNodeReach, id, curRev, data, ch)
			return err
		}
		// Recreate, not Create: a record removed by Delete is a tombstone,
		// and the store never re-creates a deleted ID.
		rev, err := tx.Recreate(apiv1.ResourceNodeReach, id, data, ch)
		next.Revision = rev.Number
		return err
	})
	if apiv1.CodeOf(err) == apiv1.CodeAlreadyExists {
		return apiv1.NodeReach{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "reach for %s changed: reload and retry", id)
	}
	if err != nil {
		return apiv1.NodeReach{}, err
	}
	s.opts.Logger.Info("reach changed", "id", id, "mode", next.Mode, "actor", actor.ID)
	s.changed()
	return next, nil
}

// Delete removes node or group id's record (inherit everything). id must
// carry scope's prefix: a node ID on the group path (or the reverse) is
// rejected rather than deleting the other scope's record.
func (s *Service) Delete(ctx context.Context, actor apiv1.Actor, scope, id string, expected uint64) error {
	prefix := apiv1.PrefixNode
	switch scope {
	case apiv1.ReachScopeNode:
	case apiv1.ReachScopeGroup:
		prefix = apiv1.PrefixGroup
	default:
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown reach scope %q", scope).WithField("scope")
	}
	if err := apiv1.ValidateID(id, prefix); err != nil {
		return err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Delete(apiv1.ResourceNodeReach, id, expected, store.Change{Actor: actor, Summary: "reach reset for " + id})
		return err
	})
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// ---- status ----

// world is one consistent read of nodes, records and enrollments.
type world struct {
	nodes  []apiv1.NodeIdentity
	recs   map[string]apiv1.NodeReach
	enrols []apiv1.ReachEnrollment
	sites  map[string]apiv1.Site // card PD3: site exposure
	// dialed are the persisted dial marks by node ID (dialed.go).
	dialed map[string]dialedMark
}

func (s *Service) view(ctx context.Context) (world, error) {
	st, err := s.store()
	if err != nil {
		return world{}, err
	}
	var w world
	err = st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if w.nodes, err = readNodes(r); err != nil {
			return err
		}
		if w.recs, err = Read(r); err != nil {
			return err
		}
		if w.sites, err = readSites(r); err != nil {
			return err
		}
		if w.enrols, err = readEnrollments(r); err != nil {
			return err
		}
		w.dialed, err = readDialed(r)
		return err
	})
	return w, err
}

func (s *Service) status(w world, n apiv1.NodeIdentity) apiv1.ReachStatus {
	res := apiv1.ResolveReach(w.recs, n.ID, n.GroupIDs)
	st := apiv1.ReachStatus{Schema: apiv1.SchemaReachStatus, NodeID: n.ID, Name: n.Name, Mode: res.Mode, ModeFrom: res.ModeFrom,
		Addresses: res.Addresses, Reported: []apiv1.ReachReported{}, Guessed: []apiv1.ReachRole{},
		ControllerURLs: res.ControllerURLs, ControllerURLsFrom: res.URLsFrom, Record: blank(apiv1.ReachScopeNode, n.ID)}
	if rec, ok := w.recs[n.ID]; ok {
		st.Record = rec
	}
	if st.Addresses == nil {
		st.Addresses = []apiv1.ReachAddress{}
	}
	if len(st.ControllerURLs) == 0 && s.opts.Endpoint != nil {
		if ep := s.opts.Endpoint(); ep != nil && len(ep.URLs) > 0 {
			st.ControllerURLs, st.ControllerURLsFrom = slices.Clone(ep.URLs), "listen"
		}
	}
	if st.ControllerURLs == nil {
		st.ControllerURLs = []string{}
	}
	if s.opts.Control != nil {
		if o, ok := s.opts.Control.ReachObserved(n.ID); ok {
			if o.Reported != nil {
				st.Reported = o.Reported
			}
			if o.Guessed != nil {
				st.Guessed = o.Guessed
			}
			st.ControlListen = o.ControlListen
			if !o.LastNodeDialed.IsZero() {
				t := o.LastNodeDialed
				st.NodeDials.LastOK = &t
			}
		}
	}
	if s.opts.Dialer != nil {
		if d, ok := s.opts.Dialer.Status(n.ID, ""); ok {
			st.ControllerDials = d
		}
	}
	// Card PD3: edge exposure, LAN membership and the delivered peer links.
	var site *apiv1.Site
	if sv, ok := w.sites[n.SiteID]; ok {
		site = &sv
	}
	st.Exposure, st.ExposureFrom = apiv1.ResolveExposure(res, site)
	st.OnLAN = apiv1.LinkEndpointOf(n.ID, res, n.PeerAddress).OnLAN
	if lc, ok := s.opts.Control.(linkSource); ok {
		st.PeerLinks = lc.PeerLinksOf(n.ID)
	}
	if res.Mode == apiv1.ReachControllerDials && res.Address(apiv1.ReachRoleControl) == "" {
		st.ControllerDials.LastError = "no control listener address set for this server"
	}
	return st
}

// Status returns node id's reachability and connection state.
func (s *Service) Status(ctx context.Context, id string) (apiv1.ReachStatus, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
		return apiv1.ReachStatus{}, err.(*apiv1.Error).WithField("id")
	}
	w, err := s.view(ctx)
	if err != nil {
		return apiv1.ReachStatus{}, err
	}
	for _, n := range w.nodes {
		if n.ID == id {
			return s.status(w, n), nil
		}
	}
	return apiv1.ReachStatus{}, apiv1.Errorf(apiv1.CodeNotFound, "server %s not found", id)
}

// List returns live nodes' reachability in ID order after after, at most
// limit (default 100, max 1000), optionally only one mode.
func (s *Service) List(ctx context.Context, after string, limit int, mode apiv1.ReachMode) ([]apiv1.ReachStatus, error) {
	if mode != "" && !mode.Valid() {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown mode %q", mode).WithField("mode")
	}
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	w, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(w.nodes, func(i, j int) bool { return w.nodes[i].ID < w.nodes[j].ID })
	out := []apiv1.ReachStatus{}
	for _, n := range w.nodes {
		if n.ID <= after || !live(n) {
			continue
		}
		st := s.status(w, n)
		if mode != "" && st.Mode != mode {
			continue
		}
		out = append(out, st)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// ---- dialer targets ----

func (s *Service) sync(ctx context.Context) error {
	w, err := s.view(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	var targets []Target
	noAddr := map[string]bool{}
	s.mu.Lock()
	prev := s.dialed
	s.mu.Unlock()
	dialed := map[string]string{}
	for _, n := range w.nodes {
		if !live(n) {
			continue
		}
		res := apiv1.ResolveReach(w.recs, n.ID, n.GroupIDs)
		if res.Mode != apiv1.ReachControllerDials {
			// Handover to node_dials: a node that still runs on
			// controller-opened connections never dials (it only learns
			// the new mode from an approved snapshot delivered over one),
			// so it keeps being dialed until it dials in itself: also
			// while pending and after a controller restart (dialed.go).
			if addr := s.keepDialing(w, n, res, prev); addr != "" {
				dialed[n.ID] = addr
				targets = append(targets, Target{NodeID: n.ID, Address: addr})
			}
			continue
		}
		addr := res.Address(apiv1.ReachRoleControl)
		if addr == "" {
			noAddr[n.ID] = true
			continue
		}
		dialed[n.ID] = addr
		targets = append(targets, Target{NodeID: n.ID, Address: addr})
	}
	for _, e := range w.enrols {
		if e.State != apiv1.ReachEnrollDialing {
			continue
		}
		if !now.Before(e.ExpiresAt) {
			if err := s.setEnrollState(ctx, e.ID, func(e *apiv1.ReachEnrollment) { e.State = apiv1.ReachEnrollExpired }); err != nil {
				s.opts.Logger.Warn("could not expire reach enrollment", "id", e.ID, "err", err)
			}
			continue
		}
		targets = append(targets, Target{EnrollID: e.ID, Address: e.Address, HostKey: e.HostKey})
	}
	s.mu.Lock()
	s.noAddr, s.dialed = noAddr, dialed
	s.mu.Unlock()
	s.syncMarks(ctx, w.dialed, dialed, now)
	if s.opts.Dialer != nil {
		s.opts.Dialer.Sync(targets)
	}
	return nil
}

// handoverAddr is where to keep dialing node id after it left
// controller_dials: its last heartbeat came over a controller-opened
// connection (none over one it opened since). The explicit control
// address wins, else the one it was dialed at; "" ends the handover.
func (s *Service) handoverAddr(id string, res apiv1.ReachResolution, prev map[string]string) string {
	if s.opts.Control == nil {
		return ""
	}
	o, ok := s.opts.Control.ReachObserved(id)
	if !ok || o.LastControllerDialed.IsZero() || !o.LastControllerDialed.After(o.LastNodeDialed) {
		return ""
	}
	if addr := res.Address(apiv1.ReachRoleControl); addr != "" {
		return addr
	}
	return prev[id]
}
