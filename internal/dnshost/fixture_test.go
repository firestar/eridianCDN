package dnshost

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/store"
)

var owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}

type fakeAlerts struct {
	mu     sync.Mutex
	open   map[string]apiv1.Alert
	raises int
}

func (a *fakeAlerts) RaiseAlert(_ context.Context, al apiv1.Alert) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open[al.Key] = al
	a.raises++
	return nil
}

func (a *fakeAlerts) ResolveAlert(_ context.Context, key, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.open, key)
	return nil
}

func (a *fakeAlerts) has(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.open[key]
	return ok
}

type fakeNodes struct {
	mu    sync.Mutex
	views map[string]control.NameserverView
}

func (n *fakeNodes) Nameserver(id string) control.NameserverView {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.views[id]
}

func (n *fakeNodes) set(id string, fn func(*control.NameserverView)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	v := n.views[id]
	fn(&v)
	n.views[id] = v
}

type fixture struct {
	t      *testing.T
	ctx    context.Context
	st     *store.Store
	svc    *Service
	nodes  *fakeNodes
	alerts *fakeAlerts
	now    time.Time
	mu     sync.Mutex
	reach  map[string]apiv1.NodeReach
	agent  map[string]apiv1.AgentSettings
	res    *Resolver
	dns    *fakeDNS
	sfo    string
	ams    string
	dbPath string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), nodes: &fakeNodes{views: map[string]control.NameserverView{}},
		alerts: &fakeAlerts{open: map[string]apiv1.Alert{}}, now: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
		reach: map[string]apiv1.NodeReach{}, agent: map[string]apiv1.AgentSettings{},
		sfo: apiv1.NewID(apiv1.PrefixSite), ams: apiv1.NewID(apiv1.PrefixSite)}
	f.dbPath = filepath.Join(t.TempDir(), "eridian.db")
	st, err := store.Open(f.ctx, f.dbPath, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.dns = newFakeDNS()
	f.res = &Resolver{Exchange: f.dns.exchange, Parent: func(context.Context, string) (string, []string, error) {
		return "test", []string{"192.0.2.53:53"}, nil
	}, LookupHost: func(_ context.Context, h string) ([]string, error) {
		return nil, &apiv1.Error{Code: apiv1.CodeNotFound, Message: "no such host " + h}
	}}
	f.svc = f.newService()
	f.put(apiv1.ResourceSite, f.sfo, apiv1.Site{Schema: apiv1.SchemaSite, ID: f.sfo, Name: "sfo"})
	f.put(apiv1.ResourceSite, f.ams, apiv1.Site{Schema: apiv1.SchemaSite, ID: f.ams, Name: "ams"})
	return f
}

func (f *fixture) newService() *Service {
	return New(auth.Static(f.st), Options{Nodes: f.nodes, Alerts: f.alerts, Now: func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}, Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := map[string]apiv1.NodeReach{}
		for k, v := range f.reach {
			out[k] = v
		}
		return out, nil
	}, AgentSettings: func(*store.ReadTx) (map[string]apiv1.AgentSettings, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := map[string]apiv1.AgentSettings{}
		for k, v := range f.agent {
			out[k] = v
		}
		return out, nil
	}, Resolver: f.res})
}

func (f *fixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *fixture) put(kind apiv1.ResourceKind, id string, v any) {
	f.t.Helper()
	b, _ := json.Marshal(v)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		res, err := tx.Get(kind, id)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			_, err = tx.Create(kind, id, b, store.Change{Actor: owner})
			return err
		}
		if err != nil {
			return err
		}
		_, err = tx.Update(kind, id, res.Revision, b, store.Change{Actor: owner})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

// server stores an approved server with a public address (reach role
// dns), nameserver settings and a nameserver report with features.
func (f *fixture) server(name, site, addr, public string, features ...string) apiv1.NodeIdentity {
	f.t.Helper()
	n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name + ".internal",
		Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, SiteID: site, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
		Version: "test", EnrolledAt: f.now}
	f.put(apiv1.ResourceNode, n.ID, n)
	f.mu.Lock()
	if addr != "" {
		f.reach[n.ID] = apiv1.NodeReach{Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: n.ID,
			Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleDNS, LAN: "10.0.0.2:53", Public: addr + ":53"}}}
	}
	vals := map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`)}
	if public != "" {
		vals[apiv1.NodeKeyNameserverPublicName] = json.RawMessage(`"` + public + `"`)
	}
	f.agent[n.ID] = apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: vals}
	f.mu.Unlock()
	if len(features) > 0 {
		f.nodes.set(n.ID, func(v *control.NameserverView) {
			v.Report = &apiv1.NameserverReport{Features: features, Listening: true, Listen: ":53"}
			v.ReportedAt, v.Conn, v.Version = f.now, apiv1.ConnOnline, "1.3.0"
		})
	} else {
		f.nodes.set(n.ID, func(v *control.NameserverView) { v.Conn, v.Version = apiv1.ConnOnline, "1.2.1" })
	}
	return n
}

// serving makes node id report domain d at serial.
func (f *fixture) serving(id string, d apiv1.DNSDomain, serial uint32) {
	f.nodes.set(id, func(v *control.NameserverView) {
		rep := *v.Report
		rep.Domains = []apiv1.NameserverDomainReport{{ID: d.ID, Serial: serial, SHA256: d.SHA256, State: apiv1.NSServing}}
		v.Report = &rep
	})
}

func (f *fixture) hosted(name string, ns ...string) apiv1.DNSDomain {
	f.t.Helper()
	d, err := f.svc.Create(f.ctx, owner, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: name, Backend: apiv1.DNSBackendEridian,
		NameserverNodeIDs: ns})
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func cs(rev uint64, changes ...apiv1.DNSChange) apiv1.DNSChangeSet {
	return apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: rev, Changes: changes}
}

func upsert(name string, t apiv1.RecordType, values ...string) apiv1.DNSChange {
	return apiv1.DNSChange{Op: apiv1.DNSUpsert, Name: name, Type: t, Values: values}
}

func (f *fixture) apply(id string, changes ...apiv1.DNSChange) apiv1.DNSChangeResult {
	f.t.Helper()
	d, err := f.svc.Get(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := f.svc.Apply(f.ctx, owner, id, cs(d.Revision, changes...))
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

// ---- fake DNS servers for delegation and move checks ----

type fakeZone struct {
	authoritative bool
	soaSerial     uint32
	records       map[string][]dnsmessage.Resource // "name/TYPE" -> answers
}

type fakeDNS struct {
	mu      sync.Mutex
	parent  map[string][]string // domain -> NS names the parent lists
	glue    map[string]string   // ns name -> IPv4 glue
	ds      map[string]bool
	servers map[string]*fakeZone // addr (ip:53) -> zone it answers
	queries int
}

func newFakeDNS() *fakeDNS {
	return &fakeDNS{parent: map[string][]string{}, glue: map[string]string{}, ds: map[string]bool{}, servers: map[string]*fakeZone{}}
}

func mustName(s string) dnsmessage.Name {
	return dnsmessage.MustNewName(strings.TrimSuffix(s, ".") + ".")
}

func (d *fakeDNS) exchange(_ context.Context, _ string, addr string, msg []byte) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queries++
	var q dnsmessage.Message
	if err := q.Unpack(msg); err != nil {
		return nil, err
	}
	if q.Header.RecursionDesired {
		return nil, &apiv1.Error{Code: apiv1.CodeInternal, Message: "the controller asked with RD set"}
	}
	qq := q.Questions[0]
	name := strings.TrimSuffix(strings.ToLower(qq.Name.String()), ".")
	ans := dnsmessage.Message{Header: dnsmessage.Header{ID: q.Header.ID, Response: true}, Questions: q.Questions}
	if addr == "192.0.2.53:53" { // the parent
		switch qq.Type {
		case dnsmessage.TypeNS:
			for _, ns := range d.parent[name] {
				ans.Authorities = append(ans.Authorities, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: qq.Name, Class: dnsmessage.ClassINET, TTL: 3600},
					Body: &dnsmessage.NSResource{NS: mustName(ns)}})
				if ip, ok := d.glue[ns]; ok {
					a := [4]byte{}
					copy(a[:], parseIP4(ip))
					ans.Additionals = append(ans.Additionals, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: mustName(ns), Class: dnsmessage.ClassINET, TTL: 3600},
						Body: &dnsmessage.AResource{A: a}})
				}
			}
		case typeDS:
			if d.ds[name] {
				ans.Answers = append(ans.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: qq.Name, Type: typeDS, Class: dnsmessage.ClassINET, TTL: 3600},
					Body: &dnsmessage.UnknownResource{Type: typeDS, Data: []byte{0x30, 0x39, 8, 2, 1, 2, 3, 4}}})
			}
		}
		return ans.Pack()
	}
	z := d.servers[addr]
	if z == nil {
		return nil, &apiv1.Error{Code: apiv1.CodeUnavailable, Message: "timeout"}
	}
	ans.Header.Authoritative = z.authoritative
	if qq.Type == dnsmessage.TypeSOA {
		ans.Answers = append(ans.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: qq.Name, Class: dnsmessage.ClassINET, TTL: 3600},
			Body: &dnsmessage.SOAResource{NS: mustName("ns1." + name), MBox: mustName("hostmaster." + name), Serial: z.soaSerial, Refresh: 3600, Retry: 600, Expire: 1209600, MinTTL: 300}})
	}
	ans.Answers = append(ans.Answers, z.records[name+"/"+qq.Type.String()]...)
	return ans.Pack()
}

// provider is a fake authoritative server answering A and TXT records
// ("name/TypeA" -> value).
func provider(records map[string]string) *fakeZone {
	z := &fakeZone{authoritative: true, soaSerial: 1, records: map[string][]dnsmessage.Resource{}}
	for k, v := range records {
		name, typ, _ := strings.Cut(k, "/")
		h := dnsmessage.ResourceHeader{Name: mustName(name), Class: dnsmessage.ClassINET, TTL: 300}
		switch typ {
		case "TypeA":
			var a [4]byte
			copy(a[:], parseIP4(v))
			z.records[k] = append(z.records[k], dnsmessage.Resource{Header: h, Body: &dnsmessage.AResource{A: a}})
		case "TypeTXT":
			z.records[k] = append(z.records[k], dnsmessage.Resource{Header: h, Body: &dnsmessage.TXTResource{TXT: []string{v}}})
		}
	}
	return z
}

func parseIP4(s string) []byte {
	var out []byte
	for _, p := range strings.Split(s, ".") {
		n := 0
		for _, c := range p {
			n = n*10 + int(c-'0')
		}
		out = append(out, byte(n))
	}
	return out
}
