// Package agentsettings manages per-group defaults and per-server
// overrides of agent settings (card 42b): the per-transfer receive cap,
// the report (heartbeat) interval and the full inventory scan interval.
// One revisioned record per group or node (resource "agent_settings",
// ID = the group's or node's ID); unset fields inherit. Writes are
// conditional on the revision the operator saw (If-Match; none only before
// the first write) and validated first (the validate endpoints answer the
// same checks plus the nodes affected, without writing). The control
// stream resolves and delivers the values (control.Options.AgentSettings
// = Read) and reports acknowledgments (control.Service.AgentAcks).
package agentsettings

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Changed is called after every committed write (control.Service.Notify).
	Changed func()
	// Acks returns nodes' delivered and acknowledged settings
	// (control.Service.AgentAcks). nil: progress unknown.
	Acks func() map[string]control.AgentAck
	// Heartbeat returns the controller's heartbeat in seconds
	// (control.Service.HeartbeatSeconds). nil: control.DefaultHeartbeat.
	Heartbeat func() int
	Now       func() time.Time
	// Config returns a node's last configuration-file report (card ST3,
	// control.Service.NodeConfig). nil: unknown.
	Config func(id string) (apiv1.NodeConfigReport, bool)
}

// Service is the controller side of agent settings.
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

func (s *Service) heartbeat() int {
	if s.opts.Heartbeat != nil {
		return s.opts.Heartbeat()
	}
	return int(control.DefaultHeartbeat / time.Second)
}

func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

func decode(res store.Resource) (apiv1.AgentSettings, error) {
	var a apiv1.AgentSettings
	if err := json.Unmarshal(res.Data, &a); err != nil {
		return a, apiv1.Wrap(apiv1.CodeInternal, err, "decode agent settings")
	}
	a.Schema, a.Revision = apiv1.SchemaAgentSettings, res.Revision
	return a, nil
}

// Read returns every record by group or node ID
// (control.Options.AgentSettings). Invalid records are skipped so one bad
// record cannot block every snapshot.
func Read(r *store.ReadTx) (map[string]apiv1.AgentSettings, error) {
	out := map[string]apiv1.AgentSettings{}
	after := ""
	for {
		page, err := r.List(apiv1.ResourceAgentSettings, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, res := range page {
			if a, err := decode(res); err == nil && a.Validate() == nil {
				out[res.ID] = a
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// world is what resolution needs: every node, group and record.
type world struct {
	nodes  []apiv1.NodeIdentity
	byID   map[string]apiv1.NodeIdentity
	groups map[string]apiv1.Group
	recs   map[string]apiv1.AgentSettings
	// autoNames: a nameserver domain is chosen (contract v50).
	autoNames bool
}

func load(r *store.ReadTx) (world, error) {
	w := world{byID: map[string]apiv1.NodeIdentity{}, groups: map[string]apiv1.Group{}}
	var err error
	if w.recs, err = Read(r); err != nil {
		return w, err
	}
	domain, err := nsauto.SettingDomainID(r)
	if err != nil {
		return w, err
	}
	w.autoNames = domain != ""
	for _, kind := range []apiv1.ResourceKind{apiv1.ResourceNode, apiv1.ResourceGroup} {
		after := ""
		for {
			page, err := r.List(kind, after, 1000)
			if err != nil {
				return w, err
			}
			for _, res := range page {
				if kind == apiv1.ResourceNode {
					var n apiv1.NodeIdentity
					if json.Unmarshal(res.Data, &n) == nil {
						n.Revision = res.Revision
						w.nodes = append(w.nodes, n)
						w.byID[n.ID] = n
					}
				} else {
					var g apiv1.Group
					if json.Unmarshal(res.Data, &g) == nil {
						g.ID, g.Revision = res.ID, res.Revision
						w.groups[g.ID] = g
					}
				}
			}
			if len(page) < 1000 {
				break
			}
			after = page[len(page)-1].ID
		}
	}
	return w, nil
}

func (w world) refs(n apiv1.NodeIdentity) []apiv1.AgentGroupRef {
	out := make([]apiv1.AgentGroupRef, 0, len(n.GroupIDs))
	for _, gid := range n.GroupIDs {
		g, ok := w.groups[gid]
		if !ok {
			continue
		}
		ref := apiv1.AgentGroupRef{GroupID: gid, Name: g.Name}
		if rec, ok := w.recs[gid]; ok {
			ref.Settings = &rec
		}
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].GroupID < out[j].GroupID
	})
	return out
}

// resolve is node n's resolution under w (what the control stream
// delivers to approved nodes).
func (w world) resolve(n apiv1.NodeIdentity) (apiv1.AgentEffective, apiv1.AgentSources, string, []apiv1.AgentGroupRef) {
	res, refs := w.resolveFull(n)
	return res.Effective, res.Sources, res.DefaultsGroup, refs
}

// resolveFull is n's resolution of every node key (cards 42b and ST3).
func (w world) resolveFull(n apiv1.NodeIdentity) (apiv1.NodeResolution, []apiv1.AgentGroupRef) {
	var override, cluster *apiv1.AgentSettings
	if rec, ok := w.recs[n.ID]; ok {
		override = &rec
	}
	if rec, ok := w.recs[apiv1.NodeDefaultsID]; ok {
		cluster = &rec
	}
	refs := w.refs(n)
	return apiv1.ResolveNode(override, refs, cluster), refs
}

func (s *Service) view(ctx context.Context) (world, error) {
	st, err := s.store()
	if err != nil {
		return world{}, err
	}
	var w world
	err = st.View(ctx, func(r *store.ReadTx) error {
		var err error
		w, err = load(r)
		return err
	})
	return w, err
}

// List returns every stored record.
func (s *Service) List(ctx context.Context) (apiv1.AgentSettingsList, error) {
	w, err := s.view(ctx)
	if err != nil {
		return apiv1.AgentSettingsList{}, err
	}
	out := apiv1.AgentSettingsList{Schema: apiv1.SchemaAgentSettingsList, Groups: []apiv1.AgentSettingsRecord{},
		Nodes: []apiv1.AgentSettingsRecord{}, HeartbeatLimit: s.heartbeat()}
	ids := make([]string, 0, len(w.recs))
	for id := range w.recs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		rec := apiv1.AgentSettingsRecord{ID: id, Settings: w.recs[id]}
		switch {
		case id == apiv1.NodeDefaultsID:
			// The cluster default record (card ST3): GET /api/v1/settings/node.
		case strings.HasPrefix(id, apiv1.PrefixGroup):
			out.Groups = append(out.Groups, rec)
		default:
			out.Nodes = append(out.Nodes, rec)
		}
	}
	return out, nil
}

func blank() apiv1.AgentSettings { return apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings} }

func (w world) record(id string) apiv1.AgentSettings {
	if rec, ok := w.recs[id]; ok {
		return rec
	}
	return blank()
}

func (w world) group(id string) (apiv1.Group, error) {
	g, ok := w.groups[id]
	if !ok {
		return g, apiv1.Errorf(apiv1.CodeNotFound, "group %s not found", id).WithDetail("kind", string(apiv1.ResourceGroup)).WithDetail("resource_id", id)
	}
	return g, nil
}

func (w world) node(id string) (apiv1.NodeIdentity, error) {
	n, ok := w.byID[id]
	if !ok {
		return n, apiv1.Errorf(apiv1.CodeNotFound, "node %s not found", id).WithDetail("kind", string(apiv1.ResourceNode)).WithDetail("resource_id", id)
	}
	return n, nil
}

// GetGroup returns group id's view.
func (s *Service) GetGroup(ctx context.Context, id string) (apiv1.GroupAgentSettings, error) {
	w, err := s.view(ctx)
	if err != nil {
		return apiv1.GroupAgentSettings{}, err
	}
	return s.groupView(w, id)
}

func (s *Service) groupView(w world, id string) (apiv1.GroupAgentSettings, error) {
	g, err := w.group(id)
	if err != nil {
		return apiv1.GroupAgentSettings{}, err
	}
	out := apiv1.GroupAgentSettings{Schema: apiv1.SchemaGroupAgentSettings, GroupID: id, Name: g.Name,
		Settings: w.record(id), HeartbeatLimit: s.heartbeat()}
	for _, n := range w.nodes {
		if !live(n) || !memberOf(n, id) {
			continue
		}
		out.Members++
		if _, _, gid, _ := w.resolve(n); gid == id {
			out.Inheriting++
			if rec, ok := w.recs[n.ID]; ok && hasValues(rec) {
				out.Overrides++
			}
		}
	}
	return out, nil
}

func live(n apiv1.NodeIdentity) bool {
	return n.Membership != apiv1.MembershipRevoked && n.Membership != apiv1.MembershipDecommissioned
}

func memberOf(n apiv1.NodeIdentity, gid string) bool {
	for _, g := range n.GroupIDs {
		if g == gid {
			return true
		}
	}
	return false
}

func hasValues(a apiv1.AgentSettings) bool {
	a.DefaultsGroupID = ""
	return !a.Empty()
}

// GetNode returns node id's view.
func (s *Service) GetNode(ctx context.Context, id string) (apiv1.NodeAgentSettings, error) {
	w, err := s.view(ctx)
	if err != nil {
		return apiv1.NodeAgentSettings{}, err
	}
	return s.nodeView(w, id)
}

func (s *Service) nodeView(w world, id string) (apiv1.NodeAgentSettings, error) {
	n, err := w.node(id)
	if err != nil {
		return apiv1.NodeAgentSettings{}, err
	}
	res, refs := w.resolveFull(n)
	out := apiv1.NodeAgentSettings{Schema: apiv1.SchemaNodeAgentSettings, NodeID: id, Override: w.record(id), Groups: refs,
		DefaultsGroup: res.DefaultsGroup, Effective: res.Effective, Sources: res.Sources, HeartbeatLimit: s.heartbeat(),
		Cluster: w.record(apiv1.NodeDefaultsID), Values: res.Values, ValueSources: res.ValueSources}
	out.File = s.fileState(id, res)
	out.State, out.Error = s.state(n, res)
	return out, nil
}

// state judges whether node n runs with res.
func (s *Service) state(n apiv1.NodeIdentity, res apiv1.NodeResolution) (apiv1.AgentApplyState, string) {
	eff, values := res.Effective, res.Delivery().Hash()
	if n.Membership != apiv1.MembershipApproved {
		return apiv1.AgentNotDelivered, ""
	}
	if s.opts.Acks == nil {
		return apiv1.AgentOffline, ""
	}
	a, ok := s.opts.Acks()[n.ID]
	switch {
	case !ok:
		return apiv1.AgentOffline, ""
	case a.AppliedKnown && a.Applied == eff && a.Desired == eff && a.AppliedValues == values && a.DesiredValues == values:
		return apiv1.AgentApplied, ""
	case a.ApplyError != "":
		return apiv1.AgentFailed, a.ApplyError
	case a.Conn != apiv1.ConnOnline:
		return apiv1.AgentOffline, ""
	default:
		return apiv1.AgentPending, ""
	}
}

// target is what a validation or write is about.
type target struct {
	id    string
	group bool
}

// sameName is the approved server that already has the nameserver name
// next types on server id ("": none). Only a name that changes is checked,
// so a pair stored earlier does not block other settings, and only while a
// nameserver domain is chosen: without one names are as before v50.
func (w world) sameName(id string, cur, next apiv1.AgentSettings) string {
	name := nsauto.TypedName(next)
	if !w.autoNames || name == "" || name == nsauto.TypedName(cur) {
		return ""
	}
	for _, m := range w.nodes {
		if m.ID != id && m.Membership == apiv1.MembershipApproved && nsauto.TypedName(w.recs[m.ID]) == name {
			return m.Name
		}
	}
	return ""
}

// check validates next for t under w: errors, warnings, and the nodes
// whose resolved values change.
func (s *Service) check(w world, t target, next apiv1.AgentSettings) (apiv1.AgentSettingsValidation, error) {
	var n apiv1.NodeIdentity
	cluster := t.id == apiv1.NodeDefaultsID
	switch {
	case cluster:
	case t.group:
		if _, err := w.group(t.id); err != nil {
			return apiv1.AgentSettingsValidation{}, err
		}
	default:
		var err error
		if n, err = w.node(t.id); err != nil {
			return apiv1.AgentSettingsValidation{}, err
		}
	}
	cur := w.record(t.id)
	errs := next.Problems()
	if (t.group || cluster) && next.DefaultsGroupID != "" {
		errs = append(errs, apiv1.TransportProblem{Field: "defaults_group_id", Message: "applies to servers only"})
	}
	// nameserver.public_name names one server: a group or the cluster
	// default would give every server the same name (contract v48 7.1).
	if _, ok := next.Values[apiv1.NodeKeyNameserverPublicName]; ok && (t.group || cluster) {
		errs = append(errs, apiv1.TransportProblem{Field: "values." + apiv1.NodeKeyNameserverPublicName,
			Message: "is set per server only: set it on each server's own settings, not on a group or the cluster default"})
	}
	if o := w.sameName(t.id, cur, next); o != "" && !t.group && !cluster {
		errs = append(errs, apiv1.TransportProblem{Field: "values." + apiv1.NodeKeyNameserverPublicName,
			Message: "is already the name typed on server " + o + ": every nameserver needs its own name"})
	}
	if !t.group && !cluster && next.DefaultsGroupID != "" && !memberOf(n, next.DefaultsGroupID) {
		errs = append(errs, apiv1.TransportProblem{Field: "defaults_group_id", Message: "the server is not in this group"})
	}
	v := apiv1.AgentSettingsValidation{Schema: apiv1.SchemaAgentSettingsValidation, Errors: errs, Warnings: []apiv1.TransportProblem{},
		Changes: apiv1.DiffAgentSettings(&cur, &next), BaseRevision: cur.Revision}
	if v.Errors == nil {
		v.Errors = []apiv1.TransportProblem{}
	}
	v.Valid = len(v.Errors) == 0
	if !v.Valid {
		return v, nil
	}
	hb := s.heartbeat()
	if p := next.ReportIntervalSeconds; p != nil && *p > hb {
		v.Warnings = append(v.Warnings, apiv1.TransportProblem{Field: string(apiv1.AgentFieldReport),
			Message: fmt.Sprintf("above the controller heartbeat (%d s): servers still report every %d s", hb, hb)})
	}
	if p := next.ReportIntervalSeconds; p != nil && *p < 5 {
		v.Warnings = append(v.Warnings, apiv1.TransportProblem{Field: string(apiv1.AgentFieldReport),
			Message: "reports more often than every 5 s add controller load on large fleets"})
	}
	if p := next.ScanIntervalMinutes; p != nil && *p < 5 {
		v.Warnings = append(v.Warnings, apiv1.TransportProblem{Field: string(apiv1.AgentFieldScan),
			Message: "full scans more often than every 5 minutes re-read every folder and cost disk I/O on large shares"})
	}
	v.Warnings = append(v.Warnings, valueWarnings(cur.Values, next.Values)...)
	// Affected: nodes whose resolution changes.
	after := world{nodes: w.nodes, byID: w.byID, groups: w.groups, recs: make(map[string]apiv1.AgentSettings, len(w.recs)+1)}
	for k, r := range w.recs {
		after.recs[k] = r
	}
	after.recs[t.id] = next
	for _, m := range w.nodes {
		if !live(m) || (!cluster && t.group && !memberOf(m, t.id)) || (!cluster && !t.group && m.ID != t.id) {
			continue
		}
		a, _ := w.resolveFull(m)
		b, _ := after.resolveFull(m)
		if a.Effective != b.Effective || a.Delivery().Hash() != b.Delivery().Hash() {
			v.Affected++
		}
	}
	return v, nil
}

// Validate answers what storing next for group or node id would do.
func (s *Service) Validate(ctx context.Context, id string, group bool, next apiv1.AgentSettings) (apiv1.AgentSettingsValidation, error) {
	w, err := s.view(ctx)
	if err != nil {
		return apiv1.AgentSettingsValidation{}, err
	}
	return s.check(w, target{id, group}, next)
}

// Put stores next for group or node id. expected is the revision the
// caller saw (If-Match; none only before the first write). Empty settings
// clear every override (inherit all).
func (s *Service) Put(ctx context.Context, actor apiv1.Actor, id string, group bool, expected uint64, next apiv1.AgentSettings) error {
	if err := next.Validate(); err != nil {
		return err
	}
	return s.change(ctx, actor, id, group, expected, func(w world, cur apiv1.AgentSettings, _ []apiv1.AgentSettings) (apiv1.AgentSettings, string, error) {
		v, err := s.check(w, target{id, group}, next)
		if err != nil {
			return next, "", err
		}
		if !v.Valid {
			e := v.Errors[0]
			return next, "", apiv1.NewError(apiv1.CodeInvalidArgument, e.Field+" "+e.Message).WithField(e.Field)
		}
		if cur.SameValues(&next) {
			return next, "", apiv1.NewError(apiv1.CodeFailedPrecondition, "the settings already have these values")
		}
		return next, apiv1.AgentSummary(v.Changes), nil
	})
}

// Rollback stores the version of group or node id (or NodeDefaultsID)
// with revision rb.Revision (0: no settings, inherit everything) again as
// a new revision. expected is the current revision (If-Match).
func (s *Service) Rollback(ctx context.Context, actor apiv1.Actor, id string, group bool, expected uint64, rb apiv1.VersionRollback) error {
	if err := rb.Validate(); err != nil {
		return err
	}
	return s.change(ctx, actor, id, group, expected, func(w world, cur apiv1.AgentSettings, hist []apiv1.AgentSettings) (apiv1.AgentSettings, string, error) {
		var next *apiv1.AgentSettings
		if rb.Revision == 0 {
			b := blank()
			next = &b
		}
		for i := range hist {
			if next == nil && hist[i].Revision == rb.Revision {
				h := hist[i]
				next = &h
			}
		}
		if next == nil {
			return cur, "", apiv1.Errorf(apiv1.CodeNotFound, "agent settings revision %d of %s is not in the history", rb.Revision, id).WithField("revision")
		}
		n := *next
		n.Schema, n.Revision, n.Note = apiv1.SchemaAgentSettings, 0, rb.Note
		if n.Note == "" {
			n.Note = fmt.Sprintf("rollback to r%d", rb.Revision)
		}
		if cur.SameValues(&n) {
			return n, "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "the current settings already equal revision %d", rb.Revision).WithField("revision")
		}
		v, err := s.check(w, target{id, group}, n)
		if err != nil {
			return n, "", err
		}
		if !v.Valid {
			e := v.Errors[0]
			return n, "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "revision %d can no longer be restored: %s %s", rb.Revision, e.Field, e.Message).
				WithField("revision")
		}
		return n, fmt.Sprintf("rollback to r%d: %s", rb.Revision, apiv1.AgentSummary(v.Changes)), nil
	})
}

// change runs one conditional write of id's record: next maps the world,
// the current record and its earlier versions to the next record and a
// summary. Imported keys stay the controller's (card ST3); the replaced
// version joins the history.
func (s *Service) change(ctx context.Context, actor apiv1.Actor, id string, group bool, expected uint64,
	next func(w world, cur apiv1.AgentSettings, hist []apiv1.AgentSettings) (apiv1.AgentSettings, string, error)) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		w, err := load(&tx.ReadTx)
		if err != nil {
			return err
		}
		cur, exists := w.recs[id]
		if !exists {
			// A stored but unreadable record still blocks a blind create.
			if _, gerr := tx.Get(apiv1.ResourceAgentSettings, id); gerr == nil {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "stored agent settings for %s are unreadable", id)
			}
			cur = blank()
		}
		if exists || expected != 0 {
			if err := apiv1.CheckRevision(apiv1.ResourceAgentSettings, id, expected, cur.Revision); err != nil {
				return err
			}
		}
		hist, err := readHistory(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		n, summary, err := next(w, cur, hist)
		if err != nil {
			return err
		}
		n.Imported = cur.Imported
		return s.writeRec(tx, actor, actor.ID, id, exists, cur, hist, n, summary)
	})
	if apiv1.CodeOf(err) == apiv1.CodeAlreadyExists {
		return apiv1.Errorf(apiv1.CodeRevisionMismatch, "agent settings for %s changed: reload and retry", id)
	}
	if err != nil {
		return err
	}
	s.opts.Logger.Info("agent settings changed", "id", id, "actor", actor.ID)
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	return nil
}

// storedRec is the stored record: the current settings plus their earlier
// versions (newest first, at most apiv1.MaxVersionHistory). Read and
// decode take apiv1.AgentSettings only and ignore the history.
type storedRec struct {
	apiv1.AgentSettings
	History []apiv1.AgentSettings `json:"history,omitempty"`
}

// ReadHistory returns the earlier versions of group or node id's record
// (or NodeDefaultsID's), newest first: the nameserver removal guard
// (dnshost.Options.AgentSettingsHistory) resolves rollbacks with it.
func ReadHistory(r *store.ReadTx, id string) ([]apiv1.AgentSettings, error) {
	return readHistory(r, id)
}

// readHistory returns id's earlier versions (none while never written).
func readHistory(r *store.ReadTx, id string) ([]apiv1.AgentSettings, error) {
	res, err := r.Get(apiv1.ResourceAgentSettings, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec storedRec
	if err := json.Unmarshal(res.Data, &rec); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "decode agent settings")
	}
	return rec.History, nil
}

// writeRec stores next as id's record; cur (when it exists) joins hist.
func (s *Service) writeRec(tx *store.Tx, actor apiv1.Actor, updatedBy, id string, exists bool, cur apiv1.AgentSettings,
	hist []apiv1.AgentSettings, next apiv1.AgentSettings, summary string) error {
	now := s.now().UTC().Truncate(time.Second)
	next.Schema, next.UpdatedAt, next.UpdatedBy, next.Revision = apiv1.SchemaAgentSettings, &now, updatedBy, cur.Revision+1
	rec := storedRec{AgentSettings: next, History: hist}
	if exists {
		rec.History = apiv1.PushVersion(cur, hist)
	}
	data, _ := json.Marshal(rec)
	ch := store.Change{Actor: actor, Summary: summary}
	var err error
	if exists {
		_, err = tx.Update(apiv1.ResourceAgentSettings, id, cur.Revision, data, ch)
	} else {
		_, err = tx.Create(apiv1.ResourceAgentSettings, id, data, ch)
	}
	return err
}

// History returns the earlier versions of group or node id's record (or
// NodeDefaultsID's), newest first.
func (s *Service) History(ctx context.Context, id string, group bool) (apiv1.AgentSettingsHistory, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.AgentSettingsHistory{}, err
	}
	out := apiv1.AgentSettingsHistory{Schema: apiv1.SchemaAgentSettingsHistory, ID: id}
	err = st.View(ctx, func(r *store.ReadTx) error {
		w, err := load(r)
		if err != nil {
			return err
		}
		switch {
		case id == apiv1.NodeDefaultsID:
		case group:
			_, err = w.group(id)
		default:
			_, err = w.node(id)
		}
		if err != nil {
			return err
		}
		out.Revision = w.record(id).Revision
		out.Versions, err = readHistory(r, id)
		return err
	})
	if out.Versions == nil {
		out.Versions = []apiv1.AgentSettings{}
	}
	return out, err
}
