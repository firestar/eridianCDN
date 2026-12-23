package publish

import (
	"fmt"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestGuardsOfMovedParent: while a parent moves, a prefix that covers
// another only for one of its versions must not hide it from the other.
func TestGuardsOfMovedParent(t *testing.T) {
	const d = "www.example.test"
	docs, secret := protectedService(2, ipRules, "/docs/", d), protectedService(3, ipRules, "/docs/v2/secret/", d)
	was, next := plainService(1, "/", d), plainService(1, "/docs/v2/", d)
	next.Revision = 2
	g := ComputeGuards([]apiv1.Service{next, docs, secret}, Rollouts{next.ID: {to: 2, previous: &was}})
	if got := g.For(&was); !slices.Equal(got, []string{"/docs/"}) {
		t.Errorf("previous version guards %v", got)
	}
	if got := g.For(&next); !slices.Equal(got, []string{"/docs/v2/secret/"}) {
		t.Errorf("next version guards %v", got)
	}
}

// BenchmarkGuards500Edges is one snapshot rebuild's share of the guards: a
// parent with 1000 protected services below it, delivered to 500 edges.
func BenchmarkGuards500Edges(b *testing.B) {
	const d = "www.example.test"
	root := plainService(1, "/", d)
	root.Targets.SiteIDs = []string{"site"}
	svcs := []apiv1.Service{root}
	for i := range 1000 {
		s := protectedService(2, ipRules, fmt.Sprintf("/customers/%04d/", i), d)
		s.ID = fmt.Sprintf("svc_%d", i)
		svcs = append(svcs, s)
	}
	nodes := make([]apiv1.NodeIdentity, 500)
	for i := range nodes {
		nodes[i] = apiv1.NodeIdentity{ID: fmt.Sprintf("node_%d", i), SiteID: "site", Membership: apiv1.MembershipApproved, Roles: []apiv1.Role{apiv1.RoleEdge}}
	}
	reps := func(string) (apiv1.EdgeReport, bool) { return apiv1.EdgeReport{Features: apiv1.EdgeFeatureList}, true }
	b.ReportAllocs()
	for range b.N {
		pol := &EdgePolicy{Guards: ComputeGuards(svcs, nil), Reports: reps}
		for _, n := range nodes {
			if got := NodeServicesWith(svcs, n, nil, nil, pol); len(got) != 1 || len(got[0].GuardedPrefixes) != 1000 {
				b.Fatalf("%d services", len(got))
			}
		}
	}
}
