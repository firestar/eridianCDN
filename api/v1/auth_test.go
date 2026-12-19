package v1

import (
	"strings"
	"testing"
)

func TestAuthDocumentValidation(t *testing.T) {
	ok := OwnerSetup{Schema: SchemaOwnerSetup, BootstrapToken: "t", Email: "a@b.example", DisplayName: "A", Password: "twelve chars"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(o *OwnerSetup){
		"schema":   func(o *OwnerSetup) { o.Schema = SchemaLogin },
		"token":    func(o *OwnerSetup) { o.BootstrapToken = "" },
		"email":    func(o *OwnerSetup) { o.Email = "not an email" },
		"named":    func(o *OwnerSetup) { o.Email = "Bob <b@x.example>" },
		"name":     func(o *OwnerSetup) { o.DisplayName = "  " },
		"control":  func(o *OwnerSetup) { o.DisplayName = "a\nb" },
		"short":    func(o *OwnerSetup) { o.Password = "elevenchars" },
		"too long": func(o *OwnerSetup) { o.Password = strings.Repeat("x", MaxPasswordLen+1) },
	} {
		o := ok
		mut(&o)
		if err := o.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	if e, err := NormalizeEmail("  Owner@Example.COM "); err != nil || e != "owner@example.com" {
		t.Fatalf("normalize: %q %v", e, err)
	}
	if err := (&Login{Schema: SchemaLogin, Email: "a@b", Password: ""}).Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Fatal("empty password accepted")
	}
	// Owner setup documents never appear in goldens: they carry secrets.
	if err := Decode([]byte(`{"schema":"meridian.owner_setup/v2"}`), SchemaOwnerSetup, &OwnerSetup{}); CodeOf(err) != CodeUnsupportedSchema {
		t.Fatalf("future schema: %v", err)
	}
	s := sampleSession()
	s.IdleExpiresAt = s.ExpiresAt.Add(1)
	if err := s.Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Fatal("idle past absolute expiry accepted")
	}
}
