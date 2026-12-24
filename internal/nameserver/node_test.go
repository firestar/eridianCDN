package nameserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
)

type fakeSnaps struct {
	mu   sync.Mutex
	snap apiv1.ClusterSnapshot
	ok   bool
}

func (f *fakeSnaps) Snapshot() (apiv1.ClusterSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, f.ok
}

func (f *fakeSnaps) set(ns *apiv1.NodeNameserver) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ok = true
	f.snap.Nameserver = ns
}

// fakeController serves content by id and digest.
type fakeController struct {
	mu      sync.Mutex
	content map[string][]byte // id/sha256 -> bytes
	err     error
	calls   int
}

func (c *fakeController) put(id string, b []byte) apiv1.NodeDNSDomain {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.content == nil {
		c.content = map[string][]byte{}
	}
	sum := apiv1.NameserverZoneDigest(b)
	c.content[id+"/"+sum] = b
	return apiv1.NodeDNSDomain{ID: id, SHA256: sum, Size: int64(len(b))}
}

func (c *fakeController) fetch(_ context.Context, id, sum string, limit int64, dst io.Writer) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.err != nil {
		return 0, c.err
	}
	b, ok := c.content[id+"/"+sum]
	if !ok {
		return 0, apiv1.NewError(apiv1.CodeNotFound, "content moved on")
	}
	n, err := io.Copy(dst, io.LimitReader(bytes.NewReader(b), limit))
	return n, err
}

func domainOf(t testing.TB, c *fakeController, z *apiv1.NameserverZone) apiv1.NodeDNSDomain {
	d := c.put(z.DomainID, zoneJSON(t, z))
	d.Name, d.Serial = z.Name, z.Serial
	return d
}

func reportDomain(t *testing.T, n *Node, id string) apiv1.NameserverDomainReport {
	t.Helper()
	for _, d := range n.Report().Domains {
		if d.ID == id {
			return d
		}
	}
	t.Fatalf("no report for %s: %+v", id, n.Report())
	return apiv1.NameserverDomainReport{}
}

// validReport checks the report as the controller would, inside a heartbeat.
func validReport(t *testing.T, r *apiv1.NameserverReport) {
	now := time.Now().UTC()
	hb := apiv1.Heartbeat{Schema: apiv1.SchemaHeartbeat, NodeID: apiv1.NewID(apiv1.PrefixNode), BootID: "boot-0001",
		Seq: 1, StartedAt: now, SentAt: now, Version: "1.3.0", Roles: []apiv1.Role{apiv1.RoleAgent},
		Status: apiv1.StatusOK, Nameserver: r}
	if err := hb.Validate(); err != nil {
		t.Fatalf("report refused by the controller: %v\n%+v", err, r)
	}
}

func serial(t *testing.T, addr string) uint32 {
	t.Helper()
	m := ask(t, addr, "udp", "example.com.", dns.TypeSOA)
	if m.Rcode != dns.RcodeSuccess || len(m.Answer) != 1 {
		t.Fatalf("soa: %s", rcode(m))
	}
	return m.Answer[0].(*dns.SOA).Serial
}

// TestNodeLifecycle: content is fetched, checked and stored; new content
// swaps in; a bad copy keeps the old one; a restart answers from disk
// before the controller is reachable; a domain leaving the snapshot is
// dropped from memory and disk; switching off closes the sockets.
func TestNodeLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ctl := &fakeController{}
	snaps := &fakeSnaps{}
	changed := 0
	n := &Node{Snapshots: snaps, Fetch: ctl.fetch, Dir: dir, Changed: func() { changed++ }, Server: &Server{RateLimit: -1}}
	d1 := domainOf(t, ctl, comZone(t, 1))
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{d1}})
	n.Step(ctx)
	r := n.Report()
	validReport(t, r)
	if !r.Listening || r.Listen == "" || len(r.Domains) != 1 || r.Domains[0].State != apiv1.NSServing || r.Domains[0].Serial != 1 || changed == 0 {
		t.Fatalf("report %+v", r)
	}
	addr := r.Listen
	if serial(t, addr) != 1 {
		t.Fatal("serial 1 not answered")
	}
	if b, err := os.ReadFile(filepath.Join(dir, idCom+".json")); err != nil || apiv1.NameserverZoneDigest(b) != d1.SHA256 {
		t.Fatalf("stored copy: %v", err)
	}
	// New content: atomic swap.
	d2 := domainOf(t, ctl, comZone(t, 2))
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{d2}})
	n.Step(ctx)
	if addr2 := n.Report().Listen; addr2 != addr {
		t.Fatalf("listener moved without a change: %s -> %s", addr, addr2)
	}
	if serial(t, addr) != 2 {
		t.Fatal("serial 2 not answered")
	}
	// A copy whose bytes do not match the digest: refused, serial 2 stays.
	d3 := d2
	d3.SHA256, d3.Serial = apiv1.NameserverZoneDigest([]byte("other")), 3
	ctl.mu.Lock()
	ctl.content[idCom+"/"+d3.SHA256] = zoneJSON(t, comZone(t, 3))
	ctl.mu.Unlock()
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{d3}})
	n.Step(ctx)
	rep := reportDomain(t, n, idCom)
	if rep.State != apiv1.NSStale || rep.Serial != 2 || !strings.Contains(rep.Error, "digest") || serial(t, addr) != 2 {
		t.Fatalf("digest mismatch: %+v", rep)
	}
	// Content valid JSON with the right digest but for another domain:
	// refused too.
	other := makeZone(t, idOrg, "example.com", 4, []string{"ns1.example.com"})
	d4 := domainOf(t, ctl, other)
	d4.ID = idCom
	ctl.put(idCom, zoneJSON(t, other))
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{d4}})
	n.Step(ctx)
	if rep := reportDomain(t, n, idCom); rep.State != apiv1.NSStale || rep.Serial != 2 || serial(t, addr) != 2 {
		t.Fatalf("foreign content: %+v", rep)
	}
	// Retries wait (backoff): no fetch on the next step.
	calls := ctl.calls
	n.Step(ctx)
	if ctl.calls != calls {
		t.Fatal("refetched without backoff")
	}
	// Back to good content, then restart with the controller unreachable.
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{d2}})
	n.Step(ctx)
	n.Server.Close()

	ctl.mu.Lock()
	ctl.err = apiv1.NewError(apiv1.CodeUnavailable, "controller unreachable")
	ctl.mu.Unlock()
	n2 := &Node{Snapshots: snaps, Fetch: ctl.fetch, Dir: dir, Server: &Server{RateLimit: -1}}
	defer n2.Server.Close()
	n2.Step(ctx)
	r2 := n2.Report()
	validReport(t, r2)
	if !r2.Listening || r2.Domains[0].State != apiv1.NSServing || serial(t, r2.Listen) != 2 {
		t.Fatalf("after restart: %+v", r2)
	}
	// Newer content announced while unreachable: the old copy answers.
	d5 := domainOf(t, ctl, comZone(t, 5))
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{d5}})
	n2.Step(ctx)
	if rep := reportDomain(t, n2, idCom); rep.State != apiv1.NSStale || rep.Serial != 2 || rep.Error == "" {
		t.Fatalf("stale: %+v", rep)
	}
	// A restart with a corrupt stored file and no controller: loading,
	// SERVFAIL, and the file is removed.
	os.WriteFile(filepath.Join(dir, idCom+".json"), []byte("{broken"), 0o600)
	n2.Server.Close()
	n3 := &Node{Snapshots: snaps, Fetch: ctl.fetch, Dir: dir, Server: &Server{RateLimit: -1}}
	defer n3.Server.Close()
	n3.Step(ctx)
	if rep := reportDomain(t, n3, idCom); rep.State != apiv1.NSLoading || rep.Serial != 0 {
		t.Fatalf("corrupt store: %+v", rep)
	}
	if m := ask(t, n3.Report().Listen, "udp", "example.com.", dns.TypeA); m.Rcode != dns.RcodeServerFailure {
		t.Fatalf("loading answers %s", rcode(m))
	}
	if _, err := os.Stat(filepath.Join(dir, idCom+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt file kept: %v", err)
	}
	// Controller back: loads; then the domain leaves the snapshot.
	ctl.mu.Lock()
	ctl.err = nil
	ctl.mu.Unlock()
	n3.mu.Lock()
	n3.domains[idCom].next = time.Time{}
	n3.mu.Unlock()
	n3.Step(ctx)
	a3 := n3.Report().Listen
	if serial(t, a3) != 5 {
		t.Fatal("serial 5 not answered")
	}
	dOrg := domainOf(t, ctl, orgZone(t))
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{dOrg}})
	n3.Step(ctx)
	if m := ask(t, a3, "udp", "example.com.", dns.TypeA); m.Rcode != dns.RcodeRefused {
		t.Fatalf("dropped domain answers %s", rcode(m))
	}
	if _, err := os.Stat(filepath.Join(dir, idCom+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("dropped domain's file kept")
	}
	// Off: sockets closed, content removed.
	snaps.set(nil)
	n3.Step(ctx)
	if r := n3.Report(); r.Listening || len(r.Domains) != 0 || len(r.Features) != 2 {
		t.Fatalf("off: %+v", r)
	}
	validReport(t, n3.Report())
	if _, err := net.DialTimeout("tcp", a3, 200*time.Millisecond); err == nil {
		t.Fatal("still listening after off")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("files left: %v", entries)
	}
}

// TestNodeExpire: without control contact for the SOA expire the domain
// answers SERVFAIL (state expired); contact brings it back.
func TestNodeExpire(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	contact := now
	ctl := &fakeController{}
	snaps := &fakeSnaps{}
	n := &Node{Snapshots: snaps, Fetch: ctl.fetch, Dir: t.TempDir(), Now: clock, Server: &Server{RateLimit: -1},
		Contact: func() time.Time { mu.Lock(); defer mu.Unlock(); return contact }}
	defer n.Server.Close()
	z := comZone(t, 1) // expire 1209600 s (14 days)
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{domainOf(t, ctl, z)}})
	n.Step(ctx)
	addr := n.Report().Listen
	mu.Lock()
	now = now.Add(13 * 24 * time.Hour)
	mu.Unlock()
	n.Step(ctx)
	if serial(t, addr) != 1 {
		t.Fatal("not served within expire")
	}
	mu.Lock()
	now = now.Add(2 * 24 * time.Hour)
	mu.Unlock()
	n.Step(ctx)
	if rep := reportDomain(t, n, idCom); rep.State != apiv1.NSExpired {
		t.Fatalf("state %+v", rep)
	}
	if m := ask(t, addr, "udp", "example.com.", dns.TypeA); m.Rcode != dns.RcodeServerFailure {
		t.Fatalf("expired answers %s", rcode(m))
	}
	mu.Lock()
	contact = now
	mu.Unlock()
	n.Step(ctx)
	if rep := reportDomain(t, n, idCom); rep.State != apiv1.NSServing || serial(t, addr) != 1 {
		t.Fatalf("after contact: %+v", rep)
	}
	// Restart after a long outage: the persisted last contact is older than
	// the expire, so the stored copy answers SERVFAIL at once instead of
	// for another 14 days.
	n.Server.Close()
	mu.Lock()
	contact = now.Add(-15 * 24 * time.Hour)
	mu.Unlock()
	ctl.mu.Lock()
	ctl.err = apiv1.NewError(apiv1.CodeUnavailable, "controller unreachable")
	ctl.mu.Unlock()
	n2 := &Node{Snapshots: snaps, Fetch: ctl.fetch, Dir: n.Dir, Now: clock, Server: &Server{RateLimit: -1}, Contact: n.Contact}
	defer n2.Server.Close()
	n2.Step(ctx)
	if rep := reportDomain(t, n2, idCom); rep.State != apiv1.NSExpired || rep.Serial != 1 {
		t.Fatalf("restart after outage: %+v", rep)
	}
}

// TestNodeListenChangesAndBindErrors: the listener moves at runtime; a
// taken port is reported in the heartbeat and retried.
func TestNodeListenChangesAndBindErrors(t *testing.T) {
	ctx := context.Background()
	busy, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	ctl := &fakeController{}
	snaps := &fakeSnaps{}
	now := time.Now()
	n := &Node{Snapshots: snaps, Fetch: ctl.fetch, Dir: t.TempDir(), Server: &Server{RateLimit: -1}, Now: func() time.Time { return now }}
	defer n.Server.Close()
	d := domainOf(t, ctl, comZone(t, 1))
	snaps.set(&apiv1.NodeNameserver{Listen: busy.LocalAddr().String(), Domains: []apiv1.NodeDNSDomain{d}})
	n.Step(ctx)
	r := n.Report()
	validReport(t, r)
	if r.Listening || !inUse(errors.New(r.LastError)) || r.LastErrorAt == nil || r.Domains[0].State != apiv1.NSServing {
		t.Fatalf("bind error report: %+v", r)
	}
	t.Logf("reported: %s", r.LastError)
	// Port freed: the retry after listenRetry binds it.
	port := busy.LocalAddr().(*net.UDPAddr).Port
	busy.Close()
	n.Step(ctx)
	if n.Report().Listening {
		t.Fatal("retried before the delay")
	}
	now = now.Add(listenRetry + time.Second)
	n.Step(ctx)
	r = n.Report()
	if !r.Listening || r.LastError != "" || r.Listen != "127.0.0.1:"+strconv.Itoa(port) {
		t.Fatalf("after retry: %+v", r)
	}
	// Move to another address at runtime.
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{d}})
	n.Step(ctx)
	moved := n.Report().Listen
	if moved == r.Listen || serial(t, moved) != 1 {
		t.Fatalf("not moved: %s", moved)
	}
	if c, err := net.DialTimeout("tcp", r.Listen, 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("old address still open")
	}
}

// TestPerAddressFallback: when the wildcard address is taken (as
// systemd-resolved's 127.0.0.53:53 takes it), every local address that is
// free is bound one by one.
func TestPerAddressFallback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("loopback aliases are Linux-only")
	}
	busy, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := strconv.Itoa(busy.LocalAddr().(*net.UDPAddr).Port)
	if p, err := net.ListenPacket("udp", ":"+port); err == nil {
		p.Close()
		t.Skip("this kernel lets the wildcard share the port")
	}
	s := &Server{RateLimit: -1, Interfaces: func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}, nil
	}}
	s.setTable(tableOf(t, comZone(t, 1)))
	if err := s.Listen(":" + port); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	defer s.Close()
	ok, bound, err := s.Status()
	if !ok || bound != ":"+port || err != nil {
		t.Fatalf("status %v %q %v", ok, bound, err)
	}
	wantAnswer(t, ask(t, "127.0.0.2:"+port, "udp", "example.com.", dns.TypeA), 1, dns.TypeA)
	wantAnswer(t, ask(t, "127.0.0.2:"+port, "tcp", "example.com.", dns.TypeA), 1, dns.TypeA)
	s.Rescan() // nothing new: no change
	if ok, _, _ := s.Status(); !ok {
		t.Fatal("rescan broke the sockets")
	}
}

func TestExplainBindErrors(t *testing.T) {
	inuse := errors.New("listen udp :53: bind: address already in use")
	if e := explain(inuse, "53").Error(); !strings.Contains(e, "systemd-resolved") || !strings.HasPrefix(e, "listen udp :53") {
		t.Fatal(e)
	}
	if e := explain(errors.New("listen udp :53: bind: permission denied"), "53").Error(); !strings.Contains(e, "CAP_NET_BIND_SERVICE") {
		t.Fatal(e)
	}
	if got := cleanText("a\nb" + strings.Repeat("é", 300)); len(got) > maxErrorLen || strings.ContainsRune(got, '\n') {
		t.Fatalf("clean %q", got)
	}
}

// TestRunFollowsSnapshot runs the service loop briefly.
func TestRunFollowsSnapshot(t *testing.T) {
	ctl := &fakeController{}
	snaps := &fakeSnaps{}
	snaps.set(&apiv1.NodeNameserver{Listen: "127.0.0.1:0", Domains: []apiv1.NodeDNSDomain{domainOf(t, ctl, comZone(t, 1))}})
	n := &Node{Snapshots: snaps, Fetch: ctl.fetch, Dir: t.TempDir(), Every: 10 * time.Millisecond, Server: &Server{RateLimit: -1}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	waitUntil(t, "serving", func() bool {
		r := n.Report()
		return r.Listening && len(r.Domains) == 1 && r.Domains[0].State == apiv1.NSServing
	})
	addr := n.Report().Listen
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("listening after Run returned")
	}
}
