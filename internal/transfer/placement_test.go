package transfer

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/placement"
)

// placeCluster is one send_only origin and receive_only members of one
// site, every node serving its peer endpoints, with snapshots the test
// rewrites to change policy and member loss.
type placeCluster struct {
	t      *testing.T
	share  string
	site   string
	origin *node
	recv   []*node
	snaps  []*fakeSnap
	reps   []*Replicator
	pol    *apiv1.SharePlacement
	lost   map[string]bool
	zone   map[string]string // node ID -> site when not site
	rev    uint64
}

// siteOf is n's zone: site unless zone overrides it.
func (c *placeCluster) siteOf(n *node) string {
	if s, ok := c.zone[n.id]; ok {
		return s
	}
	return c.site
}

func newPlaceCluster(t *testing.T, receivers int, pol *apiv1.SharePlacement) *placeCluster {
	t.Helper()
	ca := newCA(t)
	c := &placeCluster{t: t, share: apiv1.NewID(apiv1.PrefixShare), site: apiv1.NewID(apiv1.PrefixSite), pol: pol, lost: map[string]bool{}, zone: map[string]string{}}
	c.origin = newNode(t, ca, c.share)
	c.origin.serve()
	for i := 0; i < receivers; i++ {
		n := newNode(t, ca, c.share)
		n.serve()
		c.recv = append(c.recv, n)
		c.snaps = append(c.snaps, &fakeSnap{})
	}
	c.publish()
	return c
}

func (c *placeCluster) role(n *node) apiv1.ShareRole {
	if n == c.origin {
		return apiv1.ShareSendOnly
	}
	return apiv1.ShareReceiveOnly
}

// shareFor is n's membership as the controller would deliver it.
func (c *placeCluster) shareFor(n *node) apiv1.NodeShare {
	var peers []apiv1.SharePeer
	for _, o := range append([]*node{c.origin}, c.recv...) {
		if o != n {
			peers = append(peers, apiv1.SharePeer{NodeID: o.id, Role: c.role(o), Address: o.addr, SiteID: c.siteOf(o), Lost: c.lost[o.id]})
		}
	}
	sh := nodeShare(c.share, c.role(n), n.root, peers...)
	sh.Policy.Placement = c.pol
	return sh
}

// publish delivers the current memberships to every node.
func (c *placeCluster) publish() {
	c.rev++
	c.origin.shares.set(c.shareFor(c.origin))
	for i, n := range c.recv {
		sh := c.shareFor(n)
		n.shares.set(sh)
		f := c.snaps[i]
		f.mu.Lock()
		f.s = apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: n.id, Revision: c.rev,
			Node: apiv1.NodeIdentity{ID: n.id, Membership: apiv1.MembershipApproved, SiteID: c.siteOf(n)}, Shares: []apiv1.NodeShare{sh}}
		if f.ch != nil {
			close(f.ch)
			f.ch = nil
		}
		f.mu.Unlock()
	}
}

func (c *placeCluster) start(tweak func(i int, r *Replicator)) {
	c.t.Helper()
	for i, n := range c.recv {
		r := &Replicator{Creds: n.creds, Snapshots: c.snaps[i], Shares: n.shares, Inventory: staticIndex{n.ix},
			StatePath: filepath.Join(c.t.TempDir(), StateFile), PollInterval: 50 * time.Millisecond, MinFree: 1,
			EvictAfter: 200 * time.Millisecond, EvictInterval: 50 * time.Millisecond, ReplanGap: 10 * time.Millisecond}
		if testing.Verbose() {
			r.Log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})).With("node", i)
		}
		if tweak != nil {
			tweak(i, r)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		c.t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				c.t.Errorf("replicator %d: %v", i, err)
			}
		})
		<-r.Ready()
		c.reps = append(c.reps, r)
	}
}

func (c *placeCluster) scanAll() {
	for _, n := range c.recv {
		n.scan()
	}
}

func (c *placeCluster) has(n *node, rel string) bool {
	_, err := os.Stat(filepath.Join(n.root, filepath.FromSlash(rel)))
	return err == nil
}

// targets is where placement keeps rel among the available receivers.
func (c *placeCluster) targets(rel string) []*node {
	var ids []string
	for _, n := range c.recv {
		if !c.lost[n.id] {
			ids = append(ids, n.id)
		}
	}
	top := placement.Top(rel, ids, c.pol.Copies)
	var out []*node
	for _, n := range c.recv {
		if slices.Contains(top, n.id) {
			out = append(out, n)
		}
	}
	return out
}

func placeFiles(n *node, count int) []string {
	var names []string
	for i := 0; i < count; i++ {
		rel := fmt.Sprintf("d%d/f%02d.txt", i%3, i)
		n.write(rel, []byte(fmt.Sprintf("content of file %d", i)))
		names = append(names, rel)
	}
	n.scan()
	return names
}

// TestPlacementRepairAndEviction: with one copy per zone each file lands
// on exactly its rendezvous target; losing a member repairs only its
// files onto substitutes; when it returns, the substitutes drop their
// surplus copies once the returning holder's inventory verifies them.
func TestPlacementRepairAndEviction(t *testing.T) {
	c := newPlaceCluster(t, 3, &apiv1.SharePlacement{Copies: 1})
	files := placeFiles(c.origin, 24)
	c.scanAll()
	c.start(nil)

	settled := func(what string) {
		t.Helper()
		waitFor(t, 30*time.Second, what, func() bool {
			c.scanAll()
			for _, f := range files {
				for _, tg := range c.targets(f) {
					if !c.has(tg, f) {
						return false
					}
				}
			}
			return true
		})
	}
	settled("every file on its target")
	time.Sleep(300 * time.Millisecond)
	for _, f := range files {
		tg := c.targets(f)
		for _, n := range c.recv {
			if c.has(n, f) != slices.Contains(tg, n) {
				t.Fatalf("%s: held by %s=%v, targets %v", f, n.id, c.has(n, f), tg)
			}
		}
	}
	owned := map[*node][]string{}
	for _, f := range files {
		owned[c.targets(f)[0]] = append(owned[c.targets(f)[0]], f)
	}
	lostNode := c.recv[0]
	if len(owned[lostNode]) == 0 {
		t.Skip("rendezvous gave the first receiver no files (vanishingly unlikely)")
	}

	// Node loss: the lost member's files are repaired onto substitutes;
	// nothing else moves.
	c.lost[lostNode.id] = true
	c.publish()
	settled("repair after node loss")
	for _, f := range files {
		if !slices.Contains(owned[lostNode], f) {
			for _, n := range c.recv[1:] {
				if c.has(n, f) != slices.Contains(c.targets(f), n) {
					t.Fatalf("%s moved although its holder stayed", f)
				}
			}
		}
	}

	// Recovery: the member returns with its copies; substitutes keep
	// theirs until the returning holder is verified, then drop them.
	delete(c.lost, lostNode.id)
	c.publish()
	waitFor(t, 30*time.Second, "surplus copies dropped", func() bool {
		c.scanAll()
		for _, f := range owned[lostNode] {
			for _, n := range c.recv[1:] {
				if c.has(n, f) {
					return false
				}
			}
		}
		return true
	})
	for _, f := range owned[lostNode] {
		if !c.has(lostNode, f) {
			t.Fatalf("%s: returning holder lost its copy", f)
		}
	}
	var evicted int64
	for _, r := range c.reps {
		evicted += r.Stats().Evicted
	}
	if evicted != int64(len(owned[lostNode])) {
		t.Errorf("evicted %d, want %d", evicted, len(owned[lostNode]))
	}
	// The receivers' reports carry the placement figures.
	waitFor(t, 15*time.Second, "reports", func() bool {
		reps := c.reps[0].Reports(func() []apiv1.ShareReport {
			return []apiv1.ShareReport{{ShareID: c.share, MemberRevision: 1, State: apiv1.MemberActive}}
		})()
		return reps[0].Files == int64(len(owned[lostNode])) && reps[0].Bytes > 0 && reps[0].FreeBytes > 0
	})
}

// TestPlacementKeepsSurplusUntilVerified: a substitute never drops a
// copy while the designated holder's inventory does not list it.
func TestPlacementKeepsSurplusUntilVerified(t *testing.T) {
	c := newPlaceCluster(t, 2, &apiv1.SharePlacement{Copies: 1})
	files := placeFiles(c.origin, 12)
	// Both receivers start with every file (as after full replication).
	for _, n := range c.recv {
		for _, f := range files {
			b, _ := c.origin.read(f)
			n.write(f, b)
			os.Chtimes(filepath.Join(n.root, filepath.FromSlash(f)), time.Now(), mustMtime(t, c.origin, f))
		}
	}
	c.scanAll()
	// The first receiver's peer endpoints refuse everything: its copies
	// cannot be verified, so the second keeps all of its files.
	c.recv[0].shares.setPaused(true)
	c.start(nil)
	time.Sleep(1500 * time.Millisecond)
	c.scanAll()
	for _, f := range files {
		if !c.has(c.recv[1], f) {
			t.Fatalf("%s dropped without a verified holder", f)
		}
	}
	if n := c.reps[1].Stats().Evicted; n != 0 {
		t.Fatalf("evicted %d", n)
	}
	// Once verifiable, exactly the files the first receiver holds by
	// placement leave the second.
	c.recv[0].shares.setPaused(false)
	waitFor(t, 30*time.Second, "verified surplus dropped", func() bool {
		c.scanAll()
		for _, f := range files {
			if c.has(c.recv[1], f) != (c.targets(f)[0] == c.recv[1]) {
				return false
			}
		}
		return true
	})
	for _, f := range files {
		if !c.has(c.recv[0], f) && c.targets(f)[0] == c.recv[0] {
			t.Fatalf("%s lost from its target", f)
		}
	}
}

func mustMtime(t *testing.T, n *node, rel string) time.Time {
	t.Helper()
	fi, err := os.Stat(filepath.Join(n.root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return fi.ModTime()
}

// TestPlacementInsufficientMembersAndDiskPressure: more copies than
// members keeps every file on every available member; a member out of
// disk space fails its transfers (resource_exhausted, health degraded,
// free space reported) without holding up the others, and catches up
// once space returns.
func TestPlacementInsufficientMembersAndDiskPressure(t *testing.T) {
	c := newPlaceCluster(t, 2, &apiv1.SharePlacement{Copies: 3})
	files := placeFiles(c.origin, 8)
	c.scanAll()
	var free atomic.Uint64
	free.Store(10)
	var offset atomic.Int64
	c.start(func(i int, r *Replicator) {
		if i == 1 {
			r.freeSpace = func(string) (uint64, error) { return free.Load(), nil }
			r.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		}
	})
	waitFor(t, 30*time.Second, "unconstrained member holds every file", func() bool {
		for _, f := range files {
			if !c.has(c.recv[0], f) {
				return false
			}
		}
		return true
	})
	waitFor(t, 10*time.Second, "disk full reported", func() bool { return c.reps[1].Stats().DiskFull > 0 })
	for _, f := range files {
		if c.has(c.recv[1], f) {
			t.Fatalf("%s written without space", f)
		}
	}
	if h := c.reps[1].Probe(context.Background()); h.Status != apiv1.StatusDegraded {
		t.Fatalf("probe %+v", h)
	}
	report := c.reps[1].Reports(func() []apiv1.ShareReport { return []apiv1.ShareReport{{ShareID: c.share, State: apiv1.MemberActive}} })
	waitFor(t, 15*time.Second, "report under pressure", func() bool {
		rep := report()
		return rep[0].FreeBytes == 10 && rep[0].Pending > 0
	})
	// Space returns; the retry (1 minute later) completes the copies.
	free.Store(1 << 40)
	offset.Store(int64(2 * time.Minute))
	waitFor(t, 30*time.Second, "constrained member catches up", func() bool {
		for _, f := range files {
			if !c.has(c.recv[1], f) {
				return false
			}
		}
		return true
	})
}

// TestSenderKeepsBreaksCycles: of surplus send_receive members holding a
// path, exactly the highest ranked one finds no peer to rely on, so two
// senders can never both drop the last sender copy; targets and members
// that never evict are always relied on.
func TestSenderKeepsBreaksCycles(t *testing.T) {
	site := "site_a"
	ms := []placement.Member{
		{NodeID: "r1", SiteID: site, Role: apiv1.ShareReceiveOnly},
		{NodeID: "o1", SiteID: site, Role: apiv1.ShareSendOnly},
	}
	for i := 0; i < 4; i++ {
		ms = append(ms, placement.Member{NodeID: fmt.Sprintf("s%d", i), SiteID: site, Role: apiv1.ShareReadWrite})
	}
	pl := placement.New(&apiv1.SharePlacement{Copies: 1}, ms)
	for i := 0; i < 50; i++ {
		path := fmt.Sprintf("p%d", i)
		var surplus []string
		for _, m := range ms {
			if m.Role == apiv1.ShareReadWrite && !pl.IsTarget(m.NodeID, path) {
				surplus = append(surplus, m.NodeID)
			}
		}
		stuck := 0
		for _, a := range surplus {
			if !senderKeeps(pl, a, "o1", path) {
				t.Fatalf("%s: send_only member not relied on", path)
			}
			for _, tg := range pl.Targets(site, path) {
				if !senderKeeps(pl, a, tg, path) {
					t.Fatalf("%s: target %s not relied on", path, tg)
				}
			}
			relies := false
			for _, b := range surplus {
				if b == a {
					continue
				}
				if senderKeeps(pl, a, b, path) {
					relies = true
					if senderKeeps(pl, b, a, path) {
						t.Fatalf("%s: %s and %s rely on each other", path, a, b)
					}
				}
			}
			if !relies {
				stuck++
			}
		}
		if len(surplus) > 0 && stuck != 1 {
			t.Fatalf("%s: %d surplus senders without a peer to rely on, want 1", path, stuck)
		}
	}
}

// TestPlacementRepairFromReceivers (card 12b): with every sender lost, a
// lost receiver's files are re-created on the substitute from the
// surviving receive_only holder, over real mutual TLS, byte for byte the
// sender's version.
func TestPlacementRepairFromReceivers(t *testing.T) {
	c := newPlaceCluster(t, 3, &apiv1.SharePlacement{Copies: 2})
	files := placeFiles(c.origin, 24)
	want := map[string][]byte{}
	for _, f := range files {
		b, err := c.origin.read(f)
		if err != nil {
			t.Fatal(err)
		}
		want[f] = b
	}
	c.scanAll()
	c.start(nil)
	settled := func(what string) {
		t.Helper()
		waitFor(t, 30*time.Second, what, func() bool {
			c.scanAll()
			for _, f := range files {
				for _, tg := range c.targets(f) {
					if b, err := tg.read(f); err != nil || string(b) != string(want[f]) {
						return false
					}
				}
			}
			return true
		})
	}
	settled("every file on its two targets")

	// The origin goes away: lost, and its endpoints refuse everything.
	c.lost[c.origin.id] = true
	c.publish()
	c.origin.shares.setPaused(true)
	lostNode, sub := c.recv[0], c.recv[1]
	var moved []string
	for _, f := range files {
		if slices.Contains(c.targets(f), lostNode) && !slices.Contains(c.targets(f), sub) {
			moved = append(moved, f)
		}
	}
	if len(moved) == 0 {
		t.Skip("rendezvous gave the substitute every file of the lost receiver (vanishingly unlikely)")
	}
	before := c.reps[1].Stats().Files

	// Then a receiver is lost: its files must reach the substitute from
	// the surviving receiver, the only reachable copy.
	c.lost[lostNode.id] = true
	c.publish()
	lostNode.shares.setPaused(true)
	settled("lost receiver's files repaired from the surviving receiver")
	for _, f := range moved {
		if b, err := sub.read(f); err != nil || string(b) != string(want[f]) {
			t.Fatalf("%s: substitute copy %q, %v", f, b, err)
		}
	}
	if got := c.reps[1].Stats().Files - before; got < int64(len(moved)) {
		t.Fatalf("substitute fetched %d files, want >= %d", got, len(moved))
	}
}

// TestOrderSourcesHoldersAfterSenders (card 12b): receiving holders are
// fallbacks after available senders; any available source beats a lost
// one.
func TestOrderSourcesHoldersAfterSenders(t *testing.T) {
	pl := placement.New(&apiv1.SharePlacement{Copies: 1}, []placement.Member{{NodeID: "me", SiteID: "a", Role: apiv1.ShareReceiveOnly}})
	for i := 0; i < 20; i++ {
		src := []apiv1.SharePeer{
			{NodeID: "lost_sender", SiteID: "a", Role: apiv1.ShareSendOnly, Lost: true},
			{NodeID: "holder_far", SiteID: "b", Role: apiv1.ShareReceiveOnly},
			{NodeID: "holder", SiteID: "a", Role: apiv1.ShareReceiveOnly},
			{NodeID: "sender_far", SiteID: "b", Role: apiv1.ShareReadWrite},
			{NodeID: "sender", SiteID: "a", Role: apiv1.ShareSendOnly},
		}
		orderSources(src, "me", pl)
		var got []string
		for _, p := range src {
			got = append(got, p.NodeID)
		}
		if !slices.Equal(got, []string{"sender", "sender_far", "holder", "holder_far", "lost_sender"}) {
			t.Fatalf("order %v", got)
		}
	}
}

// TestPlacementRepairFromOtherZone (card 12c): two receive_only zones,
// origin lost, then every zone A copy of some files lost with their
// holder: zone A's substitute re-creates them byte for byte from zone
// B's holders over real mutual TLS, after polling a bounded set of zone
// B receivers it did not follow before.
func TestPlacementRepairFromOtherZone(t *testing.T) { repairFromOtherZone(t, 2) }

// TestPlacementRepairFromLargeZone (card 12d): zone B has six members
// with one copy each, so each file sits on one of them; the substitute
// must poll the members placement keeps the missing files on, not a
// fixed pair, to repair every file.
func TestPlacementRepairFromLargeZone(t *testing.T) { repairFromOtherZone(t, 6) }

func repairFromOtherZone(t *testing.T, zoneBMembers int) {
	c := newPlaceCluster(t, 2+zoneBMembers, &apiv1.SharePlacement{Copies: 1})
	zoneB := apiv1.NewID(apiv1.PrefixSite)
	for _, n := range c.recv[2:] {
		c.zone[n.id] = zoneB
	}
	c.publish()
	files := placeFiles(c.origin, 24)
	want := map[string][]byte{}
	for _, f := range files {
		b, err := c.origin.read(f)
		if err != nil {
			t.Fatal(err)
		}
		want[f] = b
	}
	c.scanAll()
	c.start(nil)
	// isTarget: placement keeps rel on n as n sees the cluster now.
	isTarget := func(n *node, rel string) bool {
		pl := sharePlan(apiv1.NodeIdentity{ID: n.id, SiteID: c.siteOf(n)}, c.shareFor(n))
		return pl.IsTarget(n.id, rel)
	}
	settled := func(what string) {
		t.Helper()
		waitFor(t, 30*time.Second, what, func() bool {
			c.scanAll()
			for _, f := range files {
				for _, n := range c.recv {
					if c.lost[n.id] || !isTarget(n, f) {
						continue
					}
					if b, err := n.read(f); err != nil || string(b) != string(want[f]) {
						return false
					}
				}
			}
			return true
		})
	}
	settled("every file on its target in each zone")
	lostNode, sub := c.recv[0], c.recv[1]
	var moved []string
	for _, f := range files {
		if isTarget(lostNode, f) {
			if c.has(sub, f) {
				t.Fatalf("%s: zone A substitute already holds it", f)
			}
			moved = append(moved, f)
		}
	}
	if len(moved) == 0 {
		t.Skip("rendezvous gave the substitute every zone A file (vanishingly unlikely)")
	}

	// The origin goes away, then zone A's only holder of moved: the
	// only reachable copies are in zone B.
	c.lost[c.origin.id] = true
	c.publish()
	c.origin.shares.setPaused(true)
	before := c.reps[1].Stats().Files
	c.lost[lostNode.id] = true
	c.publish()
	lostNode.shares.setPaused(true)
	settled("zone A files repaired from zone B")
	for _, f := range moved {
		if b, err := sub.read(f); err != nil || string(b) != string(want[f]) {
			t.Fatalf("%s: substitute copy %q, %v", f, b, err)
		}
	}
	if got := c.reps[1].Stats().Files - before; got < int64(len(moved)) {
		t.Fatalf("substitute fetched %d files, want >= %d", got, len(moved))
	}
}

// TestFarHoldersBounded (cards 12c/12d): at 10 zones x 50 members,
// cross-zone sources are the available, addressable receivers of other
// zones placement keeps the given paths on (their zones' Targets), in at
// most farZones zones and at most farPeers in all, the same choice on
// every call.
func TestFarHoldersBounded(t *testing.T) {
	self := apiv1.NodeIdentity{ID: "me", SiteID: "z0"}
	var peers []apiv1.SharePeer
	for z := 0; z < 10; z++ {
		for m := 0; m < 50; m++ {
			peers = append(peers, apiv1.SharePeer{NodeID: fmt.Sprintf("n%d_%d", z, m), SiteID: fmt.Sprintf("z%d", z),
				Role: apiv1.ShareReceiveOnly, Address: "x:1", Lost: m%7 == 0})
		}
		peers = append(peers, apiv1.SharePeer{NodeID: fmt.Sprintf("s%d", z), SiteID: fmt.Sprintf("z%d", z), Role: apiv1.ShareSendOnly, Address: "x:1"})
	}
	sh := apiv1.NodeShare{Role: apiv1.ShareReceiveOnly, Peers: peers, Policy: apiv1.SharePolicy{Placement: &apiv1.SharePlacement{Copies: 2}}}
	pl := sharePlan(self, sh)
	ids := func(ps []apiv1.SharePeer) []string {
		var out []string
		for _, p := range ps {
			out = append(out, p.NodeID)
		}
		return out
	}
	check := func(got []apiv1.SharePeer) map[string]bool {
		t.Helper()
		if len(got) > farPeers {
			t.Fatalf("%d far holders, cap %d", len(got), farPeers)
		}
		zones := map[string]bool{}
		for _, p := range got {
			if p.SiteID == self.SiteID || p.Lost || !p.Role.Receives() || p.Role.Sends() || p.Address == "" {
				t.Fatalf("bad far holder %+v", p)
			}
			zones[p.SiteID] = true
		}
		if len(zones) > farZones {
			t.Fatalf("%d zones polled, cap %d", len(zones), farZones)
		}
		return zones
	}
	if got := farHolders(self, sh, pl, nil); len(got) != 0 {
		t.Fatalf("far holders without paths: %v", ids(got))
	}

	// One path: every target of it in each polled zone.
	got := farHolders(self, sh, pl, []string{"a/one.bin"})
	zones := check(got)
	if len(zones) != farZones {
		t.Fatalf("%d zones polled, want %d", len(zones), farZones)
	}
	for z := range zones {
		tg := pl.Targets(z, "a/one.bin")
		if len(tg) != 2 {
			t.Fatalf("zone %s targets %v", z, tg)
		}
		for _, id := range tg {
			if !slices.Contains(ids(got), id) {
				t.Fatalf("zone %s target %s of a/one.bin not polled (got %v)", z, id, ids(got))
			}
		}
	}

	// Many paths: within the cap, and each of the most recent farPeers
	// paths has a polled holder.
	var paths []string
	for i := 0; i < farPaths; i++ {
		paths = append(paths, fmt.Sprintf("d/f%03d", i))
	}
	got = farHolders(self, sh, pl, paths)
	zones = check(got)
	if len(got) != farPeers {
		t.Fatalf("%d far holders, want the cap %d", len(got), farPeers)
	}
	for _, p := range paths[len(paths)-farPeers:] {
		covered := false
		for z := range zones {
			for _, id := range pl.Targets(z, p) {
				covered = covered || slices.Contains(ids(got), id)
			}
		}
		if !covered {
			t.Fatalf("recent path %s has no polled holder", p)
		}
	}
	if again := farHolders(self, sh, pl, paths); !slices.Equal(ids(again), ids(got)) {
		t.Fatal("far holder choice not stable")
	}
	for _, p := range polledPeers(self, sh, pl, nil) {
		if p.SiteID != self.SiteID && !p.Role.Sends() {
			t.Fatalf("no far paths, yet other-zone receiver %s polled", p.NodeID)
		}
	}
	for _, p := range got {
		if _, ok := polledPeers(self, sh, pl, paths)[p.NodeID]; !ok {
			t.Fatalf("far holder %s not polled", p.NodeID)
		}
	}

	np := placement.New(&apiv1.SharePlacement{Copies: 1}, []placement.Member{{NodeID: "me", SiteID: "z0", Role: apiv1.ShareReceiveOnly}})
	if !needFar(got, "me", np) {
		t.Fatal("other-zone holders alone must still ask for far polls")
	}
	if needFar([]apiv1.SharePeer{{NodeID: "h", SiteID: "z0", Role: apiv1.ShareReceiveOnly}}, "me", np) {
		t.Fatal("an own-zone holder needs no far polls")
	}
	if needFar([]apiv1.SharePeer{{NodeID: "s", SiteID: "z5", Role: apiv1.ShareSendOnly}}, "me", np) {
		t.Fatal("an available sender needs no far polls")
	}
}

// TestNoteFarBounded (card 12d): far paths keep the most recent farPaths
// (a re-noted path moves to the end) and clear with farUntil.
func TestNoteFarBounded(t *testing.T) {
	r := &Replicator{farUntil: map[string]time.Time{}, farPaths: map[string][]string{}}
	now := time.Unix(1_000_000, 0)
	for i := 0; i < farPaths+8; i++ {
		r.noteFar("s", fmt.Sprintf("p%d", i), now)
	}
	r.noteFar("s", "p10", now)
	ps := r.farWanted("s", now)
	if len(ps) != farPaths || ps[len(ps)-1] != "p10" || slices.Contains(ps, "p7") || !slices.Contains(ps, "p8") {
		t.Fatalf("far paths %v", ps)
	}
	if n := len(slices.Compact(slices.Sorted(slices.Values(ps)))); n != len(ps) {
		t.Fatalf("duplicate far paths %v", ps)
	}
	if ps := r.farWanted("s", now.Add(farHold)); ps != nil || len(r.farPaths) != 0 || len(r.farUntil) != 0 {
		t.Fatalf("far paths not cleared after farHold: %v", ps)
	}
}
