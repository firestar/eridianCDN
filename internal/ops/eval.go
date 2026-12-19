package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// snapshot is one consistent view of what the evaluator judges.
type snapshot struct {
	now, started time.Time
	settings     apiv1.OpsSettings
	rules        []apiv1.AutomationRule
	nodes        map[string]apiv1.NodeIdentity // approved nodes
	order        []string                      // their IDs, sorted
	health       map[string]apiv1.NodeHealth
	links        []apiv1.LinkHealth
}

func (s *Service) snapshot(ctx context.Context, st *store.Store, wantLinks bool) (snapshot, error) {
	s.Start()
	s.mu.Lock()
	snap := snapshot{now: s.now(), started: s.started, nodes: map[string]apiv1.NodeIdentity{}, health: map[string]apiv1.NodeHealth{}}
	s.mu.Unlock()
	var approved []apiv1.NodeIdentity
	err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if snap.settings, err = loadSettings(r); err != nil {
			return err
		}
		if snap.rules, err = loadRules(r); err != nil {
			return err
		}
		return listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
			var n apiv1.NodeIdentity
			if json.Unmarshal(res.Data, &n) != nil || n.Membership != apiv1.MembershipApproved {
				return nil
			}
			n.Revision = res.Revision
			approved = append(approved, n)
			return nil
		})
	})
	if err != nil {
		return snap, err
	}
	for _, n := range approved {
		snap.nodes[n.ID] = n
		snap.order = append(snap.order, n.ID)
	}
	slices.Sort(snap.order)
	if s.opts.Control != nil {
		for i, h := range s.opts.Control.HealthFor(approved) {
			snap.health[approved[i].ID] = h
		}
	}
	for _, r := range snap.rules {
		wantLinks = wantLinks || (r.Enabled && r.Condition.Link())
	}
	if wantLinks && s.opts.Links != nil {
		links, err := s.opts.Links()
		if err != nil {
			s.log.Warn("link health unavailable for automation", "err", err)
		}
		snap.links = links
	}
	return snap, nil
}

// target is one thing a rule judges: a node or a directional link.
type target struct {
	key      string // node ID or "from>to"
	nodeID   string // the node an action applies to
	from, to string // link ends
	label    string
	detail   string
	match    bool
	// grace: not judged yet (no heartbeat since the controller started and
	// the threshold has not passed since): neither matching nor clear.
	grace bool
}

func nodeLabel(n apiv1.NodeIdentity) string {
	if n.Name != "" {
		return n.Name
	}
	if n.Hostname != "" {
		return n.Hostname
	}
	return n.ID
}

func (sn *snapshot) label(id string) string {
	if n, ok := sn.nodes[id]; ok {
		return nodeLabel(n)
	}
	return id
}

func inScope(sc apiv1.AutomationScope, n apiv1.NodeIdentity) bool {
	if slices.Contains(sc.NodeIDs, n.ID) || (n.SiteID != "" && slices.Contains(sc.SiteIDs, n.SiteID)) {
		return true
	}
	for _, g := range n.GroupIDs {
		if slices.Contains(sc.GroupIDs, g) {
			return true
		}
	}
	return false
}

func nodeSelectors(sc apiv1.AutomationScope) bool {
	return len(sc.SiteIDs)+len(sc.GroupIDs)+len(sc.NodeIDs) > 0
}

// overdue judges heartbeat silence against threshold seconds. Silence is
// measured from no earlier than started, so a controller restart gives
// every node threshold to reconnect; until then a node without a
// heartbeat since the start is in grace (open alerts stay open, none
// open).
func overdue(h apiv1.NodeHealth, threshold int, now, started time.Time) (match, grace bool, detail string) {
	limit := time.Duration(threshold) * time.Second
	if h.LastHeartbeatAt != nil && h.LastHeartbeatAt.After(started) {
		if now.Sub(*h.LastHeartbeatAt) < limit {
			return false, false, ""
		}
	} else if now.Sub(started) < limit {
		return false, true, ""
	}
	if h.LastHeartbeatAt == nil {
		return true, false, fmt.Sprintf("no heartbeat received (%s since controller start, threshold %ds)", now.Sub(started).Round(time.Second), threshold)
	}
	return true, false, fmt.Sprintf("no heartbeat for %s (threshold %ds, last %s)", now.Sub(*h.LastHeartbeatAt).Round(time.Second),
		threshold, h.LastHeartbeatAt.UTC().Format(time.RFC3339))
}

func linkMatch(r apiv1.AutomationRuleSpec, l apiv1.LinkHealth) (bool, string) {
	detail := l.Reason
	if detail == "" {
		detail = "link " + string(l.State)
	}
	switch r.Condition {
	case apiv1.CondLinkFailing:
		return l.State == apiv1.LinkFailing, detail
	case apiv1.CondLinkDegraded:
		return l.State == apiv1.LinkDegraded || l.State == apiv1.LinkFailing, detail
	case apiv1.CondLinkUnknown:
		return l.State == apiv1.LinkUnknown, detail
	case apiv1.CondLinkHighLatency:
		ok := l.State != apiv1.LinkUnknown && l.Requests > l.Failures && l.LatencyMs >= float64(r.ThresholdMs)
		return ok, fmt.Sprintf("mean latency %.0f ms (threshold %d ms)", l.LatencyMs, r.ThresholdMs)
	}
	return false, ""
}

// candidates lists every target in r's scope with whether it matches now.
func (sn *snapshot) candidates(r apiv1.AutomationRuleSpec) []target {
	var out []target
	sc := r.Scope
	if r.Condition.Link() {
		for _, l := range sn.links {
			if l.FromNodeID == "" || l.ToNodeID == "" {
				continue
			}
			from, fok := sn.nodes[l.FromNodeID]
			to, tok := sn.nodes[l.ToNodeID]
			in := sc.Fleet() || slices.Contains(sc.Links, apiv1.LinkRef{FromNodeID: l.FromNodeID, ToNodeID: l.ToNodeID}) ||
				(nodeSelectors(sc) && ((fok && inScope(sc, from)) || (tok && inScope(sc, to))))
			if !in {
				continue
			}
			t := target{key: l.FromNodeID + ">" + l.ToNodeID, from: l.FromNodeID, to: l.ToNodeID, nodeID: l.FromNodeID,
				label: sn.label(l.FromNodeID) + " → " + sn.label(l.ToNodeID)}
			if r.Target == apiv1.TargetTo {
				t.nodeID = l.ToNodeID
			}
			t.match, t.detail = linkMatch(r, l)
			out = append(out, t)
		}
		return out
	}
	for _, id := range sn.order {
		n := sn.nodes[id]
		if !sc.Fleet() && !inScope(sc, n) {
			continue
		}
		h := sn.health[id]
		t := target{key: id, nodeID: id, label: nodeLabel(n)}
		switch r.Condition {
		case apiv1.CondNodeHeartbeatOverdue:
			t.match, t.grace, t.detail = overdue(h, r.ThresholdSeconds, sn.now, sn.started)
		case apiv1.CondNodeFailing:
			t.match = h.Status == apiv1.StatusFailing && h.Connectivity == apiv1.ConnOnline
			t.detail = "node reports status failing"
		}
		out = append(out, t)
	}
	return out
}

func ruleSeverity(c apiv1.AutomationCondition) string {
	switch c {
	case apiv1.CondLinkFailing, apiv1.CondNodeHeartbeatOverdue, apiv1.CondNodeFailing:
		return apiv1.AlertCritical
	}
	return apiv1.AlertWarning
}

func ruleSubject(id string) apiv1.Subject {
	return apiv1.Subject{Kind: apiv1.ResourceAutomationRule, ID: id}
}

// ensureLoaded rebuilds in-memory state from the database after start or
// a failed evaluation: open rule alerts become open tracks (no repeated
// notification), the hour's actions and emails refill the rate windows.
func (s *Service) ensureLoaded(ctx context.Context, st *store.Store, now time.Time) error {
	s.mu.Lock()
	loaded := s.loaded
	s.mu.Unlock()
	if loaded {
		return nil
	}
	var (
		open            []apiv1.Alert
		ruleActs        = map[string][]time.Time{}
		cluster, emails []time.Time
		hour            = store.Nanos(now.Add(-time.Hour))
	)
	err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if open, err = queryAlerts(r, "WHERE source = 'rule' AND state = 'open'"); err != nil {
			return err
		}
		rows, err := r.Query("SELECT type, created_at, payload FROM jobs WHERE type IN (?, ?) AND created_at > ? ORDER BY created_at", JobAction, JobEmail, hour)
		if err != nil {
			return err
		}
		for rows.Next() {
			var typ, payload string
			var at int64
			if err := rows.Scan(&typ, &at, &payload); err != nil {
				rows.Close()
				return store.DBError(ctx, err, "load automation state")
			}
			if typ == JobEmail {
				emails = append(emails, store.FromNanos(at))
				continue
			}
			var p actionPayload
			if json.Unmarshal([]byte(payload), &p) == nil && p.ApprovalID == "" {
				ruleActs[p.RuleID] = append(ruleActs[p.RuleID], store.FromNanos(at))
				cluster = append(cluster, store.FromNanos(at))
			}
		}
		rows.Close()
		aps, err := queryApprovals(r, "WHERE requested_at > ? ORDER BY requested_at", hour)
		for _, a := range aps {
			ruleActs[a.RuleID] = append(ruleActs[a.RuleID], a.RequestedAt)
			cluster = append(cluster, a.RequestedAt)
		}
		return err
	})
	if err != nil {
		return err
	}
	slices.SortFunc(cluster, time.Time.Compare)
	for _, ts := range ruleActs {
		slices.SortFunc(ts, time.Time.Compare)
	}
	tracks := map[string]map[string]*track{}
	for _, a := range open {
		key, ok := strings.CutPrefix(a.Key, "rule:"+a.RuleID+":")
		if !ok {
			continue
		}
		if tracks[a.RuleID] == nil {
			tracks[a.RuleID] = map[string]*track{}
		}
		tracks[a.RuleID][key] = &track{n: apiv1.MaxRuleSamples, open: true, alertID: a.ID, tries: a.Actions}
	}
	s.mu.Lock()
	s.tracks, s.ruleActs, s.clusterActs, s.emails, s.loaded = tracks, ruleActs, cluster, emails, true
	if s.rateNoted == nil {
		s.rateNoted = map[string]time.Time{}
	}
	s.mu.Unlock()
	return nil
}

// Evaluate runs one sample: expires approvals, judges overdue heartbeats
// and every rule, and writes the outcome in one transaction.
func (s *Service) Evaluate(ctx context.Context) error {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	st, err := s.store()
	if err != nil {
		return err
	}
	snap, err := s.snapshot(ctx, st, false)
	if err != nil {
		return err
	}
	if err := s.ensureLoaded(ctx, st, snap.now); err != nil {
		return err
	}
	var queued bool
	err = st.Update(ctx, func(tx *store.Tx) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		e := &evaluation{s: s, tx: tx, sn: &snap}
		if err := expireApprovals(tx, snap.now); err != nil {
			return err
		}
		if err := e.heartbeats(); err != nil {
			return err
		}
		live := map[string]bool{}
		for _, r := range snap.rules {
			live[r.ID] = true
			if err := e.rule(r); err != nil {
				return err
			}
		}
		for id := range s.tracks {
			if !live[id] {
				delete(s.tracks, id)
			}
		}
		open, err := queryAlerts(&tx.ReadTx, "WHERE source = 'rule' AND state = 'open'")
		if err != nil {
			return err
		}
		for _, a := range open {
			if !live[a.RuleID] {
				if err := resolveAlert(tx, a.ID, snap.now, "rule deleted"); err != nil {
					return err
				}
			}
		}
		if snap.now.Sub(s.lastPrune) >= time.Hour {
			if err := prune(tx, snap.now.Add(-Retention)); err != nil {
				return err
			}
			s.lastPrune = snap.now
		}
		queued = e.queued
		return nil
	})
	if err != nil {
		s.mu.Lock()
		s.loaded = false // in-memory tracks may be ahead of the database
		s.mu.Unlock()
		return err
	}
	if queued {
		s.poke()
	}
	return nil
}

func prune(tx *store.Tx, before time.Time) error {
	b := store.Nanos(before)
	for _, q := range []string{
		"DELETE FROM ops_alerts WHERE state = 'resolved' AND resolved_at < ?",
		"DELETE FROM ops_approvals WHERE state != 'pending' AND decided_at < ?",
		"DELETE FROM ops_notification_reads WHERE seq IN (SELECT seq FROM ops_notifications WHERE created_at < ?)",
		"DELETE FROM ops_notifications WHERE created_at < ?",
	} {
		if _, err := tx.Exec(q, b); err != nil {
			return err
		}
	}
	return nil
}

// evaluation is one Evaluate transaction. The Service's mu is held.
type evaluation struct {
	s      *Service
	tx     *store.Tx
	sn     *snapshot
	queued bool
}

func (e *evaluation) notify(n note) error {
	_, err := e.s.notifyLocked(e.tx, n, e.sn.settings, e.sn.now)
	return err
}

// heartbeats runs the built-in overdue-heartbeat alert.
func (e *evaluation) heartbeats() error {
	hs, now := e.sn.settings.Heartbeat, e.sn.now
	open, err := queryAlerts(&e.tx.ReadTx, "WHERE source = 'heartbeat' AND state = 'open'")
	if err != nil {
		return err
	}
	byNode := map[string]apiv1.Alert{}
	for _, a := range open {
		byNode[a.Subject.ID] = a
	}
	for _, id := range e.sn.order {
		n := e.sn.nodes[id]
		a, isOpen := byNode[id]
		delete(byNode, id)
		if !hs.Enabled || (n.Maintenance && !hs.IncludeMaintenance) {
			if isOpen {
				if err := resolveAlert(e.tx, a.ID, now, "heartbeat alerts do not apply"); err != nil {
					return err
				}
			}
			continue
		}
		h := e.sn.health[id]
		over, grace, detail := overdue(h, hs.OverdueSeconds, now, e.sn.started)
		if grace {
			continue
		}
		subject := &apiv1.Subject{Kind: apiv1.ResourceNode, ID: id}
		switch {
		case over:
			sev := apiv1.AlertWarning
			if h.Connectivity == apiv1.ConnOffline {
				sev = apiv1.AlertCritical
			}
			al, created, err := openAlert(e.tx, apiv1.Alert{Key: "heartbeat:" + id, Source: apiv1.AlertSourceHeartbeat,
				Condition: apiv1.CondNodeHeartbeatOverdue, Severity: sev, Subject: *subject, Message: detail}, now)
			if err != nil {
				return err
			}
			if created {
				if err := e.notify(note{kind: apiv1.NotifyAlertOpened, severity: sev, title: "Heartbeat overdue: " + nodeLabel(n),
					body: detail, alertID: al.ID, subject: subject, delivery: hs.Delivery}); err != nil {
					return err
				}
			}
		case isOpen:
			if err := resolveAlert(e.tx, a.ID, now, "heartbeats resumed"); err != nil {
				return err
			}
			if err := e.notify(note{kind: apiv1.NotifyAlertResolved, severity: a.Severity, title: "Heartbeat resumed: " + nodeLabel(n),
				body:    "Heartbeats resumed after the overdue alert opened at " + a.OpenedAt.UTC().Format(time.RFC3339) + ".",
				alertID: a.ID, subject: subject, delivery: hs.Delivery}); err != nil {
				return err
			}
		}
	}
	for _, a := range byNode {
		if err := resolveAlert(e.tx, a.ID, now, "node no longer approved"); err != nil {
			return err
		}
	}
	return nil
}

// rule judges one rule over its candidates.
func (e *evaluation) rule(r apiv1.AutomationRule) error {
	s := e.s
	if !r.Enabled {
		delete(s.tracks, r.ID)
		return resolveRuleAlerts(e.tx, r.ID, e.sn.now, "rule disabled")
	}
	tr := s.tracks[r.ID]
	if tr == nil {
		tr = map[string]*track{}
		s.tracks[r.ID] = tr
	}
	seen := map[string]bool{}
	for _, c := range e.sn.candidates(r.AutomationRuleSpec) {
		seen[c.key] = true
		if c.grace {
			continue
		}
		t := tr[c.key]
		if !c.match {
			if t != nil {
				t.n, t.clear = 0, t.clear+1
				if err := e.recover(r, c, t, tr, "condition cleared"); err != nil {
					return err
				}
			}
			continue
		}
		if t == nil {
			t = &track{}
			tr[c.key] = t
		}
		t.n, t.clear = t.n+1, 0
		if t.n < r.Consecutive {
			continue
		}
		if err := e.trigger(r, c, t); err != nil {
			return err
		}
	}
	for key, t := range tr {
		if !seen[key] {
			t.n, t.clear = 0, t.clear+1
			if err := e.recover(r, target{key: key, label: key}, t, tr, "target no longer observed"); err != nil {
				return err
			}
		}
	}
	return nil
}

// recover resolves t's alert after r.Recovery clear samples.
func (e *evaluation) recover(r apiv1.AutomationRule, c target, t *track, tr map[string]*track, reason string) error {
	if !t.open {
		delete(tr, c.key)
		return nil
	}
	if t.clear < r.Recovery {
		return nil
	}
	delete(tr, c.key)
	if err := resolveAlert(e.tx, t.alertID, e.sn.now, reason); err != nil {
		return err
	}
	if err := appendEvent(e.tx, "automation.recovered", automationActor, ruleSubject(r.ID),
		map[string]any{"target": c.key, "alert_id": t.alertID, "reason": reason}); err != nil {
		return err
	}
	if r.Mode == apiv1.ModeDryRun {
		return nil
	}
	sub := &apiv1.Subject{Kind: apiv1.ResourceAlert, ID: t.alertID}
	return e.notify(note{kind: apiv1.NotifyAlertResolved, severity: ruleSeverity(r.Condition), alertID: t.alertID, subject: sub,
		title: fmt.Sprintf("Recovered: %s on %s", r.Name, c.label), body: fmt.Sprintf("%s (%s).", reason, r.Condition), delivery: r.Delivery})
}

// trigger opens (or touches) t's alert and acts when allowed.
func (e *evaluation) trigger(r apiv1.AutomationRule, c target, t *track) error {
	al := apiv1.Alert{Key: "rule:" + r.ID + ":" + c.key, Source: apiv1.AlertSourceRule, RuleID: r.ID, Condition: r.Condition,
		Severity: ruleSeverity(r.Condition), Subject: apiv1.Subject{Kind: apiv1.ResourceNode, ID: c.nodeID},
		FromNodeID: c.from, ToNodeID: c.to, Message: c.detail, DryRun: r.Mode == apiv1.ModeDryRun}
	a, created, err := openAlert(e.tx, al, e.sn.now)
	if err != nil {
		return err
	}
	t.open, t.alertID = true, a.ID
	if created {
		t.tries = 0
		if r.Mode == apiv1.ModeEnforce {
			body := c.detail
			if r.Action != apiv1.ActionAlert {
				body += fmt.Sprintf("\nAction: %s on %s", r.Action, e.sn.label(c.nodeID))
				if r.RequireApproval {
					body += " (needs approval)"
				}
			}
			if err := e.notify(note{kind: apiv1.NotifyAlertOpened, severity: al.Severity, alertID: a.ID,
				subject: &apiv1.Subject{Kind: apiv1.ResourceAlert, ID: a.ID},
				title:   fmt.Sprintf("%s: %s on %s", r.Name, r.Condition, c.label), body: body, delivery: r.Delivery}); err != nil {
				return err
			}
		}
	}
	if r.Action == apiv1.ActionAlert {
		return nil
	}
	return e.act(r, c, t)
}

// allowLocked reports whether r may act once more this hour.
func (s *Service) allowLocked(r apiv1.AutomationRule, settings apiv1.OpsSettings, now time.Time) (int, bool) {
	s.ruleActs[r.ID] = pruneWindow(s.ruleActs[r.ID], now)
	s.clusterActs = pruneWindow(s.clusterActs, now)
	left := min(r.MaxActionsPerHour-len(s.ruleActs[r.ID]), settings.MaxActionsPerHour-len(s.clusterActs))
	return max(left, 0), left > 0
}

// act runs (or requests approval for) r's action on c, honoring pause,
// cooldown, budget and rate limits.
func (e *evaluation) act(r apiv1.AutomationRule, c target, t *track) error {
	s, now := e.s, e.sn.now
	if now.Before(t.until) || t.tries >= r.Budget || e.sn.settings.AutomationPaused {
		return nil
	}
	n, ok := e.sn.nodes[c.nodeID]
	if !ok {
		return nil
	}
	if ok, _ := actable(r.Action, n); !ok {
		return nil
	}
	d := map[string]any{"rule_id": r.ID, "node_id": c.nodeID, "action": r.Action, "alert_id": t.alertID, "detail": clip(c.detail, 200)}
	// Link actions (card 37b) run on the receiving node against the sender.
	peer := ""
	if r.Action.NodeKind().PeerScoped() {
		peer = c.from
		d["peer_node_id"] = peer
	}
	if r.Mode == apiv1.ModeDryRun {
		t.tries++
		t.until = now.Add(time.Duration(r.CooldownSeconds) * time.Second)
		return appendEvent(e.tx, "automation.dry_run", automationActor, ruleSubject(r.ID), d)
	}
	if _, ok := s.allowLocked(r, e.sn.settings, now); !ok {
		if now.Sub(s.rateNoted[r.ID]) < 10*time.Minute {
			return nil
		}
		s.rateNoted[r.ID] = now
		d["rule_limit"], d["cluster_limit"] = r.MaxActionsPerHour, e.sn.settings.MaxActionsPerHour
		return appendEvent(e.tx, "automation.rate_limited", automationActor, ruleSubject(r.ID), d)
	}
	reason := clip(fmt.Sprintf("automation %q: %s", r.Name, c.detail), 256)
	if r.RequireApproval {
		ap, created, err := requestApproval(e.tx, apiv1.AutomationApproval{RuleID: r.ID, AlertID: t.alertID, Action: r.Action,
			NodeID: c.nodeID, PeerNodeID: peer, Reason: reason}, time.Duration(e.sn.settings.ApprovalTTLSeconds)*time.Second, now)
		if err != nil || !created {
			return err
		}
		if err := e.notify(note{kind: apiv1.NotifyApprovalPending, severity: ruleSeverity(r.Condition), alertID: t.alertID,
			subject: &apiv1.Subject{Kind: apiv1.ResourceApproval, ID: ap.ID},
			title:   fmt.Sprintf("Approval needed: %s %s (%s)", r.Action, nodeLabel(n), r.Name), body: reason, delivery: r.Delivery}); err != nil {
			return err
		}
	} else {
		p := actionPayload{RuleID: r.ID, AlertID: t.alertID, Action: r.Action, NodeID: c.nodeID, Reason: reason,
			PeerNodeID: peer, RateBytesPerSec: r.ThrottleBytesPerSecond, DurationSeconds: r.DurationSeconds}
		p.params(nil)
		j, err := e.tx.Enqueue(store.JobSpec{Type: JobAction, Actor: automationActor, MaxAttempts: 5,
			DedupeKey: p.dedupe(), Payload: mustJSON(p)})
		if err != nil {
			return err
		}
		d["job_id"] = j.ID
		if err := appendEvent(e.tx, "automation.triggered", automationActor, ruleSubject(r.ID), d); err != nil {
			return err
		}
		e.queued = true
	}
	s.ruleActs[r.ID] = append(s.ruleActs[r.ID], now)
	s.clusterActs = append(s.clusterActs, now)
	t.tries++
	t.until = now.Add(time.Duration(r.CooldownSeconds) * time.Second)
	if _, err := e.tx.Exec("UPDATE ops_alerts SET actions = actions + 1 WHERE id = ?", t.alertID); err != nil {
		return err
	}
	if t.tries >= r.Budget {
		return appendEvent(e.tx, "automation.budget_exhausted", automationActor, ruleSubject(r.ID),
			map[string]any{"node_id": c.nodeID, "alert_id": t.alertID, "budget": r.Budget})
	}
	return nil
}

// DryRun reports what a rule would do against the current state, writing
// nothing. With ruleID the stored rule is judged with its live sample
// counts, cooldowns and budgets; otherwise spec is a draft, judged as if
// its condition had held for `consecutive` samples.
func (s *Service) DryRun(ctx context.Context, ruleID string, spec apiv1.AutomationRuleSpec) (apiv1.AutomationDryRun, error) {
	if ruleID != "" {
		r, err := s.Rule(ctx, ruleID)
		if err != nil {
			return apiv1.AutomationDryRun{}, err
		}
		spec = r.AutomationRuleSpec
	} else {
		spec.Normalize()
		if err := spec.Validate(); err != nil {
			return apiv1.AutomationDryRun{}, err
		}
	}
	st, err := s.store()
	if err != nil {
		return apiv1.AutomationDryRun{}, err
	}
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	sn, err := s.snapshot(ctx, st, spec.Condition.Link())
	if err != nil {
		return apiv1.AutomationDryRun{}, err
	}
	if err := s.ensureLoaded(ctx, st, sn.now); err != nil {
		return apiv1.AutomationDryRun{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var tr map[string]*track
	if ruleID != "" {
		tr = s.tracks[ruleID]
	}
	rule := apiv1.AutomationRule{ID: ruleID, AutomationRuleSpec: spec}
	left, _ := s.allowLocked(rule, sn.settings, sn.now)
	cands := sn.candidates(spec)
	out := apiv1.AutomationDryRun{Schema: apiv1.SchemaAutomationDryRun, RuleID: ruleID, Rule: spec, EvaluatedAt: sn.now,
		Candidates: len(cands), Matches: []apiv1.AutomationMatch{}, ActionsLeftThisHour: left}
	for _, c := range cands {
		if !c.match {
			continue
		}
		if len(out.Matches) == apiv1.MaxDryRunMatches {
			out.Truncated = true
			break
		}
		m := apiv1.AutomationMatch{NodeID: c.nodeID, FromNodeID: c.from, ToNodeID: c.to, Detail: c.detail}
		t := tr[c.key]
		samples := spec.Consecutive
		if ruleID != "" {
			samples = 1
			if t != nil {
				samples = t.n + 1
			}
			m.Samples = samples
		}
		n, known := sn.nodes[c.nodeID]
		switch {
		case samples < spec.Consecutive:
			m.Outcome = apiv1.OutcomeWaiting
		case spec.Action == apiv1.ActionAlert:
			m.Outcome = apiv1.OutcomeWouldAct
		case sn.settings.AutomationPaused:
			m.Outcome = apiv1.OutcomePaused
		case !known:
			m.Outcome = apiv1.OutcomeNotActable
		case t != nil && sn.now.Before(t.until):
			m.Outcome = apiv1.OutcomeCooldown
		case t != nil && t.tries >= spec.Budget:
			m.Outcome = apiv1.OutcomeBudget
		default:
			if ok, _ := actable(spec.Action, n); !ok {
				m.Outcome = apiv1.OutcomeNotActable
			} else if left <= 0 {
				m.Outcome = apiv1.OutcomeRateLimited
			} else if spec.RequireApproval {
				m.Outcome = apiv1.OutcomeNeedsApproval
			} else {
				m.Outcome = apiv1.OutcomeWouldAct
			}
		}
		out.Matches = append(out.Matches, m)
	}
	return out, nil
}
