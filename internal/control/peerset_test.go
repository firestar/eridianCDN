package control

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/store"
)

// resolvedShares returns s's memberships with peer-set peers filled in
// from the controller's current peer sets (as an agent would see them).
func resolvedShares(svc *Service, s apiv1.ClusterSnapshot) []apiv1.NodeShare {
	svc.mu.Lock()
	ups := svc.peerUpdatesLocked(&s, nil)
	svc.mu.Unlock()
	out := slices.Clone(s.Shares)
	for i := range out {
		if !out[i].PeerSet {
			continue
		}
		out[i].Peers = []apiv1.SharePeer{}
		for _, u := range ups {
			if u.ShareID != out[i].ShareID {
				continue
			}
			for _, p := range u.Peers {
				if p.NodeID != s.NodeID {
					out[i].Peers = append(out[i].Peers, p)
				}
			}
		}
	}
	return out
}

// shareOf creates a share with the given nodes as members.
func (f *fixture) shareOf(role apiv1.ShareRole, nodes ...apiv1.NodeIdentity) string {
	f.t.Helper()
	share := apiv1.NewID(apiv1.PrefixShare)
	err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		b, _ := json.Marshal(apiv1.Share{Schema: apiv1.SchemaShare, ID: share, Name: "web", Policy: apiv1.DefaultSharePolicy()})
		if _, err := tx.Create(apiv1.ResourceShare, share, b, store.Change{Actor: f.owner}); err != nil {
			return err
		}
		for _, n := range nodes {
			b, _ := json.Marshal(apiv1.ShareMember{Schema: apiv1.SchemaShareMember, ShareID: share, NodeID: n.ID,
				Role: role, Path: "/srv/web", OS: "linux"})
			if _, err := tx.Create(apiv1.ResourceShareMember, apiv1.ShareMemberID(n.ID, share), b, store.Change{Actor: f.owner}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	return share
}

// peerHolder applies PeerSetUpdates like an agent and acknowledges them.
type peerHolder struct {
	t    *testing.T
	acks map[string]apiv1.PeerSetAck
	sets map[string]map[string]apiv1.SharePeer
}

func newPeerHolder(t *testing.T) *peerHolder {
	return &peerHolder{t: t, acks: map[string]apiv1.PeerSetAck{}, sets: map[string]map[string]apiv1.SharePeer{}}
}

func (h *peerHolder) apply(us []apiv1.PeerSetUpdate) {
	h.t.Helper()
	for _, u := range us {
		if err := u.Validate(); err != nil {
			h.t.Fatalf("invalid update: %v", err)
		}
		set := h.sets[u.ShareID]
		if u.Full || set == nil {
			set = map[string]apiv1.SharePeer{}
		}
		for _, p := range u.Peers {
			set[p.NodeID] = p
		}
		for _, id := range u.Removed {
			delete(set, id)
		}
		var peers []apiv1.SharePeer
		for _, p := range set {
			peers = append(peers, p)
		}
		if got := apiv1.PeerSetHash(peers); got != u.Hash {
			h.t.Fatalf("peer set hash after update %+v: %s, want %s", u, got, u.Hash)
		}
		h.sets[u.ShareID] = set
		h.acks[u.ShareID] = apiv1.PeerSetAck{ShareID: u.ShareID, Epoch: u.Epoch, Revision: u.Revision, Hash: u.Hash}
	}
}

func (h *peerHolder) list() []apiv1.PeerSetAck {
	var out []apiv1.PeerSetAck
	for _, a := range h.acks {
		out = append(out, a)
	}
	return out
}

// TestPeerSetDeltas (card 40 follow-up): a peer-set agent gets its
// memberships without inline peers and the share's peer set beside the
// snapshot; a share-mate going offline moves no peer-set agent's snapshot
// revision and reaches it as a one-entry delta, while inline agents keep
// the previous behaviour. After a controller restart an unchanged set is
// confirmed without re-sending it and no revision moves.
func TestPeerSetDeltas(t *testing.T) {
	f := newFixture(t)
	_, n1 := f.node("ps-01")
	_, n2 := f.node("in-02")
	_, n3 := f.node("ps-03")
	share := f.shareOf(apiv1.ShareReadWrite, n1, n2, n3)
	h := newPeerHolder(t)
	var seq1, seq2, seq3 uint64
	ex := func(n apiv1.NodeIdentity, seq *uint64, applied uint64, peerSets bool) apiv1.ControlResponse {
		t.Helper()
		*seq++
		hb := heartbeat(n, "boot-"+n.ID[len(n.ID)-8:], *seq, applied)
		if peerSets {
			hb.Capabilities = []string{apiv1.CapabilityPeerSets}
			if n.ID == n1.ID {
				hb.PeerSets = h.list()
			}
		}
		if err := hb.Validate(); err != nil {
			t.Fatal(err)
		}
		resp, err := f.svc.Exchange(f.ctx, n, hb)
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Validate(); err != nil {
			t.Fatalf("invalid response: %v", err)
		}
		return resp
	}
	// Everyone online; n2 is an older agent (no capability).
	ex(n2, &seq2, 0, false)
	ex(n3, &seq3, 0, true)
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	r := ex(n1, &seq1, 0, true)
	if err := f.svc.Reconcile(f.ctx); err != nil { // n1 online
		t.Fatal(err)
	}
	r = ex(n1, &seq1, 0, true)
	if r.Snapshot == nil || len(r.Snapshot.Shares) != 1 || !r.Snapshot.Shares[0].PeerSet || len(r.Snapshot.Shares[0].Peers) != 0 {
		t.Fatalf("peer-set snapshot: %+v", r.Snapshot)
	}
	if len(r.PeerSets) != 1 || !r.PeerSets[0].Full || len(r.PeerSets[0].Peers) != 3 {
		t.Fatalf("full peer set: %+v", r.PeerSets)
	}
	h.apply(r.PeerSets)
	for _, p := range h.sets[share] {
		if p.Lost {
			t.Fatalf("online member lost: %+v", p)
		}
	}
	rev1 := r.Revision
	if r = ex(n1, &seq1, rev1, true); r.Snapshot != nil || len(r.PeerSets) != 0 {
		t.Fatalf("current agent got %+v", r)
	}
	if s, _ := f.svc.Snapshot(n2.ID); s.Shares[0].PeerSet || len(s.Shares[0].Peers) != 2 {
		t.Fatalf("inline snapshot: %+v", s.Shares)
	}
	before2, _ := f.svc.Snapshot(n2.ID)
	psRev, _ := f.svc.PeerSetRevision(share)

	// n3 goes offline.
	f.clock.Advance(6 * time.Minute)
	ex(n1, &seq1, rev1, true)
	ex(n2, &seq2, before2.Revision, false)
	if err := f.svc.CheckLiveness(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.svc.Snapshot(n1.ID); s.Revision != rev1 {
		t.Fatalf("peer-set snapshot revision moved %d -> %d", rev1, s.Revision)
	}
	after2, _ := f.svc.Snapshot(n2.ID)
	if after2.Revision == before2.Revision {
		t.Fatal("inline snapshot did not change with a share-mate's liveness")
	}
	if got, _ := f.svc.PeerSetRevision(share); got != psRev+1 {
		t.Fatalf("peer set revision %d -> %d", psRev, got)
	}
	r = ex(n1, &seq1, rev1, true)
	if r.Snapshot != nil || len(r.PeerSets) != 1 || r.PeerSets[0].Full || len(r.PeerSets[0].Peers) != 1 ||
		r.PeerSets[0].Peers[0].NodeID != n3.ID || !r.PeerSets[0].Peers[0].Lost {
		t.Fatalf("liveness delta: %+v", r.PeerSets)
	}
	h.apply(r.PeerSets)

	// Controller restart: same content, no revision moves; the persisted
	// peer set keeps its epoch and revision, so the agent is current.
	epoch, psRev2 := r.PeerSets[0].Epoch, r.PeerSets[0].Revision
	f.stop()
	if err := f.svc.flush(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.startController("127.0.0.1:0")
	if s, _ := f.svc.Snapshot(n1.ID); s.Revision != rev1 {
		t.Fatalf("peer-set node revision after restart %d, want %d", s.Revision, rev1)
	}
	if s, _ := f.svc.Snapshot(n2.ID); s.Revision != after2.Revision || s.Shares[0].PeerSet {
		t.Fatalf("inline node after restart: rev %d want %d, %+v", s.Revision, after2.Revision, s.Shares)
	}
	if got, _ := f.svc.PeerSetRevision(share); got != psRev2 || epoch == f.svc.Boot() {
		t.Fatalf("peer set after restart: rev %d want %d, epoch %s (boot %s)", got, psRev2, epoch, f.svc.Boot())
	}
	if r = ex(n1, &seq1, rev1, true); r.Snapshot != nil || len(r.PeerSets) != 0 {
		t.Fatalf("after restart: %+v", r.PeerSets)
	}
	// An agent holding the set under another epoch with the same content
	// is confirmed without a re-send.
	f.svc.mu.Lock()
	snap1 := f.svc.nodes[n1.ID].snap
	got := f.svc.peerUpdatesLocked(snap1, []apiv1.PeerSetAck{{ShareID: share, Epoch: "boot-zzzzzzzz", Revision: 9, Hash: h.acks[share].Hash}})
	f.svc.mu.Unlock()
	if len(got) != 1 || got[0].Full || len(got[0].Peers) != 0 || got[0].Epoch != epoch || got[0].Revision != psRev2 {
		t.Fatalf("rebase from another epoch: %+v", got)
	}
	// An upgraded agent switches modes: one rebuild, inline peers gone.
	ex(n2, &seq2, after2.Revision, true)
	if err := f.svc.reconcileIfChanged(f.ctx); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.svc.Snapshot(n2.ID); !s.Shares[0].PeerSet || len(s.Shares[0].Peers) != 0 {
		t.Fatalf("upgraded agent snapshot: %+v", s.Shares)
	}
}

// TestPeerSetDeltaFallbacks: unknown, old-epoch or too-old revisions get
// the full set; removed members arrive in Removed.
func TestPeerSetDeltaFallbacks(t *testing.T) {
	f := newFixture(t)
	_, n1 := f.node("a-01")
	_, n2 := f.node("a-02")
	share := f.shareOf(apiv1.ShareReceiveOnly, n1, n2)
	hb := heartbeat(n1, "boot-aaaaaaaa", 1, 0)
	hb.Capabilities = []string{apiv1.CapabilityPeerSets}
	r, err := f.svc.Exchange(f.ctx, n1, hb)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.PeerSets) != 1 || !r.PeerSets[0].Full {
		t.Fatalf("first: %+v", r.PeerSets)
	}
	u := r.PeerSets[0]
	snap := r.Snapshot
	for name, ack := range map[string]apiv1.PeerSetAck{
		"other epoch":    {ShareID: share, Epoch: "boot-zzzzzzzz", Revision: u.Revision},
		"future rev":     {ShareID: share, Epoch: u.Epoch, Revision: u.Revision + 5},
		"zero":           {ShareID: share, Epoch: u.Epoch},
		"different hash": {ShareID: share, Epoch: "boot-zzzzzzzz", Revision: 1, Hash: "sha256:" + strings.Repeat("0", 64)},
		// A lineage rolled back (restore) reusing the revision number.
		"same rev, other content": {ShareID: share, Epoch: u.Epoch, Revision: u.Revision, Hash: "sha256:" + strings.Repeat("0", 64)},
	} {
		f.svc.mu.Lock()
		got := f.svc.peerUpdatesLocked(snap, []apiv1.PeerSetAck{ack})
		f.svc.mu.Unlock()
		if len(got) != 1 || !got[0].Full {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// Revoking n2 removes it by delta.
	if _, err := f.en.Revoke(f.ctx, f.owner, n2.ID, f.current(n2.ID).Revision); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.svc.mu.Lock()
	got := f.svc.peerUpdatesLocked(snap, []apiv1.PeerSetAck{{ShareID: share, Epoch: u.Epoch, Revision: u.Revision, Hash: u.Hash}})
	f.svc.mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("after revoke: %+v", got)
	}
	// Two members, one removed: a delta of half the set or more is sent
	// as the full set; either way n2 is gone.
	for _, p := range got[0].Peers {
		if p.NodeID == n2.ID {
			t.Fatalf("revoked member still listed: %+v", got[0])
		}
	}
	if !got[0].Full && !slices.Equal(got[0].Removed, []string{n2.ID}) {
		t.Fatalf("removal: %+v", got[0])
	}
}

// TestPeerSetDeltaAfterCrash (card 40 follow-up 2): an agent that missed
// the last peer-set change before the controller died, and a change made
// while it was down, still get a delta after the restart: the peer set's
// epoch, revision, fingerprints and change log are persisted with each
// rebuild (not at shutdown), so no flush is needed.
func TestPeerSetDeltaAfterCrash(t *testing.T) {
	f := newFixture(t)
	var ns []apiv1.NodeIdentity
	for _, name := range []string{"c-01", "c-02", "c-03", "c-04", "c-05"} {
		_, n := f.node(name)
		ns = append(ns, n)
	}
	share := f.shareOf(apiv1.ShareReadWrite, ns...)
	h := newPeerHolder(t)
	seq := make([]uint64, len(ns))
	ex := func(i int, acks bool) apiv1.ControlResponse {
		t.Helper()
		seq[i]++
		hb := heartbeat(ns[i], "boot-"+ns[i].ID[len(ns[i].ID)-8:], seq[i], 0)
		hb.Capabilities = []string{apiv1.CapabilityPeerSets}
		if acks {
			hb.PeerSets = h.list()
		}
		hb.WaitSeconds = 0
		resp, err := f.svc.Exchange(f.ctx, ns[i], hb)
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Validate(); err != nil {
			t.Fatalf("invalid response: %v", err)
		}
		return resp
	}
	for i := range ns {
		ex(i, false)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	r := ex(0, true)
	if len(r.PeerSets) != 1 || !r.PeerSets[0].Full || len(r.PeerSets[0].Peers) != 5 {
		t.Fatalf("full peer set: %+v", r.PeerSets)
	}
	h.apply(r.PeerSets)
	epoch, rev := r.PeerSets[0].Epoch, r.PeerSets[0].Revision

	// ns[2] goes offline; ns[0] heartbeats without its acknowledgments
	// (it does not apply the response) so it misses the delta.
	f.clock.Advance(6 * time.Minute)
	for _, i := range []int{0, 1, 3, 4} {
		ex(i, false)
	}
	if err := f.svc.CheckLiveness(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.svc.PeerSetRevision(share); got != rev+1 {
		t.Fatalf("peer set revision %d, want %d", got, rev+1)
	}
	var n int
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT revision FROM control_peer_sets WHERE share_id = ?`, share).Scan(&n)
	}); err != nil || uint64(n) != rev+1 {
		t.Fatalf("persisted revision %d (%v), want %d", n, err, rev+1)
	}
	// Controller down; ns[4] is revoked meanwhile.
	f.stop()
	if _, err := f.en.Revoke(f.ctx, f.owner, ns[4].ID, f.current(ns[4].ID).Revision); err != nil {
		t.Fatal(err)
	}
	f.startController("127.0.0.1:0")
	got, size := f.svc.PeerSetRevision(share)
	if got < rev+2 || size != 4 {
		t.Fatalf("peer set after restart: rev %d size %d, want >= %d, 4", got, size, rev+2)
	}
	r = ex(0, true)
	if len(r.PeerSets) != 1 || r.PeerSets[0].Full || r.PeerSets[0].Epoch != epoch || r.PeerSets[0].Revision != got {
		t.Fatalf("after crash: %+v", r.PeerSets)
	}
	u := r.PeerSets[0]
	if !slices.Equal(u.Removed, []string{ns[4].ID}) || !slices.ContainsFunc(u.Peers, func(p apiv1.SharePeer) bool { return p.NodeID == ns[2].ID && p.Lost }) {
		t.Fatalf("delta after crash: %+v", u)
	}
	h.apply(r.PeerSets) // checks the hash
	if r = ex(0, true); len(r.PeerSets) != 0 {
		t.Fatalf("after delta: %+v", r.PeerSets)
	}
	// The share's deletion drops its row.
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		for _, n := range ns {
			if _, err := tx.Delete(apiv1.ResourceShareMember, apiv1.ShareMemberID(n.ID, share), 1, store.Change{Actor: f.owner}); err != nil {
				return err
			}
		}
		_, err := tx.Delete(apiv1.ResourceShare, share, 1, store.Change{Actor: f.owner})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT COUNT(*) FROM control_peer_sets`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("rows after share deletion: %d (%v)", n, err)
	}
}

// TestPeerSetPersistedLogTrim: the persisted change log keeps the last
// peerLogPersist entries even when the cut falls inside a revision, and
// loads back with the floor raised (a row cut mid-revision was once
// discarded as inconsistent, re-sending full sets after a crash).
func TestPeerSetPersistedLogTrim(t *testing.T) {
	f := newFixture(t)
	_, n1 := f.node("t-01")
	_, n2 := f.node("t-02")
	share := f.shareOf(apiv1.ShareReadWrite, n1, n2)
	cur := f.svc.peerSets[share]
	ps := *cur
	ps.log, ps.floor = nil, 0
	for rev := uint64(1); rev <= 300; rev++ { // 600 entries, 2 per revision
		ps.log = append(ps.log, peerChange{rev, n1.ID}, peerChange{rev, n2.ID})
	}
	ps.log = append(ps.log, peerChange{301, n1.ID}) // odd count: cut lands inside revision 45
	ps.rev = 301
	plan := peerSetPlan{sets: map[string]*peerSet{share: &ps}, dirty: []string{share}}
	if err := f.st.Update(f.ctx, plan.persist(f.clock.Now())); err != nil {
		t.Fatal(err)
	}
	svc := New(auth.Static(f.st), testOptions(f.clock))
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error { return svc.loadPeerSets(f.ctx, r) }); err != nil {
		t.Fatal(err)
	}
	got := svc.peerSets[share]
	if got == nil || !got.loaded || got.rev != 301 || got.epoch != ps.epoch || len(got.fps) != 2 {
		t.Fatalf("loaded: %+v", got)
	}
	cut := len(ps.log) - peerLogPersist
	if got.floor != ps.log[cut-1].rev || got.log[0].rev != got.floor+1 || got.log[len(got.log)-1].rev != 301 || len(got.log) > peerLogPersist {
		t.Fatalf("floor %d, log %d..%d (%d entries)", got.floor, got.log[0].rev, got.log[len(got.log)-1].rev, len(got.log))
	}
}

// TestAgentPeerSetPersistence: an agent keeps its peer sets across
// restarts (consumers see the peers before the controller answers) and
// drops a persisted set whose content no longer matches its hash.
func TestAgentPeerSetPersistence(t *testing.T) {
	f := newFixture(t)
	c1, n1 := f.node("p-01")
	c2, n2 := f.node("p-02")
	f.shareOf(apiv1.ShareReadWrite, n1, n2)
	a1, a2 := f.agent(c1, "p-01"), f.agent(c2, "p-02")
	stop1 := run(t, a1)
	run(t, a2)
	hasPeer := func(a *Agent) bool {
		s, ok := a.Snapshot()
		return ok && len(s.Shares) == 1 && len(s.Shares[0].Peers) == 1 && s.Shares[0].Peers[0].NodeID == n2.ID
	}
	waitFor(t, "peer via peer set", func() bool { return hasPeer(a1) })
	if w, _ := a1.WireSnapshot(); len(w.Shares[0].Peers) != 0 || !w.Shares[0].PeerSet {
		t.Fatalf("wire snapshot carries peers: %+v", w.Shares)
	}
	stop1()
	if again := f.agent(c1, "p-01"); !hasPeer(again) {
		s, _ := again.Snapshot()
		t.Fatalf("restarted agent lost its peer set: %+v", s.Shares)
	}
	// Tamper with the persisted set: it is dropped on load.
	path := a1.Dir + "/" + peerSetsFile
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), `"read_write"`, `"receive_only"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	again := f.agent(c1, "p-01")
	if s, _ := again.Snapshot(); len(s.Shares) != 1 || len(s.Shares[0].Peers) != 0 {
		t.Fatalf("tampered peer set used: %+v", s.Shares)
	}
	run(t, again)
	waitFor(t, "peer set fetched again", func() bool { return hasPeer(again) })
}
