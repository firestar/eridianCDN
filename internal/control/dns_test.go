package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// dnsAuth admits every request as the node named by header X-Node.
type dnsAuth struct{ nodes map[string]apiv1.NodeIdentity }

type nodeKey struct{}

func (a dnsAuth) RequireNode(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, ok := a.nodes[r.Header.Get("X-Node")]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), nodeKey{}, n)))
	})
}

func dnsFrom(ctx context.Context) (apiv1.NodeIdentity, bool) {
	n, ok := ctx.Value(nodeKey{}).(apiv1.NodeIdentity)
	return n, ok
}

// hostedDomain stores a hosted domain and its content row directly (the
// dnshost service writes them in production).
func (f *fixture) hostedDomain(name string, serial uint32, ns ...string) (apiv1.DNSDomain, []byte) {
	f.t.Helper()
	d := apiv1.DNSDomain{Schema: apiv1.SchemaDNSDomain, ID: apiv1.NewID(apiv1.PrefixDNSDomain), Name: name, Backend: apiv1.DNSBackendEridian,
		NameserverNodeIDs: ns, Serial: serial, CreatedAt: f.clock.Now().UTC()}
	body := f.zoneContent(d, serial)
	d.SHA256 = apiv1.NameserverZoneDigest(body)
	b, _ := json.Marshal(d)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.Create(apiv1.ResourceDNSDomain, d.ID, b, store.Change{Actor: f.owner}); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO dns_zone_content (domain_id, serial, sha256, content, generated_at) VALUES (?, ?, ?, ?, 0)`,
			d.ID, int64(serial), d.SHA256, body)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return d, body
}

func (f *fixture) zoneContent(d apiv1.DNSDomain, serial uint32) []byte {
	z := apiv1.NameserverZone{Schema: apiv1.SchemaNameserverZone, DomainID: d.ID, Name: d.Name, Serial: serial,
		SOA: apiv1.DNSSOA{}.EffectiveSOA(d.Name, "ns1.example.net"), Nameservers: []string{"ns1.example.net"},
		RecordSets: []apiv1.NameserverRecordSet{{Name: "www", Type: apiv1.RecordA, TTL: 300, Values: []string{"192.0.2.1"}}}, GeneratedAt: time.Unix(0, 0).UTC()}
	if err := z.Validate(); err != nil {
		f.t.Fatal(err)
	}
	b, _ := json.Marshal(z)
	return b
}

// setContent replaces a domain's content with another serial.
func (f *fixture) setContent(d apiv1.DNSDomain, serial uint32) string {
	f.t.Helper()
	body := f.zoneContent(d, serial)
	sum := apiv1.NameserverZoneDigest(body)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE dns_zone_content SET serial = ?, sha256 = ?, content = ? WHERE domain_id = ?`, int64(serial), sum, body, d.ID)
		if err != nil {
			return err
		}
		// A real change also rewrites the domain resource (event log moves).
		res, err := tx.Get(apiv1.ResourceDNSDomain, d.ID)
		if err != nil {
			return err
		}
		d.Serial, d.SHA256 = serial, sum
		b, _ := json.Marshal(d)
		_, err = tx.Update(apiv1.ResourceDNSDomain, d.ID, res.Revision, b, store.Change{Actor: f.owner})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return sum
}

func nsSettings(vals map[string]map[string]json.RawMessage) func(*store.ReadTx) (map[string]apiv1.AgentSettings, error) {
	return func(*store.ReadTx) (map[string]apiv1.AgentSettings, error) {
		out := map[string]apiv1.AgentSettings{}
		for id, v := range vals {
			out[id] = apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: v}
		}
		return out, nil
	}
}

// TestNameserverDelivery: the snapshot field goes only to servers that
// report the feature and have the nameserver on; the keys never reach
// node_settings; the content is fetched by digest, only by named servers;
// a restarted controller remembers the reports.
func TestNameserverDelivery(t *testing.T) {
	f := newFixture(t)
	_, a := f.node("ns-a")
	_, b := f.node("ns-b") // a build without the nameserver
	_, c := f.node("ns-c") // the nameserver off
	on := map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`),
		apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"ns1.example.net"`), apiv1.NodeKeyLogLevel: json.RawMessage(`"debug"`)}
	settings := nsSettings(map[string]map[string]json.RawMessage{a.ID: on, b.ID: on,
		c.ID: {apiv1.NodeKeyNameserverEnabled: json.RawMessage(`false`)}})
	f.svc.opts.AgentSettings = settings
	d, body := f.hostedDomain("example.com", 2026122101, a.ID, b.ID, c.ID)
	seq := uint64(0)
	beat := func(n apiv1.NodeIdentity, rep *apiv1.NameserverReport) {
		t.Helper()
		seq++
		hb := heartbeat(n, "boot-aaaaaaaa", seq, 0)
		hb.Nameserver = rep
		if err := hb.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Exchange(f.ctx, n, hb); err != nil {
			t.Fatal(err)
		}
	}
	ns := func(id string) *apiv1.NodeNameserver {
		snap, ok := f.svc.Snapshot(id)
		if !ok {
			return nil
		}
		return snap.Nameserver
	}
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	if ns(a.ID) != nil {
		t.Fatal("a server never heard from got the field")
	}
	rep := &apiv1.NameserverReport{Features: []string{apiv1.FeatureNameserver, apiv1.FeatureDNSAlias}, Listening: true, Listen: ":53"}
	beat(a, rep)
	beat(b, nil)
	beat(c, rep)
	waitFor(t, "the nameserver field", func() bool { return ns(a.ID) != nil })
	got := ns(a.ID)
	if got.Listen != ":53" || got.PublicName != "ns1.example.net" || len(got.Domains) != 1 || got.Domains[0].ID != d.ID ||
		got.Domains[0].SHA256 != d.SHA256 || got.Domains[0].Size != int64(len(body)) || got.Domains[0].Serial != 2026122101 {
		t.Fatalf("field %+v", got)
	}
	if ns(b.ID) != nil || ns(c.ID) != nil {
		t.Error("unsupported or disabled servers got the field")
	}
	for _, n := range []apiv1.NodeIdentity{a, b, c} {
		snap, _ := f.svc.Snapshot(n.ID)
		if err := snap.Validate(); err != nil {
			t.Fatalf("%s: %v", n.Name, err)
		}
		if snap.NodeSettings != nil {
			for k := range snap.NodeSettings.Values {
				if apiv1.IsNameserverKey(k) {
					t.Errorf("%s: %s delivered in node_settings", n.Name, k)
				}
			}
		}
	}
	if snap, _ := f.svc.Snapshot(a.ID); snap.NodeSettings == nil || string(snap.NodeSettings.Values[apiv1.NodeKeyLogLevel]) != `"debug"` {
		t.Error("other node keys are still delivered")
	}
	// Content fetch over the node routes.
	mux := http.NewServeMux()
	f.svc.nodeDNSRoutes(mux, dnsAuth{nodes: map[string]apiv1.NodeIdentity{"a": a, "b": b}}, dnsFrom)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	get := func(node, id, sum string) (int, []byte, http.Header) {
		req, _ := http.NewRequest("GET", srv.URL+"/node/v1/dns/zones/"+id+"/"+sum, nil)
		req.Header.Set("X-Node", node)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b, res.Header
	}
	if code, got, h := get("a", d.ID, d.SHA256); code != 200 || string(got) != string(body) || h.Get("ETag") != `"`+d.SHA256+`"` || h.Get("Cache-Control") != "no-store" {
		t.Errorf("fetch: %d %s", code, h)
	}
	if code, _, _ := get("b", d.ID, d.SHA256); code != http.StatusForbidden {
		t.Errorf("unnamed server: %d", code)
	}
	if code, _, _ := get("a", d.ID, strings.Repeat("0", 64)); code != http.StatusForbidden {
		t.Errorf("other digest: %d", code)
	}
	// The content moved on: the old digest is gone until the snapshot follows.
	f.svc.mu.Lock()
	old := *f.svc.nodes[a.ID].snap.Nameserver
	f.svc.mu.Unlock()
	sum := f.setContent(d, 2026122102)
	if code, _, _ := get("a", d.ID, old.Domains[0].SHA256); code != http.StatusNotFound && code != http.StatusForbidden {
		t.Errorf("moved content: %d", code)
	}
	waitFor(t, "the new digest", func() bool { n := ns(a.ID); return n != nil && n.Domains[0].SHA256 == sum })
	if code, _, _ := get("a", d.ID, sum); code != 200 {
		t.Errorf("new content: %d", code)
	}
	// Downgrade: no report any more, so no field; the report is kept.
	beat(a, nil)
	waitFor(t, "the field to go", func() bool { return ns(a.ID) == nil })
	if v := f.svc.Nameserver(a.ID); v.Report == nil || len(v.Report.Features) != 0 || v.Conn != apiv1.ConnOnline {
		t.Errorf("view after downgrade %+v", v)
	}
	beat(a, rep)
	waitFor(t, "the field to return", func() bool { return ns(a.ID) != nil })
	// Restart: the stored report is enough before any heartbeat.
	waitFor(t, "the report to be stored", func() bool {
		var features string
		_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
			return r.QueryRow(`SELECT features FROM dns_node_reports WHERE node_id = ?`, a.ID).Scan(&features)
		})
		return features == `["alias","nameserver"]`
	})
	opts := testOptions(f.clock)
	opts.AgentSettings = settings
	s2 := New(auth.Static(f.st), opts)
	if err := s2.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	if snap, _ := s2.Snapshot(a.ID); snap.Nameserver == nil || snap.Nameserver.Domains[0].SHA256 != sum {
		t.Errorf("after restart %+v", snap.Nameserver)
	}
}

// TestNameserverDeliveryAt500: with 500 servers and one domain on two of
// them, a content change moves the revision of those two only; servers
// that are not nameservers never see a different snapshot.
func TestNameserverDeliveryAt500(t *testing.T) {
	f := newFixture(t)
	var ids []string
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		for i := range 500 {
			n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: fmt.Sprintf("n%03d", i), Hostname: fmt.Sprintf("n%03d", i),
				Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
				Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
				Version: "1.3.0", EnrolledAt: f.clock.Now().UTC()}
			b, _ := json.Marshal(n)
			if _, err := tx.Create(apiv1.ResourceNode, n.ID, b, store.Change{Actor: f.owner}); err != nil {
				return err
			}
			ids = append(ids, n.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	on := map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`)}
	f.svc.opts.AgentSettings = nsSettings(map[string]map[string]json.RawMessage{ids[0]: on, ids[1]: on})
	f.svc.mu.Lock()
	for _, id := range ids[:2] {
		f.svc.dnsEntriesLocked()[id] = &nsEntry{rep: apiv1.NameserverReport{Features: []string{apiv1.FeatureNameserver}}, at: f.clock.Now()}
	}
	f.svc.mu.Unlock()
	d, _ := f.hostedDomain("example.com", 2026122101, ids[0], ids[1])
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	revs := func() map[string]uint64 {
		out := map[string]uint64{}
		for _, id := range ids {
			s, _ := f.svc.Snapshot(id)
			out[id] = s.Revision
		}
		return out
	}
	before := revs()
	start := time.Now()
	f.setContent(d, 2026122102)
	if err := f.svc.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	after := revs()
	moved := 0
	for _, id := range ids {
		if after[id] != before[id] {
			moved++
			if id != ids[0] && id != ids[1] {
				t.Errorf("unassigned server %s got a new revision", id)
			}
		}
	}
	if moved != 2 {
		t.Errorf("%d revisions moved, want 2", moved)
	}
	t.Logf("rebuild of 500 servers after a content change: %v", took)
}
