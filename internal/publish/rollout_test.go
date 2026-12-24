package publish

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// fakeAcks stands in for the control stream.
type fakeAcks struct {
	mu          sync.Mutex
	seq         uint64
	acks        map[string]NodeAck // by node ID, for every service
	redelivered []string
}

func (f *fakeAcks) ServiceAcks(id string) (uint64, map[string]NodeAck) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]NodeAck{}
	for k, v := range f.acks {
		out[k] = v
	}
	return f.seq, out
}

func (f *fakeAcks) Redeliver(_ context.Context, ids []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redelivered = append(f.redelivered, ids...)
	return ids, nil
}

func (f *fakeAcks) Drifted(time.Duration) []string { return nil }

// set records node's desired/applied revision of the service under test.
func (f *fakeAcks) set(node string, desired, applied uint64, conn apiv1.Connectivity, applyErr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks[node] = NodeAck{Desired: desired, Applied: applied, AppliedKnown: true, Conn: conn, ApplyError: applyErr, InSync: desired == applied}
}

type rolloutFixture struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	pub   *Service
	acks  *fakeAcks
	mu    sync.Mutex
	now   time.Time
	owner apiv1.Actor
	nodes []string
}

func (f *rolloutFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *rolloutFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func newRolloutFixture(t *testing.T, nodes int) *rolloutFixture {
	t.Helper()
	f := &rolloutFixture{t: t, ctx: context.Background(), now: t0, acks: &fakeAcks{seq: ^uint64(0), acks: map[string]NodeAck{}},
		owner: apiv1.Actor{Kind: apiv1.ActorUser, ID: vid(apiv1.PrefixUser, 1)}}
	st, err := store.Open(f.ctx, filepath.Join(t.TempDir(), store.FileName), store.Options{Now: f.clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.pub = New(auth.Static(st), Options{Acks: f.acks, Now: f.clock})
	f.put(apiv1.ResourceSite, vid(apiv1.PrefixSite, 1), map[string]any{"id": vid(apiv1.PrefixSite, 1), "name": "sfo"})
	for i := 1; i <= nodes; i++ {
		nid := vid(apiv1.PrefixNode, i)
		f.nodes = append(f.nodes, nid)
		f.put(apiv1.ResourceNode, nid, apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: nid, Name: strings.Repeat("n", i),
			Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, SiteID: vid(apiv1.PrefixSite, 1),
			Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}})
	}
	return f
}

func (f *rolloutFixture) put(kind apiv1.ResourceKind, rid string, doc any) {
	f.t.Helper()
	b, _ := json.Marshal(doc)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(kind, rid, b, store.Change{Actor: f.owner, Summary: "fixture"})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func proxyRequest(name string, domains []string, nodes []string) apiv1.ServiceRequest {
	return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: name, Domains: domains,
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
			{Name: "o", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.test"}}},
		Targets: apiv1.ServiceTargets{NodeIDs: nodes}}
}

// delivered returns the revision of sv each fixture node receives.
func (f *rolloutFixture) delivered(svcID string) map[string]uint64 {
	f.t.Helper()
	out := map[string]uint64{}
	err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		ro, err := ReadRollouts(r)
		if err != nil {
			return err
		}
		sv, err := loadService(r, svcID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		nodes, err := readNodes(r)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			for _, ns := range NodeServicesWith([]apiv1.Service{sv}, n, nil, ro, nil) {
				out[n.ID] = ns.Revision
			}
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *rolloutFixture) step() apiv1.ServiceRollout {
	f.t.Helper()
	if err := f.pub.StepRollouts(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	return apiv1.ServiceRollout{}
}

func (f *rolloutFixture) rollout(svc string) apiv1.ServiceRollout {
	f.t.Helper()
	ro, err := f.pub.GetRollout(f.ctx, svc)
	if err != nil {
		f.t.Fatal(err)
	}
	return ro
}

func (f *rolloutFixture) draft(svc string, spec apiv1.ServiceRequest) apiv1.ServiceDraft {
	f.t.Helper()
	d, err := f.pub.CreateDraft(f.ctx, f.owner, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svc, Spec: &spec})
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func TestPlanNodes(t *testing.T) {
	var nodes []apiv1.NodeIdentity
	var ids []string
	for i := 1; i <= 10; i++ {
		n := apiv1.NodeIdentity{ID: vid(apiv1.PrefixNode, i), Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleEdge}}
		nodes, ids = append(nodes, n), append(ids, n.ID)
	}
	next := apiv1.Service{ID: vid(apiv1.PrefixService, 1), Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy},
		Targets: apiv1.ServiceTargets{NodeIDs: ids[:9]}}
	prev := next
	prev.Targets = apiv1.ServiceTargets{NodeIDs: ids[1:]} // node 10 only before, node 1 only after
	st := apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{NodeIDs: []string{ids[7]}}, {Percent: 30}, {Percent: 100}}}
	plan := planNodes(nodes, nil, nil, &prev, next, st)
	if len(plan) != 10 || plan[0].NodeID != ids[7] || plan[0].Stage != 0 {
		t.Fatalf("plan: %+v", plan)
	}
	stages := map[int]int{}
	for _, p := range plan {
		stages[p.Stage]++
	}
	// 30% of 10 = positions 0-2: the canary plus two more in stage 1.
	if stages[0] != 1 || stages[1] != 2 || stages[2] != 7 {
		t.Fatalf("stage sizes: %v", stages)
	}
}

// TestStagedRollout: a draft is previewed and rolled out in two stages;
// nodes of the unreleased stage keep the previous spec (partial
// deployment); a stage advances only once every released node
// acknowledged the new revision; an apply failure pauses the rollout;
// direct edits are refused meanwhile; completion and rollback restore
// every node to one spec.
func TestStagedRollout(t *testing.T) {
	f := newRolloutFixture(t, 4)
	sv, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("media", []string{"a.example.test"}, f.nodes))
	if err != nil {
		t.Fatal(err)
	}
	v2 := proxyRequest("media", []string{"a.example.test", "b.example.test"}, f.nodes)
	d := f.draft(sv.ID, v2)
	pv, err := f.pub.PreviewDraft(f.ctx, d.ID)
	if err != nil || !pv.Valid || len(pv.Changes) != 1 || pv.Changes[0] != "domains" || pv.Summary.Update != 4 || len(pv.Targets) != 4 {
		t.Fatalf("preview: %v %+v", err, pv)
	}
	ro, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest,
		Strategy: apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{Percent: 25}, {Percent: 100}}, StageTimeoutSeconds: 60}})
	if err != nil {
		t.Fatal(err)
	}
	// No snapshot acknowledged yet: the released node counts as disconnected.
	if ro.FromRevision != 1 || ro.ToRevision != 2 || ro.State != apiv1.RolloutRunning || ro.Progress.Pending != 3 || ro.Progress.Disconnected != 1 {
		t.Fatalf("started: %+v", ro)
	}
	if _, err := f.pub.GetDraft(f.ctx, d.ID); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("draft not consumed: %v", err)
	}
	n := f.nodes
	if got := f.delivered(sv.ID); got[n[0]] != 2 || got[n[1]] != 1 || got[n[2]] != 1 || got[n[3]] != 1 {
		t.Fatalf("partial deployment: %v", got)
	}
	// Direct edits are refused while nodes are split between specs.
	if _, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, 2, proxyRequest("media", []string{"c.example.test"}, f.nodes)); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("direct update mid-rollout: %v", err)
	}
	for _, id := range n {
		f.acks.set(id, 1, 1, apiv1.ConnOnline, "")
	}
	f.acks.set(n[0], 2, 1, apiv1.ConnOnline, "")
	f.step()
	if ro = f.rollout(sv.ID); ro.Stage != 0 || ro.Nodes[0].Status != apiv1.NodeApplying {
		t.Fatalf("advanced before the ack: %+v", ro)
	}
	// Stale acks (snapshots not rebuilt since the write) never count.
	f.acks.set(n[0], 2, 2, apiv1.ConnOnline, "")
	f.acks.mu.Lock()
	f.acks.seq = 0
	f.acks.mu.Unlock()
	f.step()
	if ro = f.rollout(sv.ID); ro.Stage != 0 || ro.Progress.Applied != 0 {
		t.Fatalf("stale acks counted: %+v", ro)
	}
	f.acks.mu.Lock()
	f.acks.seq = ^uint64(0)
	f.acks.mu.Unlock()
	f.step()
	if ro = f.rollout(sv.ID); ro.Stage != 1 || ro.State != apiv1.RolloutRunning {
		t.Fatalf("stage 2 not released: %+v", ro)
	}
	if got := f.delivered(sv.ID); got[n[1]] != 2 || got[n[3]] != 2 {
		t.Fatalf("stage 2 delivery: %v", got)
	}
	// One node rejects the snapshot: paused (max_failed_nodes 0).
	f.acks.set(n[1], 2, 2, apiv1.ConnOnline, "")
	f.acks.set(n[2], 2, 1, apiv1.ConnOnline, "snapshot invalid: disk full")
	f.acks.set(n[3], 2, 2, apiv1.ConnOnline, "")
	f.step()
	if ro = f.rollout(sv.ID); ro.State != apiv1.RolloutPaused || !strings.Contains(ro.Message, "disk full") || ro.Progress.Failed != 1 {
		t.Fatalf("not paused on failure: %+v", ro)
	}
	f.step() // paused rollouts stay paused
	if ro = f.rollout(sv.ID); ro.State != apiv1.RolloutPaused {
		t.Fatalf("paused rollout moved: %+v", ro)
	}
	if ro, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionResume); err != nil || ro.State != apiv1.RolloutRunning {
		t.Fatalf("resume: %v %+v", err, ro)
	}
	f.acks.set(n[2], 2, 2, apiv1.ConnOnline, "")
	f.step()
	if ro = f.rollout(sv.ID); ro.State != apiv1.RolloutCompleted || ro.Progress.Applied != 4 || ro.FinishedAt == nil {
		t.Fatalf("not completed: %+v", ro)
	}
	// Rollback of the completed rollout restores revision 1's spec as 3.
	if ro, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionRollback); err != nil || ro.State != apiv1.RolloutRolledBack ||
		ro.RollbackRevision != 3 {
		t.Fatalf("rollback: %v %+v", err, ro)
	}
	cur, _ := f.pub.GetService(f.ctx, sv.ID)
	if cur.Revision != 3 || len(cur.Domains) != 1 || cur.Domains[0] != "a.example.test" {
		t.Fatalf("rolled back service: %+v", cur)
	}
	if got := f.delivered(sv.ID); got[n[0]] != 3 || got[n[3]] != 3 {
		t.Fatalf("rollback delivery: %v", got)
	}
	if ro.Progress.Applying != 4 {
		t.Fatalf("rollback progress tracks the restored revision: %+v", ro.Progress)
	}
	if _, err := f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionRollback); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("second rollback: %v", err)
	}
	// Direct edits work again.
	if _, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, 3, proxyRequest("media", []string{"c.example.test"}, f.nodes)); err != nil {
		t.Fatal(err)
	}
}

// TestRolloutTimeoutsAndDisconnected: with "skip", disconnected nodes do
// not hold a stage back; with "wait" they do until the stage times out;
// applying nodes past the timeout fail the stage; max_failed_nodes
// tolerates some; a manual rollout waits for advance; bake delays the next
// stage; mid-rollout rollback restores the previous spec everywhere and
// unpublishing removes the rollout.
func TestRolloutTimeoutsAndDisconnected(t *testing.T) {
	f := newRolloutFixture(t, 3)
	n := f.nodes
	sv, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("media", []string{"a.example.test"}, n))
	if err != nil {
		t.Fatal(err)
	}
	start := func(rev uint64, domain string, st apiv1.RolloutStrategy) apiv1.ServiceRollout {
		t.Helper()
		d := f.draft(sv.ID, proxyRequest("media", []string{domain}, n))
		ro, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: st})
		if err != nil || ro.ToRevision != rev {
			t.Fatalf("start: %v %+v", err, ro)
		}
		return ro
	}
	// Skip: node 3 disconnected does not hold the single stage back.
	start(2, "b.example.test", apiv1.RolloutStrategy{})
	f.acks.set(n[0], 2, 2, apiv1.ConnOnline, "")
	f.acks.set(n[1], 2, 2, apiv1.ConnOnline, "")
	f.acks.set(n[2], 2, 1, apiv1.ConnOffline, "")
	f.step()
	ro := f.rollout(sv.ID)
	if ro.State != apiv1.RolloutCompleted || ro.Progress.Disconnected != 1 || ro.Nodes[2].Status != apiv1.NodeDisconnected {
		t.Fatalf("skip: %+v", ro)
	}
	// It reconnects and applies: drift healed, reported applied.
	f.acks.set(n[2], 2, 2, apiv1.ConnOnline, "")
	if ro = f.rollout(sv.ID); ro.Progress.Applied != 3 {
		t.Fatalf("reconnected node: %+v", ro.Progress)
	}

	// Wait: the disconnected node holds the stage until the timeout, then
	// fails it (max_failed_nodes 0 → paused).
	start(3, "c.example.test", apiv1.RolloutStrategy{Disconnected: apiv1.DisconnectedWait, StageTimeoutSeconds: 60})
	f.acks.set(n[0], 3, 3, apiv1.ConnOnline, "")
	f.acks.set(n[1], 3, 3, apiv1.ConnOnline, "")
	f.acks.set(n[2], 3, 2, apiv1.ConnStale, "")
	f.step()
	if ro = f.rollout(sv.ID); ro.State != apiv1.RolloutRunning {
		t.Fatalf("wait: %+v", ro)
	}
	f.advance(61 * time.Second)
	f.step()
	if ro = f.rollout(sv.ID); ro.State != apiv1.RolloutPaused || !strings.Contains(ro.Message, "disconnected") {
		t.Fatalf("wait timeout: %+v", ro)
	}
	// Operator override: advance completes the (single-stage) rollout.
	if ro, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionAdvance); err != nil || ro.State != apiv1.RolloutCompleted {
		t.Fatalf("advance: %v %+v", err, ro)
	}

	// Manual, bake and timeout tolerance over three stages.
	ro = start(4, "d.example.test", apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{NodeIDs: []string{n[2]}}, {Percent: 67}, {Percent: 100}},
		Manual: true, StageTimeoutSeconds: 60, MaxFailedNodes: 1})
	if ro.Nodes[0].NodeID != n[2] || ro.Nodes[0].Stage != 0 {
		t.Fatalf("canary first: %+v", ro.Nodes)
	}
	f.acks.set(n[2], 4, 4, apiv1.ConnOnline, "")
	f.step()
	if ro = f.rollout(sv.ID); ro.Stage != 0 || ro.StageCompleteAt == nil || !strings.Contains(ro.Message, "waiting for advance") {
		t.Fatalf("manual: %+v", ro)
	}
	if ro, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionAdvance); err != nil || ro.Stage != 1 {
		t.Fatalf("manual advance: %v %+v", err, ro)
	}
	// Node 1 never applies: after the timeout it fails, which one
	// tolerated failure allows; the stage is complete.
	f.acks.set(n[0], 4, 3, apiv1.ConnOnline, "")
	f.acks.set(n[1], 4, 4, apiv1.ConnOnline, "")
	f.advance(61 * time.Second)
	f.step()
	if ro = f.rollout(sv.ID); ro.State != apiv1.RolloutRunning || ro.Nodes[1].Status != apiv1.NodeFailed || ro.StageCompleteAt == nil {
		t.Fatalf("tolerated failure: %+v", ro)
	}
	// Mid-rollout rollback: every node back on revision 3's spec.
	if ro, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionRollback); err != nil || ro.RollbackRevision != 5 {
		t.Fatalf("rollback: %v %+v", err, ro)
	}
	cur, _ := f.pub.GetService(f.ctx, sv.ID)
	if cur.Domains[0] != "c.example.test" {
		t.Fatalf("restored: %+v", cur.Domains)
	}
	if got := f.delivered(sv.ID); got[n[0]] != 5 || got[n[1]] != 5 || got[n[2]] != 5 {
		t.Fatalf("rollback delivery: %v", got)
	}

	// A new service rolled out then rolled back is unpublished.
	d, err := f.pub.CreateDraft(f.ctx, f.owner, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest,
		Spec: ptr(proxyRequest("fresh", []string{"fresh.example.test"}, n))})
	if err != nil {
		t.Fatal(err)
	}
	ro, err = f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest,
		Strategy: apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{Percent: 33}, {Percent: 100}}}})
	if err != nil || ro.FromRevision != 0 || ro.ToRevision != 1 {
		t.Fatalf("new service rollout: %v %+v", err, ro)
	}
	if got := f.delivered(d.ServiceID); len(got) != 1 {
		t.Fatalf("new service partial delivery: %v", got)
	}
	if _, err = f.pub.ActOnRollout(f.ctx, f.owner, d.ServiceID, ro.Revision, ActionRollback); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pub.GetService(f.ctx, d.ServiceID); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("rolled back new service still published: %v", err)
	}
	// Unpublishing mid-rollout removes the rollout with the service.
	start(6, "e.example.test", apiv1.RolloutStrategy{Manual: true, Stages: []apiv1.RolloutStage{{Percent: 34}, {Percent: 100}}})
	cur, _ = f.pub.GetService(f.ctx, sv.ID)
	if err := f.pub.DeleteService(f.ctx, f.owner, sv.ID, cur.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pub.GetRollout(f.ctx, sv.ID); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("rollout survived unpublish: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

// vid is a valid fixed ID (the last suffix character carries no padding
// bits).
func vid(prefix string, n int) string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	return prefix + "_" + strings.Repeat("0", 24) + string(alphabet[n/8]) + string(alphabet[(n%8)*4])
}

// TestDraftValidation: problems are listed in the preview and block the
// rollout: structural errors, missing references, binding conflicts,
// stale bases, no-op drafts, and zone routes the change would break.
func TestDraftValidation(t *testing.T) {
	f := newRolloutFixture(t, 2)
	n := f.nodes
	other, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("other", []string{"taken.example.test"}, n))
	if err != nil {
		t.Fatal(err)
	}
	_ = other
	sv, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("media", []string{"a.example.test"}, n))
	if err != nil {
		t.Fatal(err)
	}
	check := func(spec apiv1.ServiceRequest, code apiv1.Code, field string) {
		t.Helper()
		d := f.draft(sv.ID, spec)
		pv, err := f.pub.PreviewDraft(f.ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		if pv.Valid || len(pv.Problems) == 0 || pv.Problems[0].Code != code || pv.Problems[0].Field != field {
			t.Fatalf("preview problems: %+v (want %s %s)", pv.Problems, code, field)
		}
		_, err = f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest})
		if err == nil {
			t.Fatalf("invalid draft rolled out: %+v", pv.Problems)
		}
		if e := err.(*apiv1.Error); e.Field != field {
			t.Fatalf("rollout error field: %v", err)
		}
		f.pub.DeleteDraft(f.ctx, f.owner, d.ID, d.Revision)
	}
	check(proxyRequest("media", nil, n), apiv1.CodeInvalidArgument, "domains")
	check(proxyRequest("media", []string{"taken.example.test"}, n), apiv1.CodeAlreadyExists, "domains[0]")
	missing := proxyRequest("media", []string{"a.example.test"}, n)
	missing.Targets.SiteIDs = []string{vid(apiv1.PrefixSite, 9)}
	check(missing, apiv1.CodeFailedPrecondition, "targets.site_ids[0]")
	check(proxyRequest("media", []string{"a.example.test"}, n), apiv1.CodeFailedPrecondition, "") // no change

	// Stale: the service changed after the draft was made.
	d := f.draft(sv.ID, proxyRequest("media", []string{"z.example.test"}, n))
	if _, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, 1, proxyRequest("media", []string{"y.example.test"}, n)); err != nil {
		t.Fatal(err)
	}
	if pv, _ := f.pub.PreviewDraft(f.ctx, d.ID); !pv.Stale || pv.Valid {
		t.Fatalf("stale: %+v", pv)
	}
	if _, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest}); apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		t.Fatalf("stale rollout: %v", err)
	}
	if d, err = f.pub.UpdateDraft(f.ctx, f.owner, d.ID, d.Revision, apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, BaseRevision: 2}); err != nil {
		t.Fatal(err)
	}
	if pv, _ := f.pub.PreviewDraft(f.ctx, d.ID); !pv.Valid {
		t.Fatalf("rebased: %+v", pv)
	}

	// Zone routes (card 13): a share service routed in site 1.
	share := vid(apiv1.PrefixShare, 1)
	f.put(apiv1.ResourceShare, share, map[string]any{"id": share, "name": "web"})
	for _, nid := range n {
		f.put(apiv1.ResourceShareMember, apiv1.ShareMemberID(nid, share), apiv1.ShareMember{NodeID: nid, ShareID: share, Path: "/srv/web"})
	}
	web := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "web", Domains: []string{"web.example.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: share},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{vid(apiv1.PrefixSite, 1)}}}
	wsv, err := f.pub.CreateService(f.ctx, f.owner, web)
	if err != nil {
		t.Fatal(err)
	}
	zone := vid(apiv1.PrefixZone, 1)
	f.put(apiv1.ResourceZone, zone, apiv1.ZoneRoute{ID: zone, ServiceID: wsv.ID, SiteID: vid(apiv1.PrefixSite, 1), Hostname: "dl.example.test"})
	sv = wsv
	toProxy := proxyRequest("web", []string{"web.example.test"}, n)
	check(toProxy, apiv1.CodeFailedPrecondition, "origin.kind")
	away := web
	away.Targets = apiv1.ServiceTargets{NodeIDs: []string{vid(apiv1.PrefixNode, 9)}}
	check(away, apiv1.CodeFailedPrecondition, "targets.node_ids[0]") // missing node first
	away.Targets = apiv1.ServiceTargets{ExcludeNodeIDs: n, SiteIDs: []string{vid(apiv1.PrefixSite, 1)}}
	check(away, apiv1.CodeFailedPrecondition, "targets")
	// A harmless change to the routed service is valid.
	ok := web
	ok.IndexDocument = "index.html"
	dd := f.draft(wsv.ID, ok)
	if pv, _ := f.pub.PreviewDraft(f.ctx, dd.ID); !pv.Valid || pv.Summary.Update != 2 {
		t.Fatalf("routed change: %+v", pv)
	}
	// A proxy service routed by a zone (card PG4) stays editable: only
	// switching a routed share service to a proxy origin is refused.
	pzone := vid(apiv1.PrefixZone, 2)
	f.put(apiv1.ResourceZone, pzone, apiv1.ZoneRoute{ID: pzone, ServiceID: other.ID, SiteID: vid(apiv1.PrefixSite, 1), Hostname: "other.example.test"})
	edited := proxyRequest("other", []string{"taken.example.test"}, n)
	edited.Description = "routed proxy service"
	pd := f.draft(other.ID, edited)
	if pv, _ := f.pub.PreviewDraft(f.ctx, pd.ID); !pv.Valid {
		t.Fatalf("routed proxy change: %+v", pv.Problems)
	}
}

// TestPreviewRolloutIsThePlan (card PG5): the rollout dry run stores
// nothing and lists exactly the node plan StartRollout then freezes, for
// the console's plan presets and a named canary; a draft StartRollout
// would refuse is reported as blocked, an invalid strategy as an error.
func TestPreviewRolloutIsThePlan(t *testing.T) {
	f := newRolloutFixture(t, 12)
	n := f.nodes
	sv, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("media", []string{"a.example.test"}, n))
	if err != nil {
		t.Fatal(err)
	}
	stages := func(p ...int) []apiv1.RolloutStage {
		var out []apiv1.RolloutStage
		for _, x := range p {
			out = append(out, apiv1.RolloutStage{Percent: x})
		}
		return out
	}
	canary := stages(10, 50, 100)
	canary[0].NodeIDs = []string{n[6]}
	cases := []struct {
		name  string
		st    apiv1.RolloutStrategy
		sizes []int
	}{
		{"canary", apiv1.RolloutStrategy{Stages: canary, BakeSeconds: 60, MaxFailedNodes: 1}, []int{2, 4, 6}},
		{"two stage", apiv1.RolloutStrategy{Stages: stages(25, 100), Manual: true}, []int{3, 9}},
		{"all at once", apiv1.RolloutStrategy{}, []int{12}},
		{"custom", apiv1.RolloutStrategy{Stages: stages(1, 34, 99, 100)}, []int{1, 4, 7, 0}},
	}
	for i, c := range cases {
		d := f.draft(sv.ID, proxyRequest("media", []string{"a.example.test", strings.Repeat("b", i+1) + ".example.test"}, n))
		plan, err := f.pub.PreviewRollout(f.ctx, d.ID, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: c.st})
		if err != nil || !plan.Valid || plan.Blocked != "" || plan.Validate() != nil {
			t.Fatalf("%s: preview %v %+v", c.name, err, plan)
		}
		if plan.DraftRevision != d.Revision || plan.FromRevision != sv.Revision || plan.ToRevision != sv.Revision+1 || len(plan.Nodes) != 12 {
			t.Fatalf("%s: plan header %+v", c.name, plan)
		}
		cum := 0
		for s, want := range c.sizes {
			cum += want
			if plan.Stages[s].Nodes != want || plan.Stages[s].Cumulative != cum {
				t.Fatalf("%s: stage %d %+v, want %d", c.name, s, plan.Stages[s], want)
			}
		}
		if c.name == "canary" && (plan.Nodes[0].NodeID != n[6] || !plan.Nodes[0].Named || plan.Nodes[0].Stage != 0 || plan.Nodes[1].Named) {
			t.Fatalf("canary first: %+v", plan.Nodes[:2])
		}
		if plan.Nodes[0].Name == "" || plan.Nodes[0].SiteID != vid(apiv1.PrefixSite, 1) {
			t.Fatalf("%s: node labels %+v", c.name, plan.Nodes[0])
		}
		// Nothing was written: the draft, service and rollout are unchanged.
		if dd, _ := f.pub.GetDraft(f.ctx, d.ID); dd.Revision != d.Revision {
			t.Fatalf("%s: draft written by preview", c.name)
		}
		if cur, _ := f.pub.GetService(f.ctx, sv.ID); cur.Revision != sv.Revision {
			t.Fatalf("%s: service written by preview", c.name)
		}
		ro, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: c.st})
		if err != nil {
			t.Fatal(err)
		}
		if len(ro.Nodes) != len(plan.Nodes) || ro.ToRevision != plan.ToRevision || ro.FromRevision != plan.FromRevision {
			t.Fatalf("%s: rollout %+v vs plan %+v", c.name, ro, plan)
		}
		for j, rn := range ro.Nodes {
			if rn.NodeID != plan.Nodes[j].NodeID || rn.Stage != plan.Nodes[j].Stage {
				t.Fatalf("%s: node %d: rollout %+v, preview %+v", c.name, j, rn, plan.Nodes[j])
			}
		}
		if len(ro.Strategy.Stages) != len(plan.Strategy.Stages) || ro.Strategy.StageTimeoutSeconds != plan.Strategy.StageTimeoutSeconds {
			t.Fatalf("%s: normalized strategy differs: %+v vs %+v", c.name, ro.Strategy, plan.Strategy)
		}
		// Roll back so the next case can start; rollback is a new revision.
		if ro, err = f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionRollback); err != nil || ro.RollbackRevision != ro.ToRevision+1 {
			t.Fatalf("%s: rollback %v %+v", c.name, err, ro)
		}
		if sv, err = f.pub.GetService(f.ctx, sv.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Blocked: a draft with no change still gets a plan, but is not valid.
	d := f.draft(sv.ID, proxyRequest("media", []string{"a.example.test"}, n))
	plan, err := f.pub.PreviewRollout(f.ctx, d.ID, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest})
	if err != nil || plan.Valid || !strings.Contains(plan.Blocked, "no change") || len(plan.Nodes) != 12 {
		t.Fatalf("blocked: %v %+v", err, plan)
	}
	if _, err := f.pub.PreviewRollout(f.ctx, d.ID, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest,
		Strategy: apiv1.RolloutStrategy{Stages: stages(50)}}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("invalid strategy: %v", err)
	}
	if _, err := f.pub.PreviewRollout(f.ctx, vid(apiv1.PrefixDraft, 99), apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest}); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("missing draft: %v", err)
	}
}

// The service list says which services have a rollout, so a client need
// not ask for one (404) per service that was published directly.
func TestRolloutIDs(t *testing.T) {
	f := newRolloutFixture(t, 2)
	direct, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("direct", []string{"a.example.test"}, f.nodes))
	if err != nil {
		t.Fatal(err)
	}
	rolled, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("rolled", []string{"b.example.test"}, f.nodes))
	if err != nil {
		t.Fatal(err)
	}
	svcs := []apiv1.Service{direct, rolled}
	ids, err := f.pub.RolloutIDs(f.ctx, svcs)
	if err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("no rollout yet: %v %v", err, ids)
	}
	// Never null on the wire: an empty object means "none of them", an
	// absent field an older controller.
	if b, _ := json.Marshal(apiv1.ServicePage{Rollouts: ids}); !strings.Contains(string(b), `"rollouts":{}`) {
		t.Fatalf("page: %s", b)
	}
	if _, err := f.pub.GetRollout(f.ctx, direct.ID); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("rollout of a directly published service: %v", err)
	}
	d := f.draft(rolled.ID, proxyRequest("rolled", []string{"b.example.test", "c.example.test"}, f.nodes))
	ro, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest})
	if err != nil {
		t.Fatal(err)
	}
	ids, err = f.pub.RolloutIDs(f.ctx, svcs)
	if err != nil || len(ids) != 1 || ids[rolled.ID] != ro.ID {
		t.Fatalf("after a rollout: %v %v, want %s", err, ids, ro.ID)
	}
}
