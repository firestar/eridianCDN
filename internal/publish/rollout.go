package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Staged rollouts (card 28). The service resource always holds the newest
// spec; while its rollout is running or paused, nodes whose stage is not
// released yet keep receiving the previous spec (Rollouts.Effective, used
// by control.build and routing.Build). Progress comes from the control
// stream's per-node acknowledgments (Acks).

// NodeAck is one node's view of one service on the control stream.
type NodeAck struct {
	// Desired is the service revision in the node's desired snapshot (0:
	// not delivered); Applied the one in the snapshot it acknowledged,
	// valid when AppliedKnown.
	Desired      uint64
	Applied      uint64
	AppliedKnown bool
	Conn         apiv1.Connectivity
	// ApplyError is the node's last snapshot rejection ("" none).
	ApplyError string
	// InSync: the node applied its whole desired snapshot.
	InSync bool
	// Since is when the desired snapshot was built.
	Since time.Time
}

// Acks is the control stream as rollouts see it (control.Service).
type Acks interface {
	// ServiceAcks returns every node's NodeAck for service id and the
	// event-log position the desired snapshots were built from.
	ServiceAcks(id string) (uint64, map[string]NodeAck)
	// Redeliver re-sends the nodes' snapshots under a new revision.
	Redeliver(ctx context.Context, ids []string) ([]string, error)
	// Drifted lists connected nodes without an apply error that have not
	// applied their desired snapshot for longer than grace.
	Drifted(grace time.Duration) []string
}

// activeRollout is the delivery view of one running or paused rollout.
type activeRollout struct {
	to       uint64
	previous *apiv1.Service
	released map[string]bool
}

// Rollouts are the active rollouts by service ID (ReadRollouts).
type Rollouts map[string]*activeRollout

// ReadRollouts reads the active rollouts inside the snapshot transaction.
// Invalid records are skipped so one cannot block every snapshot.
func ReadRollouts(r *store.ReadTx) (Rollouts, error) {
	out := Rollouts{}
	err := listAll(r, apiv1.ResourceServiceRollout, func(res store.Resource) (bool, error) {
		ro, err := decodeRollout(res)
		if err != nil || !ro.State.Active() || ro.Validate() != nil {
			return true, nil
		}
		a := &activeRollout{to: ro.ToRevision, previous: ro.Previous, released: map[string]bool{}}
		for _, n := range ro.Nodes {
			if n.Stage <= ro.Stage {
				a.released[n.NodeID] = true
			}
		}
		out[ro.ServiceID] = a
		return true, nil
	})
	return out, err
}

// Effective returns the spec of sv node nodeID receives (ok false: none,
// a new service the node is not released for). Nodes outside the rollout
// plan count as not released until it finishes.
func (ro Rollouts) Effective(sv apiv1.Service, nodeID string) (apiv1.Service, bool) {
	a := ro[sv.ID]
	if a == nil || a.to != sv.Revision || a.released[nodeID] {
		return sv, true
	}
	if a.previous == nil {
		return apiv1.Service{}, false
	}
	return *a.previous, true
}

// NodeServicesWith is NodeServices with each service's spec for n taken
// from ro (card 28), without the services pol keeps from n (contract v47;
// nil: none).
func NodeServicesWith(services []apiv1.Service, n apiv1.NodeIdentity, shares []apiv1.NodeShare, ro Rollouts, pol *EdgePolicy) []apiv1.NodeService {
	if n.Membership != apiv1.MembershipApproved || !slices.Contains(n.Roles, apiv1.RoleEdge) {
		return nil
	}
	var out []apiv1.NodeService
	for _, s := range services {
		es, ok := ro.Effective(s, n.ID)
		if !ok {
			continue
		}
		member := slices.ContainsFunc(shares, func(sh apiv1.NodeShare) bool { return sh.ShareID == es.Origin.ShareID })
		if Delivers(es, n, member) && pol.Supports(&es, n.ID) {
			out = append(out, pol.deliver(es))
		}
	}
	return out
}

func decodeRollout(res store.Resource) (apiv1.ServiceRollout, error) {
	var ro apiv1.ServiceRollout
	if err := json.Unmarshal(res.Data, &ro); err != nil {
		return ro, apiv1.Wrap(apiv1.CodeInternal, err, "decode rollout")
	}
	ro.Revision = res.Revision
	return ro, nil
}

// loadRollout returns service id's latest rollout (ok false: none).
func loadRollout(r *store.ReadTx, id string) (apiv1.ServiceRollout, bool, error) {
	res, err := r.Get(apiv1.ResourceServiceRollout, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.ServiceRollout{}, false, nil
	}
	if err != nil {
		return apiv1.ServiceRollout{}, false, err
	}
	ro, err := decodeRollout(res)
	return ro, err == nil, err
}

// RolloutIDs returns the ID of the latest rollout of each of svcs that has
// one, by service ID (never nil; a service without a rollout is absent).
func (s *Service) RolloutIDs(ctx context.Context, svcs []apiv1.Service) (map[string]string, error) {
	out := map[string]string{}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		for _, sv := range svcs {
			ro, ok, err := loadRollout(r, sv.ID)
			if err != nil {
				return err
			}
			if ok {
				out[sv.ID] = ro.ID
			}
		}
		return nil
	})
	return out, err
}

// checkNoActiveRollout refuses direct writes while service id is split
// between specs.
func checkNoActiveRollout(r *store.ReadTx, id string) error {
	ro, ok, err := loadRollout(r, id)
	if err != nil || !ok || !ro.State.Active() {
		return err
	}
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, "service %s has rollout %s %s; advance it to completion or roll it back first", id, ro.ID, ro.State).
		WithDetail("rollout_id", ro.ID)
}

// readNodes lists every node identity.
func readNodes(r *store.ReadTx) ([]apiv1.NodeIdentity, error) {
	var nodes []apiv1.NodeIdentity
	err := listAll(r, apiv1.ResourceNode, func(res store.Resource) (bool, error) {
		var n apiv1.NodeIdentity
		if err := json.Unmarshal(res.Data, &n); err != nil {
			return false, apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
		}
		n.Revision = res.Revision
		nodes = append(nodes, n)
		return true, nil
	})
	return nodes, err
}

// selectedMembers returns the memberships of sv's origin share held by the
// nodes sv selects (nil for proxy services).
func selectedMembers(r *store.ReadTx, sv apiv1.Service, nodes []apiv1.NodeIdentity) (map[string]apiv1.ShareMember, error) {
	out := map[string]apiv1.ShareMember{}
	if sv.Origin.IsProxy() || sv.Origin.ShareID == "" {
		return out, nil
	}
	for _, n := range nodes {
		if sel, _ := Selects(sv.Targets, n); !sel {
			continue
		}
		res, err := r.Get(apiv1.ResourceShareMember, apiv1.ShareMemberID(n.ID, sv.Origin.ShareID))
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		var m apiv1.ShareMember
		if err := json.Unmarshal(res.Data, &m); err != nil {
			return nil, apiv1.Wrap(apiv1.CodeInternal, err, "decode share member")
		}
		out[n.ID] = m
	}
	return out, nil
}

// planNodes lists the nodes a change from prev (nil: new service) to next
// touches — every node either spec delivers to — with their stages:
// stage node IDs first (in stage order), then by node ID; a node at
// position p is in the first stage whose cumulative percentage covers p.
func planNodes(nodes []apiv1.NodeIdentity, prevMembers, nextMembers map[string]apiv1.ShareMember, prev *apiv1.Service, next apiv1.Service, st apiv1.RolloutStrategy) []apiv1.RolloutNode {
	affected := map[string]bool{}
	for _, n := range nodes {
		_, pm := prevMembers[n.ID]
		_, nm := nextMembers[n.ID]
		if (prev != nil && Delivers(*prev, n, pm)) || Delivers(next, n, nm) {
			affected[n.ID] = true
		}
	}
	explicit := map[string]int{}
	var order []string
	for i, stg := range st.Stages {
		for _, id := range stg.NodeIDs {
			if affected[id] {
				if _, dup := explicit[id]; !dup {
					explicit[id] = i
					order = append(order, id)
				}
			}
		}
	}
	var rest []string
	for id := range affected {
		if _, ok := explicit[id]; !ok {
			rest = append(rest, id)
		}
	}
	slices.Sort(rest)
	order = append(order, rest...)
	total := len(order)
	out := make([]apiv1.RolloutNode, 0, total)
	for p, id := range order {
		stage := len(st.Stages) - 1
		for i, stg := range st.Stages {
			if p < (stg.Percent*total+99)/100 {
				stage = i
				break
			}
		}
		if e, ok := explicit[id]; ok && e < stage {
			stage = e
		}
		out = append(out, apiv1.RolloutNode{NodeID: id, Stage: stage})
	}
	return out
}

// verdict is a rollout's evaluation: whether every released node is
// accounted for, and the failures that count against max_failed_nodes.
type verdict struct {
	complete bool
	failures []string // "node: reason"
}

// evaluate fills ro's node statuses and progress from the control
// stream's acknowledgments. fresh: the desired snapshots were built after
// ro's last write (otherwise nothing counts as applied yet). unsupported
// says whether a node does not get the service because it lacks a
// protecting feature (contract v47); it is asked only for nodes that
// receive nothing.
func evaluate(ro *apiv1.ServiceRollout, nodes map[string]apiv1.NodeIdentity, acks map[string]NodeAck, fresh bool, now time.Time, unsupported func(nodeID string) bool) verdict {
	v := verdict{complete: true}
	ro.Progress = apiv1.RolloutProgress{}
	target := ro.Target()
	timeout := time.Duration(ro.Strategy.StageTimeoutSeconds) * time.Second
	timedOut := ro.State.Active() && timeout > 0 && now.Sub(ro.StageStartedAt) > timeout
	for i := range ro.Nodes {
		rn := &ro.Nodes[i]
		rn.Error, rn.AppliedRevision, rn.ExpectedRevision = "", 0, target
		a, has := acks[rn.NodeID]
		if has && a.AppliedKnown {
			rn.AppliedRevision = a.Applied
		}
		n, ok := nodes[rn.NodeID]
		switch {
		case !ok || n.Membership != apiv1.MembershipApproved || !slices.Contains(n.Roles, apiv1.RoleEdge):
			rn.Status = apiv1.NodeSkipped
		case !ro.Released(rn.Stage):
			rn.Status, rn.ExpectedRevision = apiv1.NodePending, ro.FromRevision
		default:
			if fresh && has {
				rn.ExpectedRevision = a.Desired
			}
			applied := fresh && has && a.AppliedKnown && a.Applied == a.Desired && (a.Desired == target || a.Desired == 0)
			switch {
			case applied && a.Desired == 0 && target != 0 && unsupported(rn.NodeID):
				rn.Status = apiv1.NodeUnsupported
			case applied:
				rn.Status = apiv1.NodeApplied
			case !has || a.Conn != apiv1.ConnOnline:
				rn.Status = apiv1.NodeDisconnected
				if ro.Strategy.Disconnected == apiv1.DisconnectedWait {
					if timedOut {
						rn.Error = fmt.Sprintf("not applied within %ds while disconnected", ro.Strategy.StageTimeoutSeconds)
						v.failures = append(v.failures, rn.NodeID+": "+rn.Error)
					} else {
						v.complete = false
					}
				}
			case a.ApplyError != "":
				rn.Status, rn.Error = apiv1.NodeFailed, a.ApplyError
				v.failures = append(v.failures, rn.NodeID+": "+rn.Error)
			case timedOut:
				rn.Status, rn.Error = apiv1.NodeFailed, fmt.Sprintf("not applied within %ds", ro.Strategy.StageTimeoutSeconds)
				v.failures = append(v.failures, rn.NodeID+": "+rn.Error)
			default:
				rn.Status = apiv1.NodeApplying
				v.complete = false
			}
		}
		switch rn.Status {
		case apiv1.NodePending:
			ro.Progress.Pending++
		case apiv1.NodeApplying:
			ro.Progress.Applying++
		case apiv1.NodeApplied:
			ro.Progress.Applied++
		case apiv1.NodeFailed:
			ro.Progress.Failed++
		case apiv1.NodeDisconnected:
			ro.Progress.Disconnected++
		case apiv1.NodeSkipped:
			ro.Progress.Skipped++
		case apiv1.NodeUnsupported:
			ro.Progress.Unsupported++
		}
	}
	return v
}

// seqTracker remembers the event-log position at which each delivery
// state of a rollout (released stage and target revision) was first seen,
// so acknowledgments count only once snapshots were built from it. The
// rollout's own bookkeeping writes (messages, stage_complete_at) do not
// change delivery and do not reset it.
type seqTracker struct {
	mu   sync.Mutex
	seen map[string]uint64
}

func (t *seqTracker) at(ro apiv1.ServiceRollout, seq uint64) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seen == nil {
		t.seen = map[string]uint64{}
	}
	stage := ro.Stage
	if !ro.State.Active() {
		stage = len(ro.Strategy.Stages) - 1 // every planned node released
	}
	k := fmt.Sprintf("%s/%d/%d", ro.ID, stage, ro.Target())
	if v, ok := t.seen[k]; ok {
		return v
	}
	if len(t.seen) > 4096 {
		clear(t.seen)
	}
	t.seen[k] = seq
	return seq
}

// observe evaluates ro with the live acknowledgments.
func (s *Service) observe(r *store.ReadTx, ro *apiv1.ServiceRollout, nodes map[string]apiv1.NodeIdentity) (verdict, error) {
	seq, err := r.LastSeq()
	if err != nil {
		return verdict{}, err
	}
	var (
		acks  map[string]NodeAck
		built uint64
	)
	if s.opts.Acks != nil {
		built, acks = s.opts.Acks.ServiceAcks(ro.ServiceID)
	}
	fresh := s.opts.Acks != nil && built >= s.seqs.at(*ro, seq)
	var (
		pol  *EdgePolicy
		sv   *apiv1.Service
		perr error
	)
	v := evaluate(ro, nodes, acks, fresh, s.now(), func(nodeID string) bool {
		if s.opts.EdgeReports == nil {
			return false
		}
		if pol == nil && perr == nil {
			if sv, perr = loadServiceOpt(r, ro.ServiceID); perr == nil {
				pol, _, perr = s.edgePolicy(r, nil)
			}
		}
		return perr == nil && sv != nil && !pol.Supports(sv, nodeID)
	})
	return v, perr
}

func nodeMap(nodes []apiv1.NodeIdentity) map[string]apiv1.NodeIdentity {
	m := make(map[string]apiv1.NodeIdentity, len(nodes))
	for _, n := range nodes {
		m[n.ID] = n
	}
	return m
}

// GetRollout returns service id's latest rollout with live node statuses.
func (s *Service) GetRollout(ctx context.Context, id string) (ro apiv1.ServiceRollout, err error) {
	if err := validID(id, apiv1.PrefixService, "id"); err != nil {
		return ro, err
	}
	st, err := s.store()
	if err != nil {
		return ro, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		var ok bool
		if ro, ok, err = loadRollout(r, id); err != nil {
			return err
		}
		if !ok {
			return apiv1.Errorf(apiv1.CodeNotFound, "service %s has no rollout", id)
		}
		nodes, err := readNodes(r)
		if err != nil {
			return err
		}
		_, err = s.observe(r, &ro, nodeMap(nodes))
		return err
	})
	return ro, err
}

// stored strips the computed fields before ro is written.
func stored(ro apiv1.ServiceRollout) json.RawMessage {
	ro.Progress = apiv1.RolloutProgress{}
	nodes := make([]apiv1.RolloutNode, len(ro.Nodes))
	for i, n := range ro.Nodes {
		nodes[i] = apiv1.RolloutNode{NodeID: n.NodeID, Stage: n.Stage}
	}
	ro.Nodes = nodes
	return mustJSON(ro)
}

func rolloutEvent(ro apiv1.ServiceRollout, extra map[string]any) json.RawMessage {
	d := map[string]any{"service_id": ro.ServiceID, "rollout_id": ro.ID, "state": ro.State, "stage": ro.Stage,
		"stages": len(ro.Strategy.Stages), "from_revision": ro.FromRevision, "to_revision": ro.ToRevision}
	if ro.Message != "" {
		d["message"] = ro.Message
	}
	for k, v := range extra {
		d[k] = v
	}
	return mustJSON(d)
}

// RolloutAction is an operator request on a running rollout.
type RolloutAction string

const (
	ActionAdvance  RolloutAction = "advance"
	ActionPause    RolloutAction = "pause"
	ActionResume   RolloutAction = "resume"
	ActionRollback RolloutAction = "rollback"
)

// ActOnRollout applies action to service id's rollout at revision expected
// (0: any). Rollback restores the previous spec on every node at once (a
// new service is unpublished); it re-validates that spec first.
// Without AllowUnprotect a rollback that removes protection is refused.
func (s *Service) ActOnRollout(ctx context.Context, actor apiv1.Actor, id string, expected uint64, action RolloutAction, opts ...WriteOption) (apiv1.ServiceRollout, error) {
	if err := validID(id, apiv1.PrefixService, "id"); err != nil {
		return apiv1.ServiceRollout{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ServiceRollout{}, err
	}
	var ro apiv1.ServiceRollout
	err = st.Update(ctx, func(tx *store.Tx) error {
		var ok bool
		if ro, ok, err = loadRollout(&tx.ReadTx, id); err != nil {
			return err
		}
		if !ok {
			return apiv1.Errorf(apiv1.CodeNotFound, "service %s has no rollout", id)
		}
		if err := apiv1.CheckRevision(apiv1.ResourceServiceRollout, id, expected, ro.Revision); err != nil {
			return err
		}
		now := tx.Now()
		summary := "rollout " + string(action)
		switch action {
		case ActionAdvance:
			if !ro.State.Active() {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "rollout is %s", ro.State)
			}
			advance(&ro, now)
			ro.Message = fmt.Sprintf("advanced by %s", actor.ID)
		case ActionPause:
			if ro.State != apiv1.RolloutRunning {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "rollout is %s", ro.State)
			}
			ro.State, ro.Message = apiv1.RolloutPaused, fmt.Sprintf("paused by %s", actor.ID)
		case ActionResume:
			if ro.State != apiv1.RolloutPaused {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "rollout is %s", ro.State)
			}
			ro.State, ro.Message, ro.StageStartedAt, ro.StageCompleteAt = apiv1.RolloutRunning, "", now, nil
		case ActionRollback:
			if err := s.rollback(ctx, tx, actor, &ro, opts); err != nil {
				return err
			}
			if ro.RollbackRevision == 0 {
				// The new service was unpublished: its rollout goes with it.
				_, err := tx.Delete(apiv1.ResourceServiceRollout, id, ro.Revision, store.Change{Actor: actor,
					Summary: "rollout rolled back", EventData: rolloutEvent(ro, nil)})
				return err
			}
			summary = "rollout rolled back"
		default:
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q", action)
		}
		rev, err := tx.Update(apiv1.ResourceServiceRollout, id, ro.Revision, stored(ro), store.Change{Actor: actor,
			Summary: summary, EventData: rolloutEvent(ro, map[string]any{"action": action})})
		ro.Revision = rev.Number
		return err
	})
	if err != nil {
		return ro, err
	}
	s.changed()
	if action == ActionRollback && ro.RollbackRevision == 0 {
		return ro, nil
	}
	out, err := s.GetRollout(ctx, id)
	if err != nil {
		return ro, nil
	}
	return out, nil
}

// advance releases the next stage, or completes the rollout after the
// last.
func advance(ro *apiv1.ServiceRollout, now time.Time) {
	ro.State, ro.StageCompleteAt = apiv1.RolloutRunning, nil
	if ro.Stage >= len(ro.Strategy.Stages)-1 {
		ro.State, ro.FinishedAt = apiv1.RolloutCompleted, &now
		return
	}
	ro.Stage++
	ro.StageStartedAt = now
}

// rollback restores ro.Previous as a new service revision (or unpublishes
// a new service) inside tx.
func (s *Service) rollback(ctx context.Context, tx *store.Tx, actor apiv1.Actor, ro *apiv1.ServiceRollout, opts []WriteOption) error {
	switch ro.State {
	case apiv1.RolloutRunning, apiv1.RolloutPaused, apiv1.RolloutCompleted:
	default:
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "rollout is %s", ro.State)
	}
	cur, err := loadService(&tx.ReadTx, ro.ServiceID)
	if err != nil {
		return err
	}
	if cur.Revision != ro.ToRevision {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "service is at revision %d, not the rollout's %d", cur.Revision, ro.ToRevision)
	}
	now := tx.Now()
	ro.State, ro.FinishedAt, ro.StageCompleteAt = apiv1.RolloutRolledBack, &now, nil
	ro.Message = fmt.Sprintf("rolled back to revision %d by %s", ro.FromRevision, actor.ID)
	removed, err := s.checkUnprotect(ctx, &tx.ReadTx, &cur, ro.Previous, opts)
	if err != nil {
		return err
	}
	if err := appendUnprotected(tx, actor, &cur, removed, "rollback"); err != nil {
		return err
	}
	if ro.Previous == nil {
		if _, err := tx.Delete(apiv1.ResourceService, cur.ID, cur.Revision, store.Change{Actor: actor,
			Summary: "service unpublished (rollout rolled back)", EventData: eventData(cur)}); err != nil {
			return err
		}
		ro.RollbackRevision = 0
		return deleteServiceCache(tx, actor, cur.ID)
	}
	restored := *ro.Previous
	restored.Revision = cur.Revision + 1
	if err := restored.Validate(); err != nil {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "previous spec no longer valid: %s", err.(*apiv1.Error).Message)
	}
	for _, check := range []func(*store.ReadTx, *apiv1.Service) error{checkRefs, checkConflicts(ctx), s.checkOwner(ctx), s.checkEdgeRollback} {
		if err := check(&tx.ReadTx, &restored); err != nil {
			e, _ := err.(*apiv1.Error)
			if e == nil || e.Code == apiv1.CodeInternal || e.Code == apiv1.CodeUnavailable {
				return err
			}
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "cannot restore revision %d: %s", ro.FromRevision, e.Message).WithField(e.Field)
		}
	}
	if _, err := tx.Update(apiv1.ResourceService, cur.ID, cur.Revision, mustJSON(restored), store.Change{Actor: actor,
		Summary: fmt.Sprintf("service rolled back to revision %d", ro.FromRevision), EventData: changeEvent(&cur, restored)}); err != nil {
		return err
	}
	ro.RollbackRevision = restored.Revision
	return nil
}

// ---- runner ----

// Name implements lifecycle.Service: the rollout runner.
func (s *Service) Name() string { return "controller.rollouts" }

// Run advances, pauses and completes rollouts and reconciles drifted
// nodes every RolloutTick until ctx ends.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	t := time.NewTicker(s.opts.RolloutTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := s.StepRollouts(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("rollout step failed; retrying", "err", err)
			}
			s.reconcileDrift(ctx)
		}
	}
}

// StepRollouts evaluates every running rollout once: failures beyond
// max_failed_nodes pause it; a complete stage advances after the bake
// time (unless manual); the last complete stage completes it; a service
// changed outside the rollout supersedes it.
func (s *Service) StepRollouts(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	type change struct {
		ro      apiv1.ServiceRollout
		summary string
	}
	var changes []change
	err = st.View(ctx, func(r *store.ReadTx) error {
		var running []apiv1.ServiceRollout
		if err := listAll(r, apiv1.ResourceServiceRollout, func(res store.Resource) (bool, error) {
			ro, err := decodeRollout(res)
			if err == nil && ro.State == apiv1.RolloutRunning {
				running = append(running, ro)
			}
			return true, nil
		}); err != nil || len(running) == 0 {
			return err
		}
		nodes, err := readNodes(r)
		if err != nil {
			return err
		}
		nm := nodeMap(nodes)
		now := s.now()
		for _, ro := range running {
			sv, err := loadService(r, ro.ServiceID)
			if err != nil && apiv1.CodeOf(err) != apiv1.CodeNotFound {
				return err
			}
			if err != nil || sv.Revision != ro.ToRevision {
				ro.State, ro.FinishedAt = apiv1.RolloutSuperseded, &now
				ro.Message = "the service changed outside the rollout; every node gets its current spec"
				changes = append(changes, change{ro, "rollout superseded"})
				continue
			}
			v, err := s.observe(r, &ro, nm)
			if err != nil {
				return err
			}
			if len(v.failures) > ro.Strategy.MaxFailedNodes {
				shown := v.failures
				if len(shown) > 3 {
					shown = shown[:3]
				}
				ro.State = apiv1.RolloutPaused
				ro.Message = fmt.Sprintf("paused at stage %d: %d node(s) failed (max %d): %s", ro.Stage+1, len(v.failures),
					ro.Strategy.MaxFailedNodes, strings.Join(shown, "; "))
				changes = append(changes, change{ro, "rollout paused"})
				continue
			}
			if !v.complete {
				continue
			}
			changed := false
			if ro.StageCompleteAt == nil {
				ro.StageCompleteAt, changed = &now, true
				ro.Message = fmt.Sprintf("stage %d of %d complete", ro.Stage+1, len(ro.Strategy.Stages))
			}
			last := ro.Stage >= len(ro.Strategy.Stages)-1
			bake := time.Duration(ro.Strategy.BakeSeconds) * time.Second
			switch {
			case last:
				advance(&ro, now)
				ro.Message, changed = "every stage applied", true
			case !ro.Strategy.Manual && now.Sub(*ro.StageCompleteAt) >= bake:
				advance(&ro, now)
				ro.Message, changed = fmt.Sprintf("stage %d of %d released", ro.Stage+1, len(ro.Strategy.Stages)), true
			case ro.Strategy.Manual && changed:
				ro.Message += "; waiting for advance"
			}
			if changed {
				changes = append(changes, change{ro, "rollout " + string(ro.State)})
			}
		}
		return nil
	})
	if err != nil || len(changes) == 0 {
		return err
	}
	for _, c := range changes {
		err := st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Update(apiv1.ResourceServiceRollout, c.ro.ServiceID, c.ro.Revision, stored(c.ro), store.Change{
				Actor: rolloutActor, Summary: c.summary, EventData: rolloutEvent(c.ro, map[string]any{"applied": c.ro.Progress.Applied,
					"failed": c.ro.Progress.Failed, "disconnected": c.ro.Progress.Disconnected, "pending": c.ro.Progress.Pending})})
			return err
		})
		if apiv1.CodeOf(err) == apiv1.CodeRevisionMismatch {
			continue // an operator acted meanwhile; re-evaluated next tick
		}
		if err != nil {
			return err
		}
		s.log.Info("rollout "+string(c.ro.State), "service_id", c.ro.ServiceID, "rollout_id", c.ro.ID, "stage", c.ro.Stage+1, "message", c.ro.Message)
	}
	s.changed()
	return nil
}

// rolloutActor attributes runner transitions to the controller.
var rolloutActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "rollouts"}

// reconcileDrift re-sends snapshots to connected nodes that have not
// applied theirs within the drift grace, at most once per grace per node.
func (s *Service) reconcileDrift(ctx context.Context) {
	if s.opts.Acks == nil {
		return
	}
	grace := s.opts.DriftGrace
	ids := s.opts.Acks.Drifted(grace)
	if len(ids) == 0 {
		return
	}
	now := s.now()
	s.driftMu.Lock()
	var due []string
	for _, id := range ids {
		if t, ok := s.redelivered[id]; !ok || now.Sub(t) >= grace {
			s.redelivered[id] = now
			due = append(due, id)
		}
	}
	s.driftMu.Unlock()
	if len(due) == 0 {
		return
	}
	if _, err := s.opts.Acks.Redeliver(ctx, due); err != nil {
		s.log.Warn("could not re-send drifted snapshots", "nodes", len(due), "err", err)
		return
	}
	s.log.Warn("re-sent snapshots to drifted nodes", "nodes", due)
}
