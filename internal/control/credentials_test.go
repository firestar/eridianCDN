package control

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/publish"
	"meridian/internal/store"
)

// TestHeldCredentialRefs (card 26c): a proxy service stored with another
// customer's credential_ref (written directly, as before card 26b) is held
// from every snapshot and routing, audited once as
// service.credential_refused; a registry change after restart holds a
// service that was valid when written.
func TestHeldCredentialRefs(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	custA, custB := apiv1.NewID(apiv1.PrefixCustomer), apiv1.NewID(apiv1.PrefixCustomer)
	edge := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: "edge-01",
		Hostname: "edge-01.internal", Fingerprint: "sha256:" + strings.Repeat("ab", 32),
		Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge},
		Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Version: "test", EnrolledAt: time.Now().UTC(),
		PeerAddress: "10.0.0.1:7401"}
	svc := func(name, cust, cred string) apiv1.Service {
		return apiv1.Service{Schema: apiv1.SchemaService, ID: apiv1.NewID(apiv1.PrefixService), Name: name, Revision: 1,
			Domains: []string{name + ".test"}, PathPrefix: "/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			PolicyTTLSeconds: 3600, CustomerID: cust, Targets: apiv1.ServiceTargets{NodeIDs: []string{edge.ID}},
			Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "s3", Kind: apiv1.EndpointObject,
				URL: "https://s3.eu-west-1.amazonaws.com", Bucket: name, Region: "eu-west-1", CredentialRef: cred, TimeoutSeconds: 2}}}}
	}
	own, steal := svc("alpha", custA, "alpha-ro"), svc("steal", custA, "beta-ro")
	for _, s := range []apiv1.Service{own, steal} {
		if err := s.Validate(); err != nil {
			t.Fatalf("fixture %s: %v", s.Name, err)
		}
	}
	if err := f.st.Update(ctx, func(tx *store.Tx) error {
		for _, r := range []struct {
			kind apiv1.ResourceKind
			id   string
			v    any
		}{{apiv1.ResourceNode, edge.ID, edge}, {apiv1.ResourceService, own.ID, own}, {apiv1.ResourceService, steal.ID, steal}} {
			b, _ := json.Marshal(r.v)
			if _, err := tx.Create(r.kind, r.id, b, store.Change{Actor: f.owner}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pub := publish.New(auth.Static(f.st), publish.Options{})
	run := func(reg map[string][]string) []string {
		t.Helper()
		opts := testOptions(f.clock)
		opts.OriginCredentials, opts.CredentialRefused = reg, pub.NoteRefusedCredentials
		c := New(auth.Static(f.st), opts)
		if err := c.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.Reconcile(ctx); err != nil { // second rebuild: no duplicate audit
			t.Fatal(err)
		}
		snap, ok := c.Snapshot(edge.ID)
		if !ok {
			t.Fatal("no edge snapshot")
		}
		if err := snap.Validate(); err != nil {
			t.Fatalf("snapshot invalid: %v", err)
		}
		var got []string
		for _, s := range snap.Services {
			for _, e := range s.Endpoints {
				if e.CredentialRef == "beta-ro" {
					t.Fatalf("B's credential_ref delivered on %s", s.Name)
				}
			}
			got = append(got, s.Name)
		}
		return got
	}
	refusedEvents := func() []apiv1.Event {
		t.Helper()
		evs, err := f.st.Events(ctx, store.EventQuery{Type: "service.credential_refused", Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}

	reg := map[string][]string{"alpha-ro": {custA}, "beta-ro": {custB}}
	if got := run(reg); len(got) != 1 || got[0] != "alpha" {
		t.Fatalf("delivered %v, want [alpha]", got)
	}
	evs := refusedEvents()
	// credential_ref values are redacted by the store's event policy.
	if len(evs) != 1 || evs[0].Subject.ID != steal.ID || !strings.Contains(string(evs[0].Data), `"credential_ref":"`) ||
		!strings.Contains(string(evs[0].Data), `"delivery":"held"`) {
		t.Fatalf("service.credential_refused events: %+v", evs)
	}

	// Operator removes Alpha from alpha-ro and restarts: the formerly
	// valid service is held as well, audited once.
	if got := run(map[string][]string{"beta-ro": {custB}}); len(got) != 0 {
		t.Fatalf("delivered %v after registry change, want none", got)
	}
	if evs := refusedEvents(); len(evs) != 2 || evs[1].Subject.ID != own.ID {
		t.Fatalf("events after registry change: %d", len(evs))
	}
}
