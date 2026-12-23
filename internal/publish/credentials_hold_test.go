package publish

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// Card 26c: stored services are re-checked against the current
// credential registry whenever snapshots are built.

func bucketService(n int, domain, customer, bucket, cred, url string) apiv1.Service {
	node := id(apiv1.PrefixNode, 1)
	return apiv1.Service{Schema: apiv1.SchemaService, ID: id(apiv1.PrefixService, n), Name: "b" + string(rune('0'+n)), Revision: 1,
		Domains: []string{domain}, PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, PolicyTTLSeconds: 3600,
		CustomerID: customer, Targets: apiv1.ServiceTargets{NodeIDs: []string{node}},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "s3", Kind: apiv1.EndpointObject,
			URL: url, Bucket: bucket, Region: "eu-west-1", CredentialRef: cred, TimeoutSeconds: 2}}}}
}

func edgeNode() apiv1.NodeIdentity {
	return apiv1.NodeIdentity{ID: id(apiv1.PrefixNode, 1), Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
		Roles: []apiv1.Role{apiv1.RoleEdge}}
}

func ids(svcs []apiv1.Service) []string {
	var out []string
	for _, s := range svcs {
		out = append(out, s.ID)
	}
	return out
}

func TestHoldRefusedCredentials(t *testing.T) {
	custA, custB := id(apiv1.PrefixCustomer, 1), id(apiv1.PrefixCustomer, 2)
	reg := map[string][]string{"alpha-ro": {custA}, "beta-ro": {custB}}
	own := bucketService(1, "a.test", custA, "alpha", "alpha-ro", "https://s3.test")
	steal := bucketService(2, "steal.test", custA, "beta-private", "beta-ro", "https://s3.test") // stored before 26b
	unowned := bucketService(3, "open.test", "", "beta-private", "beta-ro", "https://s3.test")
	ops := bucketService(4, "ops.test", "", "ops", "ops-root", "https://s3.test")
	all := []apiv1.Service{own, steal, unowned, ops}

	kept, refused := HoldRefusedCredentials(slices.Clone(all), Rollouts{}, reg)
	if got := ids(kept); !slices.Equal(got, []string{own.ID, ops.ID}) {
		t.Fatalf("kept %v", got)
	}
	if len(refused) != 2 || refused[0].Service.ID != steal.ID || refused[1].Service.ID != unowned.ID ||
		refused[0].Err.Details["credential_ref"] != "beta-ro" || refused[0].Err.Field != "origin.endpoints[0].credential_ref" {
		t.Fatalf("refused %+v", refused)
	}
	// Registry change (operator removed Alpha from alpha-ro, restart):
	// the existing service is held too.
	kept, refused = HoldRefusedCredentials(slices.Clone(all), Rollouts{}, map[string][]string{"beta-ro": {custB}})
	if got := ids(kept); !slices.Equal(got, []string{ops.ID}) || len(refused) != 3 {
		t.Fatalf("after registry change kept %v refused %d", got, len(refused))
	}

	// Staged rollout whose previous spec carries B's key: nodes not yet
	// released get no spec at all instead of the previous one.
	next := own
	next.Revision = 2
	prev := steal
	prev.ID = own.ID
	ro := Rollouts{own.ID: &activeRollout{to: 2, previous: &prev, released: map[string]bool{}}}
	if svcs := NodeServicesWith([]apiv1.Service{next}, edgeNode(), nil, ro, nil); len(svcs) != 1 || svcs[0].Endpoints[0].CredentialRef != "beta-ro" {
		t.Fatalf("precondition: unreleased node gets the previous spec: %+v", svcs)
	}
	kept, refused = HoldRefusedCredentials([]apiv1.Service{next}, ro, reg)
	if len(kept) != 1 || len(refused) != 1 || refused[0].Service.Revision != prev.Revision {
		t.Fatalf("rollout previous: kept %d refused %+v", len(kept), refused)
	}
	if svcs := NodeServicesWith(kept, edgeNode(), nil, ro, nil); len(svcs) != 0 {
		t.Fatalf("held previous spec delivered: %+v", svcs)
	}
}

// TestProxyHeldCredentialNotSigned: a stored service carrying another
// customer's credential_ref never reaches the edge, so the edge holding
// that key sends object storage no signed (or any) request for it.
func TestProxyHeldCredentialNotSigned(t *testing.T) {
	s3 := &fakeS3{t: t, secret: "secret-b", objects: map[string]string{"/beta-private/doc.txt": "B's private object"}}
	srv := httptest.NewServer(s3)
	defer srv.Close()
	credFile := filepath.Join(t.TempDir(), "beta.json")
	b, _ := json.Marshal(awsCredential{AccessKeyID: "AKIDBETA", SecretAccessKey: "secret-b"})
	if err := os.WriteFile(credFile, b, 0o600); err != nil {
		t.Fatal(err)
	}
	custA, custB := id(apiv1.PrefixCustomer, 1), id(apiv1.PrefixCustomer, 2)
	reg := map[string][]string{"beta-ro": {custB}}
	steal := bucketService(1, "steal.test", custA, "beta-private", "beta-ro", srv.URL)
	legit := bucketService(2, "beta.test", custB, "beta-private", "beta-ro", srv.URL)

	kept, refused := HoldRefusedCredentials([]apiv1.Service{steal, legit}, Rollouts{}, reg)
	if len(refused) != 1 || refused[0].Service.ID != steal.ID {
		t.Fatalf("refused %+v", refused)
	}
	svcs := NodeServicesWith(kept, edgeNode(), nil, Rollouts{}, nil)
	f := newProxyFixture(t, "", svcs...)
	f.proxy.Credentials = map[string]string{"beta-ro": credFile}

	if r := f.do("GET", "steal.test", "/doc.txt"); r.code == 200 || r.body == "B's private object" {
		t.Fatalf("held service served: %d %q", r.code, r.body)
	}
	s3.mu.Lock()
	n := len(s3.paths)
	s3.mu.Unlock()
	if n != 0 {
		t.Fatalf("object storage received %d requests for a held service", n)
	}
	// The owner's own service still signs and serves.
	f.expect(f.do("GET", "beta.test", "/doc.txt"), 200, "B's private object", "")
}
