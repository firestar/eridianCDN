package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/urlsign"
)

// TestURLKeyDelivery: snapshots name the signing keys of the services an
// edge serves, never the keys; a fetch answers only those names, so held,
// revoked and other edges get nothing.
func TestURLKeyDelivery(t *testing.T) {
	k1, k2, k3 := apiv1.NodeURLKey{ID: credID(1), Revision: 3}, apiv1.NodeURLKey{ID: credID(2), Revision: 1}, apiv1.NodeURLKey{ID: credID(3), Revision: 1}
	key := bytes.Repeat([]byte{7}, 32)
	svc := func(id, site string, keys ...string) apiv1.Service {
		return apiv1.Service{ID: id, Revision: 1, Domains: []string{id + ".example.com"}, Targets: apiv1.ServiceTargets{SiteIDs: []string{site}},
			Origin:       apiv1.ServiceOrigin{Kind: apiv1.OriginProxy},
			EdgeFeatures: apiv1.EdgeFeatures{SignedURLs: &apiv1.SignedURLs{KeyIDs: keys, MaxLifetimeSeconds: 60}}}
	}
	cs := clusterState{services: []apiv1.Service{svc("svc_a", "site_a", k2.ID, k1.ID), svc("svc_b", "site_a", k1.ID, credID(9)), svc("svc_c", "site_b", k3.ID)},
		urlKeys: map[string]apiv1.NodeURLKey{k1.ID: k1, k2.ID: k2, k3.ID: k3}}
	var logs bytes.Buffer
	s := &Service{log: slog.New(slog.NewTextHandler(&logs, nil)), now: time.Now, nodes: map[string]*nodeState{},
		opts: Options{URLKey: func(_ context.Context, id string) ([]byte, error) {
			if id == k2.ID {
				return nil, errors.New("unreadable")
			}
			return key, nil
		}}}
	fetch := func(node string, ids ...string) apiv1.URLKeyBundle {
		t.Helper()
		b, err := s.FetchURLKeys(context.Background(), node, apiv1.URLKeyFetch{Schema: apiv1.SchemaURLKeyFetch, IDs: ids})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, c := range []struct {
		name string
		n    apiv1.NodeIdentity
		want []apiv1.NodeURLKey
	}{
		{"serving", apiv1.NodeIdentity{Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, SiteID: "site_a"}, []apiv1.NodeURLKey{k1, k2}},
		{"other site", apiv1.NodeIdentity{Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, SiteID: "site_b"}, []apiv1.NodeURLKey{k3}},
		{"held", apiv1.NodeIdentity{Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryHeld, SiteID: "site_a"}, nil},
		{"revoked", apiv1.NodeIdentity{Membership: apiv1.MembershipRevoked, Delivery: apiv1.DeliveryActive, SiteID: "site_a"}, nil},
	} {
		c.n.ID, c.n.Roles = "node_"+strings.ReplaceAll(c.name, " ", "_"), []apiv1.Role{apiv1.RoleEdge}
		snap, _ := build(cs, c.n)
		if !slices.Equal(snap.URLKeys, c.want) {
			t.Errorf("%s: references %+v", c.name, snap.URLKeys)
		}
		if b, _ := json.Marshal(snap); bytes.Contains(b, []byte(urlsign.FormatKey(key))) {
			t.Errorf("%s: the snapshot has a key", c.name)
		}
		s.nodes[c.n.ID] = &nodeState{snap: &snap}
		if b := fetch(c.n.ID, k1.ID); (len(b.Keys) == 1) != (c.name == "serving") {
			t.Errorf("%s: fetched %d keys", c.name, len(b.Keys))
		}
	}
	b := fetch("node_serving", k1.ID, k1.ID, k2.ID, k3.ID)
	if len(b.Keys) != 1 || b.Keys[0] != (apiv1.URLKeyMaterial{ID: k1.ID, Revision: 3, Key: urlsign.FormatKey(key)}) || !slices.Equal(b.Missing, []string{k2.ID, k3.ID}) {
		t.Errorf("bundle: %d keys, missing %v", len(b.Keys), b.Missing)
	}
	if len(fetch("node_unknown", k1.ID).Keys) != 0 {
		t.Error("an unknown node got a key")
	}
	if strings.Contains(logs.String(), urlsign.FormatKey(key)) {
		t.Error("a key was logged")
	}
	// The reference is part of the hash, so a new key reaches the edges.
	n := apiv1.NodeIdentity{ID: "node_x", Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, SiteID: "site_b", Roles: []apiv1.Role{apiv1.RoleEdge}}
	_, h1 := build(cs, n)
	cs.urlKeys[k3.ID] = apiv1.NodeURLKey{ID: k3.ID, Revision: 2}
	if _, h2 := build(cs, n); h1 == h2 {
		t.Error("a new revision does not change the snapshot")
	}
}

// TestURLKeyLimit: with more keys than a snapshot may hold, whole services
// go without, always the same ones, the snapshot stays valid and the log
// says so once.
func TestURLKeyLimit(t *testing.T) {
	keys := map[string]apiv1.NodeURLKey{}
	id := func(n int) string {
		s := fmt.Sprintf("%s_%025d0", apiv1.PrefixStoredCredential, n)
		keys[s] = apiv1.NodeURLKey{ID: s, Revision: 1}
		return s
	}
	var svcs []apiv1.NodeService
	svc := func(n int, ids ...string) {
		svcs = append(svcs, apiv1.NodeService{ServiceID: fmt.Sprintf("svc_%05d", n), EdgeFeatures: apiv1.EdgeFeatures{SignedURLs: &apiv1.SignedURLs{KeyIDs: ids}}})
	}
	svc(0, id(0)) // one key, then pairs: the last pair does not fit
	for n := 1; n <= 1000; n++ {
		svc(n, id(2*n), id(2*n+1))
	}
	svc(1001, id(1), id(2))           // one new key: fits the gap
	svc(1002, id(3), id(9000))        // full now
	svc(1003, id(4), id(5))           // shares its keys
	svc(1004, id(6), "scred_deleted") // a key that is gone is another matter
	snap := func(list []apiv1.NodeService) apiv1.ClusterSnapshot {
		return apiv1.ClusterSnapshot{Services: list, URLKeys: urlKeyRefs(list, keys)}
	}
	a := snap(svcs)
	if len(a.URLKeys) != apiv1.MaxNodeURLKeys || !slices.IsSortedFunc(a.URLKeys, func(x, y apiv1.NodeURLKey) int { return strings.Compare(x.ID, y.ID) }) {
		t.Fatalf("%d references", len(a.URLKeys))
	}
	if left := servicesWithoutKeys(&a, keys); !slices.Equal(left, []string{"svc_01000", "svc_01002"}) {
		t.Errorf("left out %v", left)
	}
	back := slices.Clone(svcs)
	slices.Reverse(back)
	if b := snap(back); !slices.Equal(a.URLKeys, b.URLKeys) {
		t.Error("the choice depends on the order of the services")
	}
	var logs bytes.Buffer
	s := &Service{log: slog.New(slog.NewTextHandler(&logs, nil))}
	ns, few := &nodeState{id: "node_x"}, snap(svcs[:5])
	for i, c := range []struct {
		snap *apiv1.ClusterSnapshot
		want int
	}{{&few, 0}, {&a, 1}, {&a, 1}, {&few, 1}, {&a, 2}} {
		ns.noteURLKeysLocked(s, c.snap, keys)
		if n := strings.Count(logs.String(), "too many signing keys"); n != c.want {
			t.Errorf("step %d: logged %d times, want %d", i, n, c.want)
		}
	}
}
