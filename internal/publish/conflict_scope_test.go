package publish

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// A name or binding conflict names the other service only to a caller who
// may read it. Two customers: A's member must not learn the ID of B's
// service from the refusal, in the message, the details or the wire form.
func TestConflictHidesServiceOfAnotherCustomer(t *testing.T) {
	f := newRolloutFixture(t, 1)
	custA, custB := vid(apiv1.PrefixCustomer, 1), vid(apiv1.PrefixCustomer, 2)
	service := func(n int, name string, domains ...string) apiv1.Service {
		rq := proxyRequest(name, domains, f.nodes)
		return rq.Service(vid(apiv1.PrefixService, n), 1)
	}
	theirs := service(1, "media", "media.example.test")
	theirs.CustomerID = custB
	f.put(apiv1.ResourceService, theirs.ID, theirs)
	unowned := service(2, "ops", "ops.example.test")
	f.put(apiv1.ResourceService, unowned.ID, unowned)

	member := func(customers ...string) func(string) bool {
		return auth.ScopeOf(apiv1.User{Scope: apiv1.ScopeCustomers, CustomerIDs: customers}).Has
	}
	infra := auth.ScopeOf(apiv1.User{Scope: apiv1.ScopeInfrastructure}).Has
	conflict := func(may func(string) bool, name, domain string) *apiv1.Error {
		t.Helper()
		sv := service(9, name, "free.example.test", domain)
		sv.CustomerID = custA
		var got error
		if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
			got = conflictCheck(may)(r, &sv)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e, _ := got.(*apiv1.Error)
		if e == nil || e.Code != apiv1.CodeAlreadyExists {
			t.Fatalf("%s/%s: want already_exists, got %v", name, domain, got)
		}
		return e
	}
	leaks := func(e *apiv1.Error, id string) bool {
		wire, _ := json.Marshal(e)
		return strings.Contains(e.Message, id) || len(e.Details) > 0 || strings.Contains(string(wire), id)
	}

	for _, c := range []struct {
		what, name, domain, field, id string
	}{
		{"name of B's service", "Media", "new.example.test", "name", theirs.ID},
		{"domain of B's service", "mine", "media.example.test", "domains[1]", theirs.ID},
		{"name of an unowned service", "ops", "new.example.test", "name", unowned.ID},
		{"domain of an unowned service", "mine", "ops.example.test", "domains[1]", unowned.ID},
	} {
		// Customer A's member: refused on the same field, without the ID.
		e := conflict(member(custA), c.name, c.domain)
		if e.Field != c.field || leaks(e, c.id) || !strings.Contains(e.Message, "another service") {
			t.Errorf("%s, customer A: %+v", c.what, e)
		}
		// Infrastructure scope reads every service: the ID stays.
		e = conflict(infra, c.name, c.domain)
		if e.Field != c.field || e.Details["service_id"] != c.id || !strings.Contains(e.Message, c.id) {
			t.Errorf("%s, infrastructure: %+v", c.what, e)
		}
	}
	// Customer B's member may read B's service, and a member of both too.
	for _, may := range []func(string) bool{member(custB), member(custA, custB)} {
		if e := conflict(may, "mine", "media.example.test"); e.Details["service_id"] != theirs.ID || !strings.Contains(e.Message, theirs.ID) {
			t.Errorf("customer B: %+v", e)
		}
	}
	// ... but not the unowned one.
	if e := conflict(member(custB), "ops", "new.example.test"); leaks(e, unowned.ID) {
		t.Errorf("customer B, unowned service: %+v", e)
	}

	// The controller's own calls (no principal) read everything; a draft's
	// plan runs the same check with the caller's context.
	if !mayReadService(context.Background())(custB) || !mayReadService(context.Background())("") {
		t.Fatal("a call without a principal must read every service")
	}
	d := f.draft("", proxyRequest("media", []string{"other.example.test"}, f.nodes))
	pv, err := f.pub.PreviewDraft(f.ctx, d.ID)
	if err != nil || pv.Valid {
		t.Fatalf("preview: %v %+v", err, pv)
	}
	found := false
	for _, p := range pv.Problems {
		found = found || (p.Field == "spec.name" || p.Field == "name") && strings.Contains(p.Message, theirs.ID)
	}
	if !found {
		t.Fatalf("preview problems: %+v", pv.Problems)
	}
}
