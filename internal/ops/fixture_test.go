package ops_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/ops"
	"meridian/internal/store"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeControl stands in for control.Service: health comes from a map and
// node actions write the node resource like the real one (revision
// checked).
type fakeControl struct {
	st     *store.Store
	mu     sync.Mutex
	health map[string]apiv1.NodeHealth
	calls  []string
	fail   error
	// actions are the node actions requested (card 37b).
	actions []apiv1.NodeAction
}

func (f *fakeControl) HealthFor(nodes []apiv1.NodeIdentity) []apiv1.NodeHealth {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]apiv1.NodeHealth, len(nodes))
	for i, n := range nodes {
		h := f.health[n.ID]
		h.NodeID = n.ID
		if h.Connectivity == "" {
			h.Connectivity = apiv1.ConnUnknown
		}
		out[i] = h
	}
	return out
}

func (f *fakeControl) update(ctx context.Context, actor apiv1.Actor, id string, expected uint64, call string, mut func(*apiv1.NodeIdentity)) (apiv1.NodeIdentity, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call+" "+id)
	fail := f.fail
	f.mu.Unlock()
	if fail != nil {
		return apiv1.NodeIdentity{}, fail
	}
	var n apiv1.NodeIdentity
	err := f.st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceNode, id)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(res.Data, &n); err != nil {
			return err
		}
		mut(&n)
		data, _ := json.Marshal(n)
		_, err = tx.Update(apiv1.ResourceNode, id, expected, data, store.Change{Actor: actor, Summary: call})
		return err
	})
	return n, err
}

func (f *fakeControl) SetMaintenance(ctx context.Context, actor apiv1.Actor, id string, expected uint64, m apiv1.NodeMaintenance) (apiv1.NodeIdentity, error) {
	return f.update(ctx, actor, id, expected, "maintenance", func(n *apiv1.NodeIdentity) { n.Maintenance = m.Maintenance })
}

func (f *fakeControl) SetDelivery(ctx context.Context, actor apiv1.Actor, id string, expected uint64, d apiv1.NodeDelivery) (apiv1.NodeIdentity, error) {
	return f.update(ctx, actor, id, expected, "delivery", func(n *apiv1.NodeIdentity) { n.Delivery = d.Delivery })
}

// RequestNodeAction records the delivered node action (card 37b).
func (f *fakeControl) RequestNodeAction(ctx context.Context, actor apiv1.Actor, id, ruleID string, a apiv1.NodeAction) (apiv1.NodeActionRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := string(a.Kind) + " " + id
	if a.PeerNodeID != "" {
		call += " peer=" + a.PeerNodeID
	}
	if a.RateBytesPerSecond != 0 {
		call += fmt.Sprintf(" rate=%d", a.RateBytesPerSecond)
	}
	if a.DurationSeconds != 0 {
		call += fmt.Sprintf(" for=%ds", a.DurationSeconds)
	}
	f.calls = append(f.calls, call)
	if f.fail != nil {
		return apiv1.NodeActionRecord{}, f.fail
	}
	a.ID = apiv1.NewID(apiv1.PrefixNodeAction)
	f.actions = append(f.actions, a)
	return apiv1.NodeActionRecord{Schema: apiv1.SchemaNodeAction, NodeID: id, Action: a, State: apiv1.ActionPending, RuleID: ruleID, Actor: actor}, nil
}

type fixture struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	clk   *clock
	ctl   *fakeControl
	mu    sync.Mutex
	links []apiv1.LinkHealth
	svc   *ops.Service
	opts  ops.Options
	owner apiv1.Actor
}

var t0 = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func newFixture(t *testing.T, tune func(*ops.Options)) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), clk: &clock{t: t0}}
	st, err := store.Open(f.ctx, filepath.Join(t.TempDir(), store.FileName), store.Options{Now: f.clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.ctl = &fakeControl{st: st, health: map[string]apiv1.NodeHealth{}}
	f.opts = ops.Options{Control: f.ctl, Now: f.clk.Now, Links: func() ([]apiv1.LinkHealth, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return append([]apiv1.LinkHealth(nil), f.links...), nil
	}}
	if tune != nil {
		tune(&f.opts)
	}
	f.svc = ops.New(auth.Static(st), f.opts)
	f.svc.Start()
	f.owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: f.user("owner@example.com", apiv1.UserOwner)}
	return f
}

// restart replaces the service with a fresh one over the same store (a
// controller restart).
func (f *fixture) restart() {
	f.svc = ops.New(auth.Static(f.st), f.opts)
	f.svc.Start()
}

func (f *fixture) node(name, site string) string {
	f.t.Helper()
	id := apiv1.NewID(apiv1.PrefixNode)
	n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: id, Name: name, Hostname: name, SiteID: site,
		Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive}
	data, _ := json.Marshal(n)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		if site != "" {
			if _, err := tx.Get(apiv1.ResourceSite, site); err != nil {
				s, _ := json.Marshal(apiv1.Site{Schema: apiv1.SchemaSite, ID: site, Name: "site-" + name})
				if _, err := tx.Create(apiv1.ResourceSite, site, s, store.Change{Actor: f.owner}); err != nil {
					return err
				}
			}
		}
		_, err := tx.Create(apiv1.ResourceNode, id, data, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) getNode(id string) apiv1.NodeIdentity {
	f.t.Helper()
	res, err := f.st.Get(f.ctx, apiv1.ResourceNode, id)
	if err != nil {
		f.t.Fatal(err)
	}
	var n apiv1.NodeIdentity
	_ = json.Unmarshal(res.Data, &n)
	return n
}

func (f *fixture) user(email string, role apiv1.UserRole) string {
	f.t.Helper()
	id := apiv1.NewID(apiv1.PrefixUser)
	u := apiv1.User{Schema: apiv1.SchemaUser, ID: id, Email: email, DisplayName: email, Role: role, Status: apiv1.UserActive, CreatedAt: t0}
	data, _ := json.Marshal(u)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceUser, id, data, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// heartbeat records a heartbeat from id at the current time.
func (f *fixture) heartbeat(id string) {
	now := f.clk.Now()
	f.setHealth(id, func(h *apiv1.NodeHealth) {
		h.LastHeartbeatAt, h.Connectivity, h.Status = &now, apiv1.ConnOnline, apiv1.StatusOK
	})
}

func (f *fixture) setHealth(id string, mut func(*apiv1.NodeHealth)) {
	f.ctl.mu.Lock()
	h := f.ctl.health[id]
	mut(&h)
	f.ctl.health[id] = h
	f.ctl.mu.Unlock()
}

func (f *fixture) setLinks(ls ...apiv1.LinkHealth) {
	f.mu.Lock()
	f.links = ls
	f.mu.Unlock()
}

func (f *fixture) eval() {
	f.t.Helper()
	if err := f.svc.Evaluate(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

// work runs every runnable ops job.
func (f *fixture) work() {
	f.t.Helper()
	for i := 0; i < 100; i++ {
		ran, err := f.svc.WorkOnce(f.ctx)
		if err != nil {
			f.t.Fatal(err)
		}
		if !ran {
			return
		}
	}
	f.t.Fatal("jobs did not drain")
}

func (f *fixture) alerts(q ops.AlertQuery) apiv1.AlertPage {
	f.t.Helper()
	p, err := f.svc.Alerts(f.ctx, q)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) inbox(user string) apiv1.NotificationInbox {
	f.t.Helper()
	in, err := f.svc.Inbox(f.ctx, user, "", 100, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return in
}

func (f *fixture) events(prefix string) []apiv1.Event {
	f.t.Helper()
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: prefix, Limit: 1000})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs
}

func (f *fixture) countEvents(typ string) int {
	n := 0
	for _, e := range f.events("") {
		if e.Type == typ {
			n++
		}
	}
	return n
}

func (f *fixture) rule(spec apiv1.AutomationRuleSpec) apiv1.AutomationRule {
	f.t.Helper()
	r, err := f.svc.CreateRule(f.ctx, f.owner, apiv1.AutomationRuleRequest{Schema: apiv1.SchemaAutomationRuleRequest, AutomationRuleSpec: spec})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) settings(mut func(*apiv1.OpsSettings)) {
	f.t.Helper()
	cur, err := f.svc.Settings(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	mut(&cur)
	if _, err := f.svc.PutSettings(f.ctx, f.owner, cur.Revision, cur); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) jobs(typ string) []apiv1.Job {
	f.t.Helper()
	p, err := f.svc.Jobs(f.ctx, store.JobQuery{Type: typ})
	if err != nil {
		f.t.Fatal(err)
	}
	return p.Items
}

func link(from, to string, state apiv1.LinkState) apiv1.LinkHealth {
	l := apiv1.LinkHealth{FromNodeID: from, ToNodeID: to, State: state, WindowSeconds: 900, Requests: 100}
	switch state {
	case apiv1.LinkFailing:
		l.Failures, l.Reason = 90, "90 of 100 requests failed"
	case apiv1.LinkDegraded:
		l.Failures, l.Reason = 10, "10 of 100 requests failed"
	}
	return l
}

func titles(in apiv1.NotificationInbox) string {
	var t []string
	for _, n := range in.Items {
		t = append(t, n.Title)
	}
	return strings.Join(t, " | ")
}
