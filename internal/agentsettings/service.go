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

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/control"
	"meridian/internal/store"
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
}

func load(r *store.ReadTx) (world, error) {
	w := world{byID: map[string]apiv1.NodeIdentity{}, groups: map[string]apiv1.Group{}}
	var err error
	if w.recs, err = Read(r); err != nil {
		return w, err
	}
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
	var override *apiv1.AgentSettings
	if rec, ok := w.recs[n.ID]; ok {
		override = &rec
	}
	refs := w.refs(n)
	eff, src, gid := apiv1.ResolveNodeAgent(override, refs)
	return eff, src, gid, refs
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
		if strings.HasPrefix(id, apiv1.PrefixGroup) {
			out.Groups = append(out.Groups, rec)
		} else {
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
	eff, src, gid, refs := w.resolve(n)
	out := apiv1.NodeAgentSettings{Schema: apiv1.SchemaNodeAgentSettings, NodeID: id, Override: w.record(id), Groups: refs,
		DefaultsGroup: gid, Effective: eff, Sources: src, HeartbeatLimit: s.heartbeat()}
	out.State, out.Error = s.state(n, eff)
	return out, nil
}

// state judges whether node n runs with eff.
func (s *Service) state(n apiv1.NodeIdentity, eff apiv1.AgentEffective) (apiv1.AgentApplyState, string) {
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
	case a.AppliedKnown && a.Applied == eff && a.Desired == eff:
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

// check validates next for t under w: errors, warnings, and the nodes
// whose resolved values change.
func (s *Service) check(w world, t target, next apiv1.AgentSettings) (apiv1.AgentSettingsValidation, error) {
	var n apiv1.NodeIdentity
	if t.group {
		if _, err := w.group(t.id); err != nil {
			return apiv1.AgentSettingsValidation{}, err
		}
	} else {
		var err error
		if n, err = w.node(t.id); err != nil {
			return apiv1.AgentSettingsValidation{}, err
		}
	}
	cur := w.record(t.id)
	errs := next.Problems()
	if t.group && next.DefaultsGroupID != "" {
		errs = append(errs, apiv1.TransportProblem{Field: "defaults_group_id", Message: "applies to servers only"})
	}
	if !t.group && next.DefaultsGroupID != "" && !memberOf(n, next.DefaultsGroupID) {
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
	// Affected: nodes whose resolution changes.
	after := world{nodes: w.nodes, byID: w.byID, groups: w.groups, recs: make(map[string]apiv1.AgentSettings, len(w.recs)+1)}
	for k, r := range w.recs {
		after.recs[k] = r
	}
	after.recs[t.id] = next
	for _, m := range w.nodes {
		if !live(m) || (t.group && !memberOf(m, t.id)) || (!t.group && m.ID != t.id) {
			continue
		}
		a, _, _, _ := w.resolve(m)
		b, _, _, _ := after.resolve(m)
		if a != b {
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
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		w, err := load(&tx.ReadTx)
		if err != nil {
			return err
		}
		v, err := s.check(w, target{id, group}, next)
		if err != nil {
			return err
		}
		if !v.Valid {
			e := v.Errors[0]
			return apiv1.NewError(apiv1.CodeInvalidArgument, e.Field+" "+e.Message).WithField(e.Field)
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
		if cur.SameValues(&next) {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "the settings already have these values")
		}
		now := s.now().UTC().Truncate(time.Second)
		next.Schema, next.UpdatedAt, next.UpdatedBy, next.Revision = apiv1.SchemaAgentSettings, &now, actor.ID, 0
		data, _ := json.Marshal(next)
		ch := store.Change{Actor: actor, Summary: apiv1.AgentSummary(v.Changes)}
		if exists {
			_, err = tx.Update(apiv1.ResourceAgentSettings, id, cur.Revision, data, ch)
		} else {
			_, err = tx.Create(apiv1.ResourceAgentSettings, id, data, ch)
		}
		return err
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
