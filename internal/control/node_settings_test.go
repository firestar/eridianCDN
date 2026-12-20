package control

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

func credID(n int) string {
	return apiv1.PrefixStoredCredential + "_0" + string(rune('0'+n)) + "00000000000000000000000000"[:24]
}

// TestOriginCredentialScoping (card ST3): snapshots reference only the
// stored credentials the node's services use (by ID or by imported
// name); fetches answer only references in the node's current snapshot,
// so an edge that stops serving the service (or another edge) never gets
// the keys, and a revoked reference is refused at once.
func TestOriginCredentialScoping(t *testing.T) {
	media := apiv1.NodeOriginCredential{ID: credID(1), Name: "media-ro", Revision: 3}
	logs := apiv1.NodeOriginCredential{ID: credID(2), Name: "logs", Revision: 1}
	creds := map[string]apiv1.NodeOriginCredential{media.ID: media, logs.ID: logs}

	svc := func(refs ...string) apiv1.NodeService {
		var eps []apiv1.OriginEndpoint
		for _, r := range refs {
			eps = append(eps, apiv1.OriginEndpoint{CredentialRef: r})
		}
		return apiv1.NodeService{ServiceID: "svc_x", Endpoints: eps}
	}
	if got := originRefs([]apiv1.NodeService{svc(media.ID, "edge-file-only")}, creds); len(got) != 1 || got[0] != media {
		t.Fatalf("by ID: %+v", got)
	}
	if got := originRefs([]apiv1.NodeService{svc("logs")}, creds); len(got) != 1 || got[0] != logs {
		t.Fatalf("by imported name: %+v", got)
	}
	if got := originRefs(nil, creds); len(got) != 0 {
		t.Fatalf("edge without services got %+v", got)
	}
	// Registry: an ID is bound like its name (card 26b).
	reg := expandRegistry(map[string][]string{"media-ro": {"cust_a"}}, creds)
	if o := reg[media.ID]; len(o) != 1 || o[0] != "cust_a" {
		t.Fatalf("registry %v", reg)
	}

	keys := map[string]apiv1.OriginKeys{media.ID: {AccessKeyID: "AKMEDIA", SecretAccessKey: "s1"}, logs.ID: {AccessKeyID: "AKLOGS", SecretAccessKey: "s2"}}
	s := &Service{log: slog.New(slog.DiscardHandler), now: time.Now, nodes: map[string]*nodeState{},
		opts: Options{OriginCredentialKeys: func(_ context.Context, id string) (apiv1.OriginKeys, error) { return keys[id], nil }}}
	approved := apiv1.NodeIdentity{Membership: apiv1.MembershipApproved}
	s.nodes["node_edge"] = &nodeState{snap: &apiv1.ClusterSnapshot{Node: approved, OriginCredentials: []apiv1.NodeOriginCredential{media}}}
	s.nodes["node_other"] = &nodeState{snap: &apiv1.ClusterSnapshot{Node: approved}}
	s.nodes["node_revoked"] = &nodeState{snap: &apiv1.ClusterSnapshot{Node: apiv1.NodeIdentity{Membership: apiv1.MembershipRevoked},
		OriginCredentials: []apiv1.NodeOriginCredential{media}}}
	fetch := func(node string, ids ...string) apiv1.OriginCredentialBundle {
		b, err := s.FetchOriginCredentials(context.Background(), node, apiv1.OriginCredentialFetch{Schema: apiv1.SchemaOriginCredentialFetch, IDs: ids})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	b := fetch("node_edge", media.ID, logs.ID)
	if len(b.Credentials) != 1 || b.Credentials[0].ID != media.ID || b.Credentials[0].AccessKeyID != "AKMEDIA" || len(b.Missing) != 1 || b.Missing[0] != logs.ID {
		t.Fatalf("edge fetch %+v", b)
	}
	if b := fetch("node_other", media.ID); len(b.Credentials) != 0 {
		t.Fatalf("edge not serving the service got keys: %+v", b)
	}
	if b := fetch("node_revoked", media.ID); len(b.Credentials) != 0 {
		t.Fatalf("revoked node got keys: %+v", b)
	}
	if b := fetch("node_unknown", media.ID); len(b.Credentials) != 0 {
		t.Fatalf("unknown node got keys: %+v", b)
	}
	// Service removed from the edge: the next snapshot drops the
	// reference and the controller refuses at once.
	s.nodes["node_edge"].snap = &apiv1.ClusterSnapshot{Node: approved}
	if b := fetch("node_edge", media.ID); len(b.Credentials) != 0 {
		t.Fatalf("revoked reference still answered: %+v", b)
	}
	if e := s.OriginCredentialEdges(); len(e) != 1 || len(e[media.ID]) != 1 || e[media.ID][0] != "node_revoked" {
		t.Fatalf("edges %v", e)
	}
}

// TestOriginCredentialSnapshotsOnlyServingEdges (card ST6): built
// snapshots reference a stored origin credential only for approved edges
// the proxy service is placed on. Agent or lookup nodes, held/revoked
// edges, edges outside the placement and excluded edges get no reference,
// so their fetches are refused (FetchOriginCredentials answers only
// references in the node's current snapshot).
func TestOriginCredentialSnapshotsOnlyServingEdges(t *testing.T) {
	media := apiv1.NodeOriginCredential{ID: credID(5), Name: "media-ro", Revision: 2}
	svc := apiv1.Service{ID: "svc_media", Revision: 1, Domains: []string{"media.example.com"},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{"site_a"}, ExcludeNodeIDs: []string{"node_excluded"}},
		Origin:  apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{CredentialRef: media.ID}}}}
	cs := clusterState{services: []apiv1.Service{svc}, originCreds: map[string]apiv1.NodeOriginCredential{media.ID: media}}
	node := func(id string, m apiv1.MembershipState, d apiv1.DeliveryState, site string, roles ...apiv1.Role) apiv1.NodeIdentity {
		return apiv1.NodeIdentity{ID: id, Membership: m, Delivery: d, SiteID: site, Roles: roles}
	}
	approved, active := apiv1.MembershipApproved, apiv1.DeliveryActive
	cases := []struct {
		n    apiv1.NodeIdentity
		want bool
	}{
		{node("node_serving", approved, active, "site_a", apiv1.RoleEdge), true},
		{node("node_serving_all", approved, active, "site_a", apiv1.RoleAgent, apiv1.RoleLookup, apiv1.RoleEdge), true},
		{node("node_draining", approved, apiv1.DeliveryDraining, "site_a", apiv1.RoleEdge), true},
		{node("node_agent", approved, active, "site_a", apiv1.RoleAgent), false},
		{node("node_lookup", approved, active, "site_a", apiv1.RoleLookup), false},
		{node("node_other_site", approved, active, "site_b", apiv1.RoleEdge), false},
		{node("node_excluded", approved, active, "site_a", apiv1.RoleEdge), false},
		{node("node_held", approved, apiv1.DeliveryHeld, "site_a", apiv1.RoleEdge), false},
		{node("node_pending", apiv1.MembershipPending, apiv1.DeliveryHeld, "site_a", apiv1.RoleEdge), false},
		{node("node_revoked", apiv1.MembershipRevoked, active, "site_a", apiv1.RoleEdge), false},
	}
	s := &Service{log: slog.New(slog.DiscardHandler), now: time.Now, nodes: map[string]*nodeState{},
		opts: Options{OriginCredentialKeys: func(_ context.Context, id string) (apiv1.OriginKeys, error) {
			return apiv1.OriginKeys{AccessKeyID: "AKMEDIA", SecretAccessKey: "secret"}, nil
		}}}
	for _, c := range cases {
		snap, _ := build(cs, c.n)
		got := len(snap.OriginCredentials) == 1 && snap.OriginCredentials[0] == media
		if got != c.want || (!c.want && len(snap.OriginCredentials) != 0) {
			t.Errorf("%s: snapshot refs %+v, want serving=%v", c.n.ID, snap.OriginCredentials, c.want)
		}
		s.nodes[c.n.ID] = &nodeState{snap: &snap}
		b, err := s.FetchOriginCredentials(context.Background(), c.n.ID, apiv1.OriginCredentialFetch{Schema: apiv1.SchemaOriginCredentialFetch, IDs: []string{media.ID}})
		if err != nil {
			t.Fatal(err)
		}
		if gotKeys := len(b.Credentials) == 1 && b.Credentials[0].SecretAccessKey == "secret"; gotKeys != c.want {
			t.Errorf("%s: fetch %+v, want keys=%v", c.n.ID, b, c.want)
		}
	}
}

// TestNodeSettingsAcks (card ST3): the acknowledged snapshot's node
// settings hash is what AgentAcks reports as applied.
func TestNodeSettingsAcks(t *testing.T) {
	d := &apiv1.NodeSettingsDelivery{Values: map[string]json.RawMessage{apiv1.NodeKeyLogLevel: json.RawMessage(`"debug"`)}}
	s := &Service{nodes: map[string]*nodeState{}}
	ns := &nodeState{conn: apiv1.ConnOnline}
	s.nodes["n"] = ns
	ns.setSnap(&apiv1.ClusterSnapshot{Revision: 1})
	ns.applied = 1
	ns.noteAck(1)
	ns.setSnap(&apiv1.ClusterSnapshot{Revision: 2, NodeSettings: d})
	a := s.AgentAcks()["n"]
	if a.DesiredValues != d.Hash() || a.AppliedValues != "" {
		t.Fatalf("before ack %+v", a)
	}
	ns.noteAck(2)
	if a := s.AgentAcks()["n"]; a.AppliedValues != d.Hash() {
		t.Fatalf("after ack %+v", a)
	}
}

// TestOriginImportRequests: a pending import lists the name in the
// node's uploads; an upload with no request is refused.
func TestOriginImportRequests(t *testing.T) {
	stored := ""
	s := &Service{log: slog.New(slog.DiscardHandler), now: time.Now, nodes: map[string]*nodeState{}, kick: make(chan struct{}, 1),
		opts: Options{OriginCredentialImported: func(_ context.Context, a apiv1.Actor, f string, up apiv1.OriginCredentialUpload) (string, error) {
			stored = up.Name + "/" + a.ID + "/" + f
			return credID(3), nil
		}}}
	up := apiv1.OriginCredentialUpload{Name: "media-ro", OriginKeys: apiv1.OriginKeys{AccessKeyID: "AK", SecretAccessKey: "s"}}
	if _, err := s.UploadOriginCredential(context.Background(), "node_e", up); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("unrequested upload: %v", err)
	}
	if _, err := s.RequestOriginUpload(context.Background(), "node_e", "media-ro", apiv1.Actor{Kind: apiv1.ActorUser, ID: "usr_1"}, "password"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	pending := s.pendingUploadsLocked()
	s.mu.Unlock()
	if len(pending["node_e"]) != 1 {
		t.Fatalf("pending %v", pending)
	}
	if _, err := s.UploadOriginCredential(context.Background(), "node_other", up); err == nil {
		t.Fatal("another node uploaded")
	}
	st, err := s.UploadOriginCredential(context.Background(), "node_e", up)
	if err != nil || st.State != apiv1.OriginImportDone || st.CredentialID != credID(3) || stored != "media-ro/usr_1/password" {
		t.Fatalf("upload %+v %v %s", st, err, stored)
	}
	s.mu.Lock()
	pending = s.pendingUploadsLocked()
	s.mu.Unlock()
	if len(pending) != 0 {
		t.Fatalf("still pending %v", pending)
	}
}

// TestOriginImportsSurviveRestart (ST3 follow-up): pending import
// requests are persisted, so a restarted controller still lists them,
// asks the edge again and accepts its upload as the original requester;
// finished outcomes survive too; a request older than OriginImportTTL
// reports failed (expired) and is no longer asked for.
func TestOriginImportsSurviveRestart(t *testing.T) {
	f := newFixture(t)
	user := apiv1.Actor{Kind: apiv1.ActorUser, ID: "usr_imp"}
	if _, err := f.svc.RequestOriginUpload(f.ctx, "node_e", "media-ro", user, "password+totp"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RequestOriginUpload(f.ctx, "node_e", "logs", user, "password"); err != nil {
		t.Fatal(err)
	}
	var stored string
	restart := func() {
		f.stop()
		f.tune = func(o *Options) {
			o.OriginCredentialImported = func(_ context.Context, a apiv1.Actor, fac string, up apiv1.OriginCredentialUpload) (string, error) {
				stored = up.Name + "/" + a.ID + "/" + fac
				return credID(4), nil
			}
		}
		f.startController("127.0.0.1:0")
	}
	restart()
	list := f.svc.OriginImports()
	if len(list) != 2 || list[0].State != apiv1.OriginImportPending || list[1].State != apiv1.OriginImportPending || list[0].RequestedBy != "usr_imp" {
		t.Fatalf("after restart: %+v", list)
	}
	f.svc.mu.Lock()
	pending := f.svc.pendingUploadsLocked()
	f.svc.mu.Unlock()
	if len(pending["node_e"]) != 2 {
		t.Fatalf("pending after restart %v", pending)
	}
	up := apiv1.OriginCredentialUpload{Name: "media-ro", OriginKeys: apiv1.OriginKeys{AccessKeyID: "AK", SecretAccessKey: "s"}}
	st, err := f.svc.UploadOriginCredential(f.ctx, "node_e", up)
	if err != nil || st.State != apiv1.OriginImportDone || st.CredentialID != credID(4) || stored != "media-ro/usr_imp/password+totp" {
		t.Fatalf("upload after restart %+v %v %q", st, err, stored)
	}
	// No key material in the persisted rows.
	var leaked int
	if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT COUNT(*) FROM control_origin_imports WHERE actor LIKE '%AK%' OR factor LIKE '%AK%' OR error LIKE '%AK%'`).Scan(&leaked)
	}); err != nil || leaked != 0 {
		t.Fatalf("rows carry keys: %d %v", leaked, err)
	}
	// The outcome survives; the other request expires after the TTL.
	f.clock.Advance(OriginImportTTL + time.Minute)
	restart()
	got := map[string]apiv1.OriginCredentialImportState{}
	for _, s := range f.svc.OriginImports() {
		got[s.Name] = s
	}
	if d := got["media-ro"]; d.State != apiv1.OriginImportDone || d.CredentialID != credID(4) {
		t.Fatalf("done outcome lost: %+v", d)
	}
	if e := got["logs"]; e.State != apiv1.OriginImportFailed || !strings.Contains(e.Error, "deadline_exceeded") {
		t.Fatalf("stale request: %+v", e)
	}
	f.svc.mu.Lock()
	pending = f.svc.pendingUploadsLocked()
	f.svc.mu.Unlock()
	if len(pending) != 0 {
		t.Fatalf("expired still asked: %v", pending)
	}
	up.Name = "logs"
	if _, err := f.svc.UploadOriginCredential(f.ctx, "node_e", up); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("expired upload accepted: %v", err)
	}
}
