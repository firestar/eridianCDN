// Package hostedtest runs a hosted domain end to end for tests of DNS
// providers of kind eridian (card D4): a dnshost.Service over the test's
// store and real nameserver.Node engines on 127.0.0.1 answering the
// domain's content as the controller delivers it, their reports feeding
// the controller's view. The servers' public (192.0.2.x) and LAN
// (10.0.0.x) addresses are mapped to the local listeners by Dial; a server
// taken Down closes its listener and reads offline. No real DNS.
package hostedtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/dnshost"
	"eridian/internal/nameserver"
	"eridian/internal/store"
)

// Owner is the actor of the fixture's writes.
var Owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}

// Env is a hosted domain and its nameservers.
type Env struct {
	T      testing.TB
	Ctx    context.Context
	St     *store.Store
	Hosted *dnshost.Service
	Domain apiv1.DNSDomain
	// Servers are the domain's nameservers in order.
	Servers []*Server

	mu    sync.Mutex
	reach map[string]apiv1.NodeReach
	agent map[string]apiv1.AgentSettings
}

// Server is one nameserver node.
type Server struct {
	ID, Name, PublicName string
	PublicIP, LANIP      string

	env    *Env
	dir    string
	mu     sync.Mutex
	node   *nameserver.Node
	cancel context.CancelFunc
	done   chan struct{}
	down   bool
	last   *apiv1.NameserverReport
}

// New stores n approved servers with nameserver settings and reach
// records, starts their nameserver engines and creates hosted domain name
// served by all of them.
func New(t testing.TB, st *store.Store, name string, n int) *Env {
	t.Helper()
	e := &Env{T: t, Ctx: context.Background(), St: st, reach: map[string]apiv1.NodeReach{}, agent: map[string]apiv1.AgentSettings{}}
	e.Hosted = e.NewHosted()
	var ids []string
	for i := 1; i <= n; i++ {
		sv := e.addServer(i, name)
		ids = append(ids, sv.ID)
	}
	d, err := e.Hosted.Create(e.Ctx, Owner, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: name, Backend: apiv1.DNSBackendEridian,
		NameserverNodeIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	e.Domain = d
	t.Cleanup(func() {
		for _, sv := range e.Servers {
			sv.stop()
		}
	})
	if err := e.WaitSerial(d.Serial); err != nil {
		t.Fatal(err)
	}
	return e
}

// NewHosted returns a dnshost.Service over the Env's servers (a
// controller restart makes a new one over the same store).
func (e *Env) NewHosted() *dnshost.Service {
	return dnshost.New(auth.Static(e.St), dnshost.Options{Nodes: e,
		Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			out := map[string]apiv1.NodeReach{}
			for k, v := range e.reach {
				out[k] = v
			}
			return out, nil
		},
		AgentSettings: func(*store.ReadTx) (map[string]apiv1.AgentSettings, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			out := map[string]apiv1.AgentSettings{}
			for k, v := range e.agent {
				out[k] = v
			}
			return out, nil
		}})
}

func (e *Env) addServer(i int, domain string) *Server {
	e.T.Helper()
	sv := &Server{env: e, Name: fmt.Sprintf("ns-node-%d", i), PublicName: fmt.Sprintf("ns%d.%s", i, domain),
		PublicIP: fmt.Sprintf("192.0.2.%d", 10+i), LANIP: fmt.Sprintf("10.0.0.%d", 10+i), dir: e.T.TempDir()}
	nid := apiv1.NewID(apiv1.PrefixNode)
	sv.ID = nid
	node := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: nid, Name: sv.Name, Hostname: sv.Name + ".internal",
		Fingerprint: "sha256:" + strings.Repeat("cd", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent}, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
		Version: "1.3.0", EnrolledAt: time.Now().UTC()}
	b, _ := json.Marshal(node)
	if err := e.St.Update(e.Ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceNode, nid, b, store.Change{Actor: Owner})
		return err
	}); err != nil {
		e.T.Fatal(err)
	}
	e.mu.Lock()
	e.reach[nid] = apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: nid,
		Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleDNS, LAN: sv.LANIP + ":53", Public: sv.PublicIP + ":53"}}}
	e.agent[nid] = apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
		apiv1.NodeKeyNameserverEnabled:    json.RawMessage(`true`),
		apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"` + sv.PublicName + `"`)}}
	e.mu.Unlock()
	e.Servers = append(e.Servers, sv)
	sv.start()
	return sv
}

// ---- nameserver engines ----

func (sv *Server) start() {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	sv.node = &nameserver.Node{Snapshots: snaps{sv}, Fetch: sv.env.fetch, Dir: sv.dir, Every: 20 * time.Millisecond,
		Server: &nameserver.Server{RateLimit: -1}}
	sv.cancel, sv.done, sv.down = cancel, make(chan struct{}), false
	node, done := sv.node, sv.done
	go func() { _ = node.Run(ctx); close(done) }()
}

func (sv *Server) stop() {
	sv.mu.Lock()
	cancel, done := sv.cancel, sv.done
	if sv.node != nil {
		sv.last = sv.node.Report()
	}
	sv.cancel, sv.down = nil, true
	sv.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// Down stops the server's nameserver (its listener closes) and the
// controller sees it offline.
func (sv *Server) Down() { sv.stop() }

// Up restarts it from its data directory (it answers from disk at once)
// and returns once it listens, as a restarted node's first report would
// say (card D8: without the wait a check right after Up could see it
// "not listening" under load).
func (sv *Server) Up() {
	sv.start()
	for deadline := time.Now().Add(5 * time.Second); sv.Addr() == "" && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
}

// Addr is the local address it answers on ("" while down or not bound).
func (sv *Server) Addr() string {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	if sv.down || sv.node == nil {
		return ""
	}
	r := sv.node.Report()
	if r == nil || !r.Listening {
		return ""
	}
	return r.Listen
}

type snaps struct{ sv *Server }

// Snapshot is the server's ClusterSnapshot.nameserver as the controller
// builds it: every hosted domain listing the server, with content.
func (s snaps) Snapshot() (apiv1.ClusterSnapshot, bool) {
	e := s.sv.env
	ns := &apiv1.NodeNameserver{Listen: "127.0.0.1:0", PublicName: s.sv.PublicName}
	err := e.St.View(e.Ctx, func(r *store.ReadTx) error {
		page, err := r.List(apiv1.ResourceDNSDomain, "", 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			var d apiv1.DNSDomain
			if json.Unmarshal(res.Data, &d) != nil || d.Backend != apiv1.DNSBackendEridian || !contains(d.NameserverNodeIDs, s.sv.ID) {
				continue
			}
			rows, err := r.Query(`SELECT serial, sha256, length(content) FROM dns_zone_content WHERE domain_id = ?`, d.ID)
			if err != nil {
				return err
			}
			for rows.Next() {
				var serial, size int64
				var sum string
				if err := rows.Scan(&serial, &sum, &size); err != nil {
					rows.Close()
					return err
				}
				ns.Domains = append(ns.Domains, apiv1.NodeDNSDomain{ID: d.ID, Name: d.Name, Serial: uint32(serial), SHA256: sum, Size: size})
			}
			rows.Close()
		}
		return nil
	})
	if err != nil {
		return apiv1.ClusterSnapshot{}, false
	}
	return apiv1.ClusterSnapshot{Nameserver: ns}, true
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// fetch is GET /node/v1/dns/zones/{id}/{sha256}.
func (e *Env) fetch(ctx context.Context, id, sum string, limit int64, dst io.Writer) (int64, error) {
	var body []byte
	err := e.St.View(ctx, func(r *store.ReadTx) error {
		rows, err := r.Query(`SELECT content FROM dns_zone_content WHERE domain_id = ? AND sha256 = ?`, id, sum)
		if err != nil {
			return err
		}
		defer rows.Close()
		if rows.Next() {
			return rows.Scan(&body)
		}
		return apiv1.NewError(apiv1.CodeNotFound, "content moved on")
	})
	if err != nil {
		return 0, err
	}
	return io.Copy(dst, io.LimitReader(bytes.NewReader(body), limit))
}

// Nameserver is the controller's view of server id (dnshost.Nodes).
func (e *Env) Nameserver(id string) control.NameserverView {
	for _, sv := range e.Servers {
		if sv.ID != id {
			continue
		}
		sv.mu.Lock()
		defer sv.mu.Unlock()
		if sv.down || sv.node == nil {
			return control.NameserverView{Report: sv.last, ReportedAt: time.Now().Add(-time.Minute), Conn: apiv1.ConnOffline, Version: "1.3.0"}
		}
		return control.NameserverView{Report: sv.node.Report(), ReportedAt: time.Now(), Conn: apiv1.ConnOnline, Version: "1.3.0"}
	}
	return control.NameserverView{}
}

// Dial maps the servers' public and LAN addresses (port 53) to their
// local listeners (acmedns.Options.Dial); a server that is down refuses.
func (e *Env) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	for _, sv := range e.Servers {
		if (host != sv.PublicIP && host != sv.LANIP) || port != "53" {
			continue
		}
		local := sv.Addr()
		if local == "" {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused (server down)")}
		}
		var d net.Dialer
		return d.DialContext(ctx, network, local)
	}
	return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("no route to %s in the test network", addr)}
}

// WaitSerial waits until every server that is up reports serial (or
// later) for the domain.
func (e *Env) WaitSerial(serial uint32) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		pending := ""
		for _, sv := range e.Servers {
			if sv.Addr() == "" {
				if sv.isDown() {
					continue
				}
				pending = sv.Name + " not listening"
				break
			}
			got := uint32(0)
			if r := sv.report(); r != nil {
				for _, d := range r.Domains {
					if d.ID == e.Domain.ID || e.Domain.ID == "" {
						got = d.Serial
					}
				}
			}
			if got != serial && int32(got-serial) <= 0 {
				pending = fmt.Sprintf("%s at serial %d", sv.Name, got)
				break
			}
		}
		if pending == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("serial %d not served: %s", serial, pending)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (sv *Server) isDown() bool {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	return sv.down
}

func (sv *Server) report() *apiv1.NameserverReport {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	if sv.node == nil {
		return nil
	}
	return sv.node.Report()
}

// Query asks server sv over UDP for name's typ records (presentation
// form of each answer's data; TXT strings joined).
func (sv *Server) Query(name string, typ uint16) ([]string, int, error) {
	addr := sv.Addr()
	if addr == "" {
		return nil, 0, errors.New(sv.Name + " is down")
	}
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), typ)
	m.RecursionDesired = false
	c := &dns.Client{Net: "udp", Timeout: 2 * time.Second}
	r, _, err := c.Exchange(m, addr)
	if err != nil {
		return nil, 0, err
	}
	var out []string
	for _, rr := range r.Answer {
		if rr.Header().Rrtype != typ {
			continue
		}
		switch v := rr.(type) {
		case *dns.TXT:
			out = append(out, strings.Join(v.Txt, ""))
		case *dns.A:
			out = append(out, v.A.String())
		case *dns.AAAA:
			out = append(out, v.AAAA.String())
		default:
			out = append(out, strings.TrimPrefix(rr.String(), rr.Header().String()))
		}
	}
	return out, r.Rcode, nil
}

// LookupTXT is how a CA sees TXT name: it asks one of the domain's
// nameservers (the first that is up).
func (e *Env) LookupTXT(name string) ([]string, error) {
	for _, sv := range e.Servers {
		if sv.Addr() != "" {
			vs, _, err := sv.Query(name, dns.TypeTXT)
			return vs, err
		}
	}
	return nil, errors.New("no nameserver is up")
}

// Records reads the domain's stored sets (owners included).
func (e *Env) Records() []apiv1.DNSRecordSet {
	e.T.Helper()
	l, err := e.Hosted.Records(e.Ctx, e.Domain.ID, dnshost.RecordQuery{})
	if err != nil {
		e.T.Fatal(err)
	}
	return l.Items
}

// Set returns the domain's set at relative name and type (nil: none).
func (e *Env) Set(name string, typ apiv1.RecordType) *apiv1.DNSRecordSet {
	e.T.Helper()
	rs, err := e.Hosted.HostedSet(e.Ctx, e.Domain.ID, name, typ)
	if err != nil {
		e.T.Fatal(err)
	}
	return rs
}

// Current re-reads the domain.
func (e *Env) Current() apiv1.DNSDomain {
	e.T.Helper()
	d, err := e.Hosted.Get(e.Ctx, e.Domain.ID)
	if err != nil {
		e.T.Fatal(err)
	}
	return d
}

// History lists the domain's history entries, newest first.
func (e *Env) History() []apiv1.DNSHistoryEntry {
	e.T.Helper()
	p, err := e.Hosted.History(e.Ctx, e.Domain.ID, dnshost.HistoryQuery{Limit: 200})
	if err != nil {
		e.T.Fatal(err)
	}
	return p.Items
}

// UserSet applies a user change to the domain (upsert).
func (e *Env) UserSet(name string, typ apiv1.RecordType, values ...string) error {
	d := e.Current()
	_, err := e.Hosted.Apply(e.Ctx, Owner, d.ID, apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: d.Revision,
		Changes: []apiv1.DNSChange{{Op: apiv1.DNSUpsert, Name: name, Type: typ, Values: values}}})
	return err
}

// Path returns where server sv keeps its content.

// SetEnabled turns server sv's nameserver.enabled on or off (the
// controller then reads it as not serving).
func (sv *Server) SetEnabled(on bool) {
	e := sv.env
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.agent[sv.ID]
	vals := map[string]json.RawMessage{}
	for k, v := range a.Values {
		vals[k] = v
	}
	vals[apiv1.NodeKeyNameserverEnabled] = json.RawMessage(fmt.Sprint(on))
	a.Values = vals
	e.agent[sv.ID] = a
}
func (sv *Server) Path() string { return filepath.Join(sv.dir, sv.env.Domain.ID+".json") }
