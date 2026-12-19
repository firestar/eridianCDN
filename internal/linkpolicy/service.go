// Package linkpolicy manages link policies (card 42c): operator settings
// for the replication link between two nodes, one resource per node pair
// (resource "link_policy", ID lnk_...). The control stream delivers each
// policy to both of its nodes (control.Options.LinkPolicies = Read), whose
// replicators enforce it when pulling from the peer (internal/transfer):
// disabled links are neither polled nor used as sources, the receive cap
// limits bytes from the peer and max_attempts bounds per-chunk attempts
// against it. slow_ms thresholds go to the telemetry collector
// (Options.Thresholds), which judges link health with them.
package linkpolicy

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/store"
)

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Changed is called after every committed write so snapshots are
	// rebuilt at once (control.Service.Notify).
	Changed func()
	// Thresholds receives every directional link's slow threshold after
	// each write and at start (telemetry.Service.SetSlowThresholds).
	Thresholds func(map[[2]string]time.Duration)
	Now        func() time.Time
}

// Service is the controller side of link policies ("controller.link_policy").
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

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.link_policy" }

// Run pushes the stored thresholds once the store is open, then waits.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	if err := s.push(ctx); err != nil {
		s.opts.Logger.Warn("cannot load link policy thresholds", "err", err)
	}
	<-ctx.Done()
	return nil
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

func decode(res store.Resource) (apiv1.LinkPolicy, error) {
	var p apiv1.LinkPolicy
	if err := json.Unmarshal(res.Data, &p); err != nil {
		return p, apiv1.Wrap(apiv1.CodeInternal, err, "decode link policy")
	}
	p.Schema, p.ID, p.Revision = apiv1.SchemaLinkPolicy, res.ID, res.Revision
	p.CreatedAt, p.UpdatedAt = res.CreatedAt.UTC(), res.UpdatedAt.UTC()
	return p, nil
}

// Read returns every valid stored policy in ID order (control.Options.
// LinkPolicies). Invalid records are skipped so one bad record never
// blocks snapshots.
func Read(r *store.ReadTx) ([]apiv1.LinkPolicy, error) {
	var out []apiv1.LinkPolicy
	after := ""
	for {
		page, err := r.List(apiv1.ResourceLinkPolicy, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, res := range page {
			if p, err := decode(res); err == nil && p.Validate() == nil {
				out = append(out, p)
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// Thresholds maps every directional link with a slow_ms to its threshold.
func Thresholds(ps []apiv1.LinkPolicy) map[[2]string]time.Duration {
	out := map[[2]string]time.Duration{}
	for _, p := range ps {
		if p.SlowMs > 0 {
			d := time.Duration(p.SlowMs) * time.Millisecond
			out[[2]string{p.FromNodeID, p.ToNodeID}] = d
			out[[2]string{p.ToNodeID, p.FromNodeID}] = d
		}
	}
	return out
}

func (s *Service) push(ctx context.Context) error {
	if s.opts.Thresholds == nil {
		return nil
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	var ps []apiv1.LinkPolicy
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		ps, err = Read(r)
		return err
	}); err != nil {
		return err
	}
	s.opts.Thresholds(Thresholds(ps))
	return nil
}

// Query filters List: Node matches either end; Node and Peer together
// select the one policy joining them.
type Query struct {
	Node, Peer string
}

// List returns policies matching q in ID order, after the cursor.
func (s *Service) List(ctx context.Context, q Query, after string, limit int) (apiv1.LinkPolicyPage, error) {
	for f, v := range map[string]string{"node": q.Node, "peer": q.Peer} {
		if v != "" {
			if err := apiv1.ValidateID(v, apiv1.PrefixNode); err != nil {
				return apiv1.LinkPolicyPage{}, err.(*apiv1.Error).WithField(f)
			}
		}
	}
	if q.Peer != "" && q.Node == "" {
		return apiv1.LinkPolicyPage{}, apiv1.NewError(apiv1.CodeInvalidArgument, "peer needs node").WithField("peer")
	}
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	st, err := s.store()
	if err != nil {
		return apiv1.LinkPolicyPage{}, err
	}
	var all []apiv1.LinkPolicy
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		all, err = Read(r)
		return err
	}); err != nil {
		return apiv1.LinkPolicyPage{}, err
	}
	page := apiv1.LinkPolicyPage{Schema: apiv1.SchemaLinkPolicyPage, Items: []apiv1.LinkPolicy{}}
	for _, p := range all {
		if p.ID <= after {
			continue
		}
		if q.Node != "" && p.FromNodeID != q.Node && p.ToNodeID != q.Node {
			continue
		}
		if q.Peer != "" && !p.Joins(q.Node, q.Peer) {
			continue
		}
		if len(page.Items) == limit {
			page.NextCursor = page.Items[limit-1].ID
			break
		}
		page.Items = append(page.Items, p)
	}
	return page, nil
}

// Get returns one policy.
func (s *Service) Get(ctx context.Context, id string) (apiv1.LinkPolicy, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixLinkPolicy); err != nil {
		return apiv1.LinkPolicy{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.LinkPolicy{}, err
	}
	res, err := st.Get(ctx, apiv1.ResourceLinkPolicy, id)
	if err != nil {
		return apiv1.LinkPolicy{}, err
	}
	return decode(res)
}

// checkNode refuses unknown and decommissioned nodes.
func checkNode(r *store.ReadTx, id, field string) error {
	res, err := r.Get(apiv1.ResourceNode, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "node %s does not exist", id).WithField(field)
	}
	if err != nil {
		return err
	}
	var n apiv1.NodeIdentity
	if err := json.Unmarshal(res.Data, &n); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
	}
	if n.Membership == apiv1.MembershipDecommissioned {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s is decommissioned", id).WithField(field)
	}
	return nil
}

func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

func (s *Service) changed(ctx context.Context) {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	if err := s.push(ctx); err != nil {
		s.opts.Logger.Warn("cannot refresh link policy thresholds", "err", err)
	}
}

// Create stores a new policy. A pair that already has one (in either
// order) is already_exists with the existing policy's ID in details.
func (s *Service) Create(ctx context.Context, actor apiv1.Actor, req apiv1.LinkPolicyRequest) (apiv1.LinkPolicy, error) {
	if err := req.Validate(); err != nil {
		return apiv1.LinkPolicy{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.LinkPolicy{}, err
	}
	id := apiv1.NewID(apiv1.PrefixLinkPolicy)
	err = st.Update(ctx, func(tx *store.Tx) error {
		for f, n := range map[string]string{"from_node_id": req.FromNodeID, "to_node_id": req.ToNodeID} {
			if err := checkNode(&tx.ReadTx, n, f); err != nil {
				return err
			}
		}
		all, err := Read(&tx.ReadTx)
		if err != nil {
			return err
		}
		if len(all) >= apiv1.MaxLinkPolicies {
			return apiv1.Errorf(apiv1.CodeResourceExhausted, "at most %d link policies", apiv1.MaxLinkPolicies)
		}
		for _, p := range all {
			if p.Joins(req.FromNodeID, req.ToNodeID) {
				return apiv1.Errorf(apiv1.CodeAlreadyExists, "link %s already has policy %s", req.FromNodeID+" <-> "+req.ToNodeID, p.ID).
					WithDetail("resource_id", p.ID)
			}
		}
		data, _ := json.Marshal(stored(req.LinkPolicySpec, actor))
		_, err = tx.Create(apiv1.ResourceLinkPolicy, id, data, store.Change{Actor: actor, Summary: req.Summary()})
		return err
	})
	if err != nil {
		return apiv1.LinkPolicy{}, err
	}
	s.opts.Logger.Info("link policy created", "id", id, "from", req.FromNodeID, "to", req.ToNodeID, "actor", actor.ID)
	s.changed(ctx)
	return s.Get(ctx, id)
}

// stored is the resource document (schema, ID, revision and times come
// from the store).
func stored(spec apiv1.LinkPolicySpec, actor apiv1.Actor) apiv1.LinkPolicy {
	return apiv1.LinkPolicy{Schema: apiv1.SchemaLinkPolicy, LinkPolicySpec: spec, UpdatedBy: actor.ID}
}

// Put replaces policy id at revision expected (If-Match, required). The
// request must join the same two nodes; their order may change.
func (s *Service) Put(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.LinkPolicyRequest) (apiv1.LinkPolicy, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixLinkPolicy); err != nil {
		return apiv1.LinkPolicy{}, err.(*apiv1.Error).WithField("id")
	}
	if err := req.Validate(); err != nil {
		return apiv1.LinkPolicy{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.LinkPolicy{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceLinkPolicy, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceLinkPolicy, id, expected, res.Revision); err != nil {
			return err
		}
		cur, err := decode(res)
		if err != nil {
			return err
		}
		if !cur.Joins(req.FromNodeID, req.ToNodeID) {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "a policy keeps its two nodes: remove it and add a new one").WithField("to_node_id")
		}
		if cur.LinkPolicySpec == req.LinkPolicySpec {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "the policy already has these values")
		}
		data, _ := json.Marshal(stored(req.LinkPolicySpec, actor))
		_, err = tx.Update(apiv1.ResourceLinkPolicy, id, expected, data, store.Change{Actor: actor, Summary: req.Summary()})
		return err
	})
	if err != nil {
		return apiv1.LinkPolicy{}, err
	}
	s.opts.Logger.Info("link policy changed", "id", id, "actor", actor.ID)
	s.changed(ctx)
	return s.Get(ctx, id)
}

// Delete removes policy id at revision expected (If-Match, required):
// both nodes return to their defaults over the link.
func (s *Service) Delete(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	if err := apiv1.ValidateID(id, apiv1.PrefixLinkPolicy); err != nil {
		return err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceLinkPolicy, id)
		if err != nil {
			return err
		}
		cur, err := decode(res)
		if err != nil {
			return err
		}
		_, err = tx.Delete(apiv1.ResourceLinkPolicy, id, expected, store.Change{Actor: actor,
			Summary: "removed " + cur.FromNodeID + " <-> " + cur.ToNodeID})
		return err
	})
	if err != nil {
		return err
	}
	s.opts.Logger.Info("link policy removed", "id", id, "actor", actor.ID)
	s.changed(ctx)
	return nil
}
