package clustersettings

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// TestNameserverDomainRef: dns.nameserver_domain must name an existing DNS
// domain, on validate, put and rollback; a change that renames nameservers
// is a warning.
func TestNameserverDomainRef(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, t.TempDir())
	s := New(auth.Static(st), Options{})
	key := apiv1.SettingDNSNameserverDomain
	domain := func(name string) string {
		t.Helper()
		id := apiv1.NewID(apiv1.PrefixDNSDomain)
		b, _ := json.Marshal(apiv1.DNSDomain{Schema: apiv1.SchemaDNSDomain, ID: id, Name: name, Backend: apiv1.DNSBackendEridian})
		if err := st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Create(apiv1.ResourceDNSDomain, id, b, store.Change{Actor: owner})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	val := func(id string) apiv1.SettingsDocument { return doc(map[string]string{key: `"` + id + `"`}) }

	for name, id := range map[string]string{"missing": apiv1.NewID(apiv1.PrefixDNSDomain), "not an ID": "example.com",
		"too long": domain(strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 60) + "." + strings.Repeat("d", 60) + ".example")} {
		v, err := s.Validate(ctx, val(id))
		if err != nil || v.Valid || len(v.Errors) != 1 || v.Errors[0].Field != "values."+key {
			t.Errorf("%s: validate %+v %v", name, v.Errors, err)
		}
		_, err = s.Put(ctx, owner, 0, val(id))
		if e, ok := err.(*apiv1.Error); !ok || e.Code != apiv1.CodeInvalidArgument || e.Field != "values."+key {
			t.Errorf("%s: put %v", name, err)
		}
	}
	d1, d2 := domain("example.com"), domain("example.net")
	if v, err := s.Validate(ctx, val(d1)); err != nil || !v.Valid || len(v.Warnings) != 0 {
		t.Fatalf("validate %+v %v", v, err)
	}
	if _, err := s.Put(ctx, owner, 0, val(d1)); err != nil {
		t.Fatal(err)
	}
	if s.StringValue(key) != d1 {
		t.Fatalf("live value %q", s.StringValue(key))
	}
	if err := st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO dns_nameserver_numbers (node_id, number, assigned_at) VALUES ('node_x', 1, 1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{d1: "", d2: "new names", "": "lose"} {
		v, err := s.Validate(ctx, val(id))
		if err != nil || !v.Valid || (want == "") != (len(v.Warnings) == 0) || (want != "" && !strings.Contains(v.Warnings[0].Message, want)) {
			t.Errorf("change to %q: %+v %v", id, v.Warnings, err)
		}
	}
	// A rollback cannot bring back a domain that is gone.
	if _, err := s.Put(ctx, owner, 1, val(d2)); err != nil {
		t.Fatal(err)
	}
	if err := st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Delete(apiv1.ResourceDNSDomain, d1, 1, store.Change{Actor: owner})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rollback(ctx, owner, 2, apiv1.SettingsRollback{Schema: apiv1.SchemaSettingsRollback, Revision: 1}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("rollback to a deleted domain: %v", err)
	}
}
