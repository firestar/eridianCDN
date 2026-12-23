package certs

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// TestTakenNameHidesCertificate: a name conflict names the other
// certificate only to a caller who may read it.
func TestTakenNameHidesCertificate(t *testing.T) {
	f := newFixture(t)
	chain, key := f.ca.Pair(t, f.clk.now().Add(-time.Hour), 30*24*time.Hour, "www.example.com")
	theirs, err := f.svc.CreateCertificate(f.ctx, actor, importReq(chain, key))
	if err != nil {
		t.Fatal(err)
	}
	conflict := func(may func(string) bool) *apiv1.Error {
		t.Helper()
		var got error
		if err := f.st.View(f.ctx, func(r *store.ReadTx) error {
			got = nameCheck(may)(r, &apiv1.Certificate{ID: apiv1.NewID(apiv1.PrefixCertificate), Name: "IMPORTED"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e, _ := got.(*apiv1.Error)
		if e == nil || e.Code != apiv1.CodeAlreadyExists || e.Field != "name" {
			t.Fatalf("got %v", got)
		}
		return e
	}
	scoped := auth.ScopeOf(apiv1.User{Scope: apiv1.ScopeCustomers, CustomerIDs: []string{apiv1.NewID(apiv1.PrefixCustomer)}}).Has
	if b, _ := json.Marshal(conflict(scoped)); strings.Contains(string(b), theirs.ID) {
		t.Errorf("a scoped caller sees %s", b)
	}
	if e := conflict(auth.ScopeOf(apiv1.User{Scope: apiv1.ScopeInfrastructure}).Has); e.Details["certificate_id"] != theirs.ID {
		t.Errorf("infrastructure scope: %+v", e)
	}
	// The controller itself (no principal) sees it.
	if _, err := f.svc.CreateCertificate(f.ctx, actor, importReq(chain, key)); err == nil || !strings.Contains(err.Error(), theirs.ID) {
		t.Errorf("without a principal: %v", err)
	}
}
