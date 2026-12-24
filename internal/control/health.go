package control

import (
	"context"
	"encoding/json"
	apiv1 "eridian/api/v1"
	"eridian/internal/store"
	"slices"
	"time"
)

// persist writes the current rows of ids and evs in one transaction. It
// holds recMu so rows carry the latest published revision.
func (s *Service) persist(ctx context.Context, ids []string, evs []apiv1.Event) error {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	now := s.now()
	s.mu.Lock()
	rows := make([]rowValues, 0, len(ids))
	for _, id := range ids {
		if ns := s.nodes[id]; ns != nil {
			rows = append(rows, rowLocked(ns, now))
			ns.dirty = false
		}
	}
	s.mu.Unlock()
	return s.write(ctx, rows, evs)
}

func worstFailing(checks []apiv1.HealthCheck) []string {
	var out []string
	for _, c := range checks {
		if c.Status != apiv1.StatusOK {
			out = append(out, c.Name)
		}
	}
	return out
}

// observe records a heartbeat and returns the audit events its
// transitions produce. Callers hold s.mu.
func (s *Service) observeLocked(n apiv1.NodeIdentity, hb apiv1.Heartbeat, now time.Time) []apiv1.Event {
	ns := s.nodes[n.ID]
	if ns == nil {
		ns = &nodeState{id: n.ID, conn: apiv1.ConnUnknown, wake: make(chan struct{})}
		s.nodes[n.ID] = ns
	}
	actor := apiv1.Actor{Kind: apiv1.ActorNode, ID: n.ID}
	var evs []apiv1.Event
	if ns.bootID != "" && ns.bootID != hb.BootID {
		evs = append(evs, nodeEvent("node.agent_restarted", actor, n.ID, map[string]any{
			"previous_started_at": ns.startedAt, "started_at": hb.StartedAt.UTC(),
			"previous_version": ns.version, "version": hb.Version}))
	}
	if ns.conn != apiv1.ConnOnline {
		data := map[string]any{"previous": ns.conn, "applied_revision": hb.AppliedRevision, "version": hb.Version}
		if !ns.lastHB.IsZero() {
			data["last_heartbeat_at"] = ns.lastHB
		}
		evs = append(evs, nodeEvent("node.online", actor, n.ID, data))
	}
	if hb.Status != ns.status && (ns.status != "" || hb.Status != apiv1.StatusOK) {
		evs = append(evs, nodeEvent("node.status_changed", actor, n.ID, map[string]any{
			"from": ns.status, "to": hb.Status, "checks": worstFailing(hb.Checks)}))
	}
	if hb.ApplyError != "" && hb.ApplyError != ns.applyErr {
		evs = append(evs, nodeEvent("node.snapshot_rejected", actor, n.ID, map[string]any{
			"revision": ns.desired, "applied_revision": hb.AppliedRevision, "error": hb.ApplyError}))
	}
	switch {
	case n.Delivery != apiv1.DeliveryDraining:
		ns.drained = false
	case hb.InFlight == 0 && !ns.drained && ns.snap != nil && ns.snap.Node.Delivery == apiv1.DeliveryDraining && hb.AppliedRevision == ns.desired:
		// Only a node that has applied the drain can have finished it.
		ns.drained = true
		evs = append(evs, nodeEvent("node.drained", actor, n.ID, nil))
	}
	evs = append(evs, shareTransitions(ns.shares, hb.Shares, actor, n.ID)...)
	ns.applied, ns.applyErr = hb.AppliedRevision, hb.ApplyError
	ns.noteAck(hb.AppliedRevision)
	ns.bootID, ns.startedAt, ns.version = hb.BootID, hb.StartedAt.UTC(), hb.Version
	ns.status, ns.checks, ns.inFlight = hb.Status, hb.Checks, hb.InFlight
	ns.lastHB, ns.conn, ns.dirty = now, apiv1.ConnOnline, true
	if t := hb.Telemetry; t != nil && t.Host != nil {
		if t.Host.CPURatio != nil {
			v := *t.Host.CPURatio
			ns.cpu = &v
		}
		if t.Host.MemRatio != nil {
			v := *t.Host.MemRatio
			ns.mem = &v
		}
	}
	// Peer delivery mode (card 40 follow-up): nodes not heard from yet are
	// built as peer-set nodes; a different mode needs a rebuild
	// (reconcileIfChanged picks it up).
	pm := hb.HasCapability(apiv1.CapabilityPeerSets)
	if built := !ns.modeKnown || ns.peerMode; built != pm && ns.snap != nil {
		s.modeDirty.Store(true)
	}
	ns.peerMode, ns.modeKnown = pm, true
	ns.nodeActions = hb.HasCapability(apiv1.CapabilityNodeActions)
	ns.listenProbe = hb.HasCapability(apiv1.CapabilityListenProbe)
	ns.shareFiles = hb.HasCapability(apiv1.CapabilityShareFiles)
	ns.shareReads = hb.HasCapability(apiv1.CapabilityShareFileRead)
	s.observeEdgeLocked(ns, &hb)
	s.observeNameserverLocked(ns, &hb) // contract v48 (dns.go)
	if slices.Contains(hb.Roles, apiv1.RoleLookup) {
		ns.lookup = &apiv1.LookupReport{} // one before v47 has no features
		if hb.Lookup != nil {
			ns.lookup = hb.Lookup
		}
	}
	ns.shares = make(map[string]apiv1.ShareReport, len(hb.Shares))
	for _, r := range hb.Shares {
		ns.shares[r.ShareID] = r
	}
	return evs
}

// shareTransitions audits membership states a node reports as
// share_member.state_changed: every state change, and every new or changed
// rejected/unavailable report. The first report of an accepted folder is
// not an event.
func shareTransitions(prev map[string]apiv1.ShareReport, next []apiv1.ShareReport, actor apiv1.Actor, nodeID string) []apiv1.Event {
	var evs []apiv1.Event
	for _, r := range next {
		old, had := prev[r.ShareID]
		bad := r.State == apiv1.MemberRejected || r.State == apiv1.MemberUnavailable
		switch {
		case !had && !bad:
			continue
		case had && old.State == r.State && (!bad || old.Message == r.Message):
			continue
		}
		from := apiv1.MemberPending
		if had {
			from = old.State
		}
		data, _ := json.Marshal(map[string]any{"share_id": r.ShareID, "node_id": nodeID, "from": from, "to": r.State,
			"message": r.Message, "member_revision": r.MemberRevision})
		evs = append(evs, apiv1.Event{Type: "share_member.state_changed", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
			Subject: apiv1.Subject{Kind: apiv1.ResourceShareMember, ID: apiv1.ShareMemberID(nodeID, r.ShareID)}, Data: data})
	}
	return evs
}

// ShareReports returns node id's last reported membership states and the
// time of that heartbeat (zero: never reported).
func (s *Service) ShareReports(id string) (map[string]apiv1.ShareReport, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	if ns == nil || ns.lastHB.IsZero() {
		return nil, time.Time{}
	}
	out := make(map[string]apiv1.ShareReport, len(ns.shares))
	for k, v := range ns.shares {
		out[k] = v
	}
	return out, ns.lastHB
}

// Connectivity returns node id's live connectivity and last heartbeat
// (PG7 catch-up; unknown and zero when it never reported).
func (s *Service) Connectivity(id string) (apiv1.Connectivity, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	if ns == nil || ns.conn == "" {
		return apiv1.ConnUnknown, time.Time{}
	}
	return ns.conn, ns.lastHB
}

// Exchange handles one control request from authenticated node n: it
// records the heartbeat, then returns the node's desired revision, with the
// snapshot when the node has not applied it. While nothing changes it waits
// up to hb.WaitSeconds (bounded by the configured heartbeat) for a new
// revision, a shutdown or ctx.
func (s *Service) Exchange(ctx context.Context, n apiv1.NodeIdentity, hb apiv1.Heartbeat) (apiv1.ControlResponse, error) {
	if _, err := s.store(); err != nil {
		return apiv1.ControlResponse{}, err
	}
	if hb.NodeID != n.ID {
		return apiv1.ControlResponse{}, apiv1.NewError(apiv1.CodePermissionDenied, "heartbeat node_id does not match the client certificate").WithField("node_id")
	}
	now := s.now()
	s.mu.Lock()
	evs := s.observeLocked(n, hb, now)
	missing := s.nodes[n.ID].snap == nil
	usage := deliveredUsage(s.nodes[n.ID].snap, hb.Usage)
	cfg := s.nodes[n.ID].observeConfigLocked(hb)
	s.mu.Unlock()
	if s.modeDirty.Load() || s.edgeDirty.Load() {
		s.Notify() // rebuild in the node's new peer delivery mode or with its features
	}
	// Card ST3: a changed configuration-file report (file seeds to import
	// once, legacy roots, certificate files, origin credential names).
	if cfg != nil && s.opts.ConfigReported != nil {
		s.opts.ConfigReported(ctx, n.ID, *cfg)
	}
	if hb.Telemetry != nil && s.opts.Telemetry != nil {
		s.opts.Telemetry(n, hb, now)
	}
	if len(usage) > 0 && s.opts.Usage != nil {
		s.opts.Usage(n.ID, hb.BootID, usage)
	}
	if s.opts.ShareActions != nil {
		var results map[string][]apiv1.ShareActionResult
		for _, r := range hb.Shares {
			if len(r.ActionResults) > 0 {
				if results == nil {
					results = map[string][]apiv1.ShareActionResult{}
				}
				results[r.ShareID] = r.ActionResults
			}
		}
		if results != nil {
			s.opts.ShareActions(ctx, n.ID, results)
		}
	}
	// Node action outcomes (card 37b) settle their records; settled ones
	// leave the snapshot with the next rebuild.
	if len(hb.ActionResults) > 0 {
		for _, rec := range s.recordNodeActionResults(ctx, n.ID, hb.ActionResults) {
			if s.opts.NodeActionDone != nil {
				s.opts.NodeActionDone(ctx, rec)
			}
		}
	}
	if len(evs) > 0 {
		if err := s.persist(ctx, []string{n.ID}, evs); err != nil {
			s.log.Warn("could not record node transition", "node_id", n.ID, "err", err)
		}
	}
	rev := n.Revision
	if hb.PeerAddress != n.PeerAddress && (hb.PeerAddress == "" || apiv1.ValidatePeerAddress(hb.PeerAddress, false) == nil) {
		if u, err := s.SetPeerAddress(ctx, n.ID, rev, hb.PeerAddress); err != nil {
			s.log.Warn("could not record node peer address; retrying with the next heartbeat", "node_id", n.ID, "err", err)
		} else {
			rev = u.Revision
		}
	}
	// Listener addresses (card 17): only fully resolved ones are kept.
	var ls []apiv1.NodeListener
	for _, l := range hb.Listeners {
		if apiv1.ValidatePeerAddress(l.Address, false) == nil {
			ls = append(ls, l)
		}
	}
	if !slices.Equal(ls, n.Listeners) {
		if _, err := s.SetListeners(ctx, n.ID, rev, ls); err != nil {
			s.log.Warn("could not record node listeners; retrying with the next heartbeat", "node_id", n.ID, "err", err)
		}
	}
	if missing {
		if err := s.Reconcile(ctx); err != nil {
			return apiv1.ControlResponse{}, err
		}
	}
	wait := min(time.Duration(hb.WaitSeconds)*time.Second, s.opts.Heartbeat)
	s.mu.Lock()
	ns := s.nodes[n.ID]
	snap, wake := ns.snap, ns.wake
	peers := s.peerUpdatesLocked(snap, hb.PeerSets)
	s.mu.Unlock()
	if snap == nil {
		return apiv1.ControlResponse{}, apiv1.NewError(apiv1.CodeUnavailable, "cluster snapshot not built yet")
	}
	// Listener probe requests (ST5 follow-up) for agents that run them.
	probes := func() []apiv1.ListenProbeRequest {
		if s.opts.ListenProbes == nil || !hb.HasCapability(apiv1.CapabilityListenProbe) {
			return nil
		}
		ps := s.opts.ListenProbes(n.ID)
		if len(ps) > apiv1.MaxListenProbes {
			ps = ps[:apiv1.MaxListenProbes]
		}
		return ps
	}
	lprobes := probes()
	// Share file operations (contracts v45, v46), only the kinds this
	// agent runs: another one would refuse the whole response.
	fileOps := func() []apiv1.ShareFileOp {
		files, reads := hb.HasCapability(apiv1.CapabilityShareFiles), hb.HasCapability(apiv1.CapabilityShareFileRead)
		if !files && !reads {
			return nil
		}
		return s.fops.pending(n.ID, func(k apiv1.ShareFileOpKind) bool { return k.Reads() && reads || !k.Reads() && files })
	}
	// Access log operations (contract v47), only to edges that have them.
	logOps := func() []apiv1.EdgeLogOp {
		if hb.Edge == nil || !hb.Edge.Has(apiv1.FeatureAccessLog) {
			return nil
		}
		return s.lops.pending(n.ID)
	}
	fops, lops := fileOps(), logOps()
	// Hold the poll only while the agent is current (snapshot and peer
	// sets), has no probe, file or log operation to run and knows this boot
	// (an agent that has not seen this controller learns of the restart at
	// once).
	if snap.Revision == hb.AppliedRevision && len(peers) == 0 && len(lprobes) == 0 && len(fops) == 0 && len(lops) == 0 && hb.ControllerBoot == s.boot && wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-wake:
		case <-t.C:
		case <-ctx.Done():
		case <-s.stopping:
		}
		t.Stop()
		if ctx.Err() != nil {
			return apiv1.ControlResponse{}, ctx.Err()
		}
		s.mu.Lock()
		snap = s.nodes[n.ID].snap
		peers = s.peerUpdatesLocked(snap, hb.PeerSets)
		s.mu.Unlock()
		lprobes, fops, lops = probes(), fileOps(), logOps()
	}
	resp := apiv1.ControlResponse{
		Schema: apiv1.SchemaControl, NodeID: n.ID, ControllerBoot: s.boot, Time: s.now(),
		Revision: snap.Revision, HeartbeatSeconds: int(s.opts.Heartbeat / time.Second),
		StaleAfterSeconds: int(s.opts.StaleAfter / time.Second), PeerSets: peers, ListenProbes: lprobes, ShareFileOps: fops,
		EdgeLogOps: lops,
	}
	if resp.HeartbeatSeconds < 1 {
		resp.HeartbeatSeconds = 1
	}
	if resp.StaleAfterSeconds <= resp.HeartbeatSeconds {
		resp.StaleAfterSeconds = resp.HeartbeatSeconds + 1
	}
	if snap.Revision != hb.AppliedRevision {
		cp := *snap
		resp.Snapshot = &cp
	}
	return resp, nil
}

func connRank(c apiv1.Connectivity) int {
	switch c {
	case apiv1.ConnOnline:
		return 1
	case apiv1.ConnStale:
		return 2
	case apiv1.ConnOffline:
		return 3
	}
	return 0
}

// CheckLiveness marks nodes whose heartbeats are overdue stale, then
// offline, and records each transition. After a controller restart, nodes
// that were online get StaleAfter from the restart to reconnect before
// they are flagged.
func (s *Service) CheckLiveness(ctx context.Context) error {
	now := s.now()
	var (
		ids []string
		evs []apiv1.Event
	)
	s.mu.Lock()
	for id, ns := range s.nodes {
		if ns.lastHB.IsZero() || ns.conn == apiv1.ConnUnknown || ns.conn == "" {
			continue
		}
		ref := ns.lastHB
		if ns.conn == apiv1.ConnOnline && ref.Before(s.started) {
			ref = s.started
		}
		want := apiv1.ConnOnline
		switch age := now.Sub(ref); {
		case age >= s.opts.OfflineAfter:
			want = apiv1.ConnOffline
		case age >= s.opts.StaleAfter:
			want = apiv1.ConnStale
		}
		if connRank(want) <= connRank(ns.conn) {
			continue
		}
		prev := ns.conn
		ns.conn = want
		ids = append(ids, id)
		evs = append(evs, nodeEvent("node."+string(want), systemActor, id, map[string]any{
			"previous": prev, "last_heartbeat_at": ns.lastHB, "seconds_since_heartbeat": int64(now.Sub(ns.lastHB) / time.Second)}))
	}
	s.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	for _, id := range ids {
		s.log.Warn("node heartbeats overdue", "node_id", id)
	}
	return s.persist(ctx, ids, evs)
}

// healthLocked combines node n with the live state. Callers hold s.mu.
func (s *Service) healthLocked(n apiv1.NodeIdentity) apiv1.NodeHealth {
	h := apiv1.NodeHealth{
		Schema: apiv1.SchemaNodeHealth, NodeID: n.ID, Name: n.Name, Membership: n.Membership, Delivery: n.Delivery,
		Maintenance: n.Maintenance, SiteID: n.SiteID, GroupIDs: n.GroupIDs, Connectivity: apiv1.ConnUnknown,
	}
	ns := s.nodes[n.ID]
	s.reachHealth(&h)
	if ns == nil {
		return h
	}
	if ns.conn != "" {
		h.Connectivity = ns.conn
	}
	h.Status, h.Checks, h.BootID, h.Version = ns.status, ns.checks, ns.bootID, ns.version
	if !ns.lastHB.IsZero() {
		t := ns.lastHB
		h.LastHeartbeatAt = &t
	}
	if !ns.startedAt.IsZero() {
		t := ns.startedAt
		h.AgentStartedAt = &t
	}
	h.DesiredRevision, h.AppliedRevision, h.ApplyError, h.InFlight = ns.desired, ns.applied, ns.applyErr, ns.inFlight
	h.InSync = ns.desired > 0 && ns.desired == ns.applied
	h.Drained = n.Delivery == apiv1.DeliveryDraining && ns.drained
	h.CPURatio, h.MemRatio = ns.cpu, ns.mem
	h.Eligible = n.Serving() && h.Connectivity == apiv1.ConnOnline && ns.status != apiv1.StatusFailing
	return h
}

// Health returns the live health of node id.
func (s *Service) Health(ctx context.Context, id string) (apiv1.NodeHealth, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
		return apiv1.NodeHealth{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.NodeHealth{}, err
	}
	var n apiv1.NodeIdentity
	if err := st.View(ctx, func(r *store.ReadTx) error {
		n, err = loadNode(r, id)
		return err
	}); err != nil {
		return apiv1.NodeHealth{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthLocked(n), nil
}

// HealthFor combines each of nodes with its live state (in order); for
// callers that already read the nodes, e.g. the fleet inventory.
func (s *Service) HealthFor(nodes []apiv1.NodeIdentity) []apiv1.NodeHealth {
	out := make([]apiv1.NodeHealth, len(nodes))
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, n := range nodes {
		out[i] = s.healthLocked(n)
	}
	return out
}

// ListHealth pages node health by node ID, optionally filtered by
// connectivity. The returned cursor comes from the unfiltered page.
func (s *Service) ListHealth(ctx context.Context, after string, limit int, conn apiv1.Connectivity) ([]apiv1.NodeHealth, string, error) {
	st, err := s.store()
	if err != nil {
		return nil, "", err
	}
	limit = pageLimit(limit)
	var nodes []apiv1.NodeIdentity
	if err := st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.List(apiv1.ResourceNode, after, limit)
		if err != nil {
			return err
		}
		for _, x := range res {
			n, err := decodeNode(x)
			if err != nil {
				return err
			}
			nodes = append(nodes, n)
		}
		return nil
	}); err != nil {
		return nil, "", err
	}
	cursor := ""
	if len(nodes) == limit {
		cursor = nodes[len(nodes)-1].ID
	}
	out := []apiv1.NodeHealth{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range nodes {
		if h := s.healthLocked(n); conn == "" || h.Connectivity == conn {
			out = append(out, h)
		}
	}
	return out, cursor, nil
}

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	}
	return n
}
