package dnsports

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// fakeNS answers every query on a local UDP and TCP port with rcode (and
// an SOA with serial for NOERROR), like a nameserver would.
type fakeNS struct {
	addr  string
	pc    net.PacketConn
	ln    net.Listener
	mu    sync.Mutex
	names []string
}

func startNS(t *testing.T, rcode byte, udp, tcp bool) *fakeNS {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", itoa(port)))
	if err != nil {
		pc.Close()
		t.Skipf("tcp port %d busy: %v", port, err)
	}
	f := &fakeNS{addr: pc.LocalAddr().String(), pc: pc, ln: ln}
	t.Cleanup(func() { pc.Close(); ln.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if udp {
				_, _ = pc.WriteTo(f.answer(buf[:n], rcode), from)
			}
		}
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if !tcp {
					return
				}
				var l [2]byte
				if _, err := io.ReadFull(c, l[:]); err != nil {
					return
				}
				q := make([]byte, binary.BigEndian.Uint16(l[:]))
				if _, err := io.ReadFull(c, q); err != nil {
					return
				}
				a := f.answer(q, rcode)
				out := append([]byte{byte(len(a) >> 8), byte(len(a))}, a...)
				_, _ = c.Write(out)
			}()
		}
	}()
	return f
}

func itoa(n int) string { return strconv.Itoa(n) }

// answer echoes the question with QR and AA set, rcode, and for NOERROR
// one SOA record with serial 2026122401.
func (f *fakeNS) answer(q []byte, rcode byte) []byte {
	end, _ := skipName(q, 12)
	f.mu.Lock()
	f.names = append(f.names, string(q[12:end]))
	f.mu.Unlock()
	a := append([]byte(nil), q[:end+4]...)
	a[2] = 0x84 // QR, AA
	a[3] = rcode
	if rcode == 0 {
		binary.BigEndian.PutUint16(a[6:], 1)
		a = append(a, 0xc0, 12, 0, typeSOA, 0, classINET, 0, 0, 0, 60)
		rdata := []byte{0xc0, 12, 0xc0, 12}
		rdata = binary.BigEndian.AppendUint32(rdata, 2026122401)
		rdata = append(rdata, make([]byte, 16)...)
		a = binary.BigEndian.AppendUint16(a, uint16(len(rdata)))
		a = append(a, rdata...)
	}
	return a
}

func TestQueryUDPAndTCP(t *testing.T) {
	ns := startNS(t, 0, true, true)
	for _, network := range []string{"udp", "tcp"} {
		a, err := Query(context.Background(), network, ns.addr, "example.com", time.Second)
		if err != nil {
			t.Fatalf("%s: %v", network, err)
		}
		if a.RCode != 0 || !a.Authoritative || a.Serial != 2026122401 {
			t.Fatalf("%s: %+v", network, a)
		}
	}
	if got := ns.names[0]; got != "\x07example\x03com\x00" {
		t.Fatalf("question %q", got)
	}
}

func TestQueryRefusedIsReachable(t *testing.T) {
	ns := startNS(t, 5, true, true)
	a, err := Query(context.Background(), "udp", ns.addr, ".", time.Second)
	if err != nil || a.RCode != 5 || RCodeName(a.RCode) != "REFUSED" {
		t.Fatalf("%+v %v", a, err)
	}
}

func TestCheckerProblems(t *testing.T) {
	both := startNS(t, 5, true, true)
	udpOnly := startNS(t, 0, true, false)
	closed := startNS(t, 0, false, false)
	targets := []Target{
		{NodeID: "node_a", Platform: "linux", Port: 53, Addresses: []Address{{Kind: "lan", Addr: both.addr}}},
		{NodeID: "node_b", Platform: "linux", Port: 53, Addresses: []Address{{Kind: "public", Addr: udpOnly.addr}}},
		{NodeID: "node_c", Platform: "windows", Port: 53, Addresses: []Address{{Kind: "lan", Addr: closed.addr}}},
		{NodeID: "node_d", Port: 53},
	}
	now := time.Unix(1_800_000_000, 0)
	c := New(nil, Options{
		Targets:      func(context.Context) ([]Target, error) { return targets, nil },
		LastError:    func(id string) string { return map[string]string{"node_a": "listen udp :53: bind: address already in use"}[id] },
		Cloud:        func(id string) []string { return map[string][]string{"node_d": {"cloud firewall problem"}}[id] },
		QueryTimeout: 300 * time.Millisecond,
		Now:          func() time.Time { return now },
	})
	if err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	a := c.Problems("node_a")
	if len(a) != 1 || !strings.Contains(a[0], "systemd-resolved") {
		t.Fatalf("node_a: %q", a)
	}
	b := strings.Join(c.Problems("node_b"), "\n")
	if !strings.Contains(b, "does not answer over TCP") || strings.Contains(b, "over UDP") || !strings.Contains(b, "firewall-cmd") {
		t.Fatalf("node_b: %s", b)
	}
	cc := strings.Join(c.Problems("node_c"), "\n")
	if !strings.Contains(cc, "UDP or TCP") || !strings.Contains(cc, "New-NetFirewallRule") {
		t.Fatalf("node_c: %s", cc)
	}
	d := strings.Join(c.Problems("node_d"), "\n")
	if !strings.Contains(d, "no address to check port 53") || !strings.Contains(d, "cloud firewall problem") {
		t.Fatalf("node_d: %s", d)
	}
	if res, at := c.Results("node_b"); len(res) != 1 || !res[0].UDP || res[0].TCP || !at.Equal(now) {
		t.Fatalf("results %+v %v", res, at)
	}
}

func TestClassifyAndBindError(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	addr := pc.LocalAddr().String()
	err = CheckBind(context.Background(), addr)
	if Classify(err) != BindInUse {
		t.Fatalf("classify %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"listen udp", "address already in use", "nameserver.listen", "DNSStubListener=no"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("missing %q in %s", want, msg)
		}
	}
	if !errors.Is(err, syscall.EADDRINUSE) && runtime.GOOS != "windows" {
		t.Fatalf("unwrap lost errno: %v", err)
	}
	if p := ProblemFromLastError(msg); !strings.Contains(p, "another DNS service") {
		t.Fatalf("problem %q", p)
	}
	perm := BindError("tcp", ":53", &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EACCES)})
	if Classify(perm) != BindPermission || !strings.Contains(perm.Error(), "CAP_NET_BIND_SERVICE") {
		t.Fatalf("perm %v", perm)
	}
	if p := ProblemFromLastError(perm.Error()); !strings.Contains(p, "CAP_NET_BIND_SERVICE") {
		t.Fatalf("perm problem %q", p)
	}
	win := BindError("udp", ":53", errors.New("listen udp :53: bind: Only one usage of each socket address (protocol/network address/port) is normally permitted."))
	if Classify(win) != BindInUse || ProblemFromLastError(win.Error()) == "" {
		t.Fatalf("windows %v", win)
	}
	if ProblemFromLastError("zone dnsd_x: digest mismatch") != "" || BindError("udp", ":53", nil) != nil {
		t.Fatal("non-listener errors are not listener problems")
	}
	held := BindError("udp", ":53", syscall.EADDRINUSE, "127.0.0.53:53")
	if !strings.Contains(held.Error(), "127.0.0.53:53 (the systemd-resolved stub listener)") {
		t.Fatalf("holders %v", held)
	}
	// A random UDP port's TCP twin may be taken by another process: retry.
	var ferr error
	for range 10 {
		if ferr = CheckBind(context.Background(), "127.0.0.1:0"); ferr == nil {
			break
		}
	}
	if ferr != nil {
		t.Fatalf("free port: %v", ferr)
	}
}

func TestHoldersProcNet(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	dir := t.TempDir()
	hdr := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	// 127.0.0.53:53 UDP (state 07), 0.0.0.0:53 TCP LISTEN (0A), a TCP
	// connection from port 53 (01) that is not a holder.
	files := map[string]string{
		"udp":  hdr + "  1: 3500007F:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000   991        0 1 2 0\n",
		"tcp":  hdr + "  0: 00000000:0035 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1\n  1: 0100007F:0035 0100007F:9C40 01 0 0\n",
		"udp6": hdr + "  0: 00000000000000000000000001000000:0035 00000000000000000000000000000000:0000 07 0 0\n",
		"tcp6": hdr,
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := procNet
	procNet = dir
	defer func() { procNet = old }()
	got := strings.Join(Holders(53), ",")
	if got != "127.0.0.53:53,[::1]:53,0.0.0.0:53" {
		t.Fatalf("holders %s", got)
	}
}

func TestManualSteps(t *testing.T) {
	l := strings.Join(ManualSteps("linux", 53), "\n")
	w := strings.Join(ManualSteps("windows", 53), "\n")
	for _, want := range []string{"53/udp", "53/tcp", "ufw allow", "nft add rule", "DNSStubListener"} {
		if !strings.Contains(l, want) {
			t.Fatalf("linux steps miss %q", want)
		}
	}
	if !strings.Contains(w, "-Protocol UDP -LocalPort 53") || !strings.Contains(w, "-Protocol TCP -LocalPort 53") || strings.Contains(w, "ufw") {
		t.Fatalf("windows steps %s", w)
	}
}

func TestServersAndTargetsFromStore(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	actor := apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}
	put := func(tx *store.Tx, kind apiv1.ResourceKind, id string, v any) {
		b, _ := json.Marshal(v)
		if _, err := tx.Create(kind, id, b, store.Change{Actor: actor, Summary: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	on, off := json.RawMessage(`true`), json.RawMessage(`false`)
	node := func(id, name string, groups ...string) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: id, Name: name, Membership: apiv1.MembershipApproved,
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, GroupIDs: groups}
	}
	ns1, ns2, ns3, pend := apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode)
	grp := apiv1.NewID(apiv1.PrefixGroup)
	err = st.Update(ctx, func(tx *store.Tx) error {
		put(tx, apiv1.ResourceGroup, grp, apiv1.Group{ID: grp, Name: "nameservers"})
		put(tx, apiv1.ResourceNode, ns1, node(ns1, "ns1"))
		put(tx, apiv1.ResourceNode, ns2, node(ns2, "ns2", grp))
		put(tx, apiv1.ResourceNode, ns3, node(ns3, "ns3", grp))
		p := node(pend, "pending", grp)
		p.Membership = apiv1.MembershipPending
		put(tx, apiv1.ResourceNode, pend, p)
		// ns1: own record on with a public listener; ns2: group on;
		// ns3: own record off wins over the group; cluster default off.
		put(tx, apiv1.ResourceAgentSettings, ns1, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
			apiv1.NodeKeyNameserverEnabled: on, apiv1.NodeKeyNameserverListen: json.RawMessage(`"192.0.2.10:53"`),
			apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"NS1.Example.com"`)}})
		put(tx, apiv1.ResourceAgentSettings, grp, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
			apiv1.NodeKeyNameserverEnabled: on, apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"group.example.com"`)}})
		put(tx, apiv1.ResourceAgentSettings, ns3, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
			apiv1.NodeKeyNameserverEnabled: off}})
		put(tx, apiv1.ResourceAgentSettings, apiv1.NodeDefaultsID, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
			apiv1.NodeKeyNameserverEnabled: off, apiv1.NodeKeyNameserverListen: json.RawMessage(`":5353"`)}})
		put(tx, apiv1.ResourceNodeReach, ns2, apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: ns2,
			Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleEdgeHTTP, LAN: "10.0.0.2:7403", Public: "203.0.113.2:80"}}})
		put(tx, apiv1.ResourceNodeReach, ns1, apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: ns1,
			Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleDNS, Public: "203.0.113.1:53"}}})
		d := apiv1.NewID(apiv1.PrefixDNSDomain)
		put(tx, apiv1.ResourceDNSDomain, d, apiv1.DNSDomain{Schema: apiv1.SchemaDNSDomain, ID: d, Name: "example.com",
			Backend: apiv1.DNSBackendEridian, NameserverNodeIDs: []string{ns1, ns2}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var servers []Server
	var targets []Target
	var planned, plannedNone bool
	err = st.View(ctx, func(r *store.ReadTx) error {
		var err error
		if servers, err = Servers(r); err != nil {
			return err
		}
		if targets, err = Targets(r); err != nil {
			return err
		}
		if planned, err = PlannedFor(r, []string{grp}); err != nil {
			return err
		}
		plannedNone, err = PlannedFor(r, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]Server{}
	for _, s := range servers {
		by[s.NodeID] = s
	}
	if len(servers) != 3 {
		t.Fatalf("approved servers only: %+v", servers)
	}
	if s := by[ns1]; !s.Enabled || s.Listen != "192.0.2.10:53" || s.PublicName != "ns1.example.com" || s.Port() != 53 || s.Host() != "192.0.2.10" {
		t.Fatalf("ns1 %+v", s)
	}
	if s := by[ns2]; !s.Enabled || s.PublicName != "" || s.Listen != ":5353" {
		t.Fatalf("ns2 (group on, public_name is per server, cluster listen) %+v", s)
	}
	if by[ns3].Enabled {
		t.Fatal("ns3: own off wins")
	}
	if !planned || plannedNone {
		t.Fatalf("planned %v %v", planned, plannedNone)
	}
	if len(targets) != 2 {
		t.Fatalf("targets %+v", targets)
	}
	tg := map[string]Target{}
	for _, x := range targets {
		tg[x.NodeID] = x
	}
	if x := tg[ns1]; x.Domain != "example.com" || len(x.Addresses) != 2 || x.Addresses[0] != (Address{"lan", "192.0.2.10:53"}) || x.Addresses[1] != (Address{"public", "203.0.113.1:53"}) {
		t.Fatalf("ns1 target %+v", x)
	}
	if x := tg[ns2]; x.Port != 5353 || len(x.Addresses) != 2 || x.Addresses[0].Addr != "10.0.0.2:5353" || x.Addresses[1].Addr != "203.0.113.2:5353" {
		t.Fatalf("ns2 target %+v", x)
	}
	// The default LastError reads dns_node_reports.
	rep, _ := json.Marshal(apiv1.NameserverReport{Features: []string{"nameserver"}, LastError: "listen tcp :53: bind: address already in use"})
	if err := st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO dns_node_reports (node_id, features, report, reported_at) VALUES (?, '["nameserver"]', ?, 1)`, ns1, string(rep))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c := New(auth.Static(st), Options{})
	if p := c.Problems(ns1); len(p) == 0 || !strings.Contains(p[0], "systemd-resolved") {
		t.Fatalf("problems %q", p)
	}
}
