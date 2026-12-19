package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleAPICredential() *APICredential {
	used := t0.Add(2 * time.Hour)
	return &APICredential{
		Schema: SchemaAPICredential, ID: fixedID(PrefixAPICredential, 9), UserID: fixedID(PrefixUser, 5),
		Name: "MCP bridge", Permissions: []string{"cluster.read", "service.read"},
		EffectivePermissions: []string{"cluster.read", "service.read"}, Hint: "x7Qa",
		State: APICredentialActive, CreatedAt: t0, ExpiresAt: t0.Add(90 * 24 * time.Hour),
		LastUsedAt: &used, LastUsedIP: "192.0.2.10",
	}
}

func TestAPICredentialGolden(t *testing.T) {
	checkGolden(t, "api_credential.json", SchemaAPICredential, sampleAPICredential(), func() any { return &APICredential{} })
}

func TestAPICredentialValidation(t *testing.T) {
	ok := APICredentialRequest{Schema: SchemaAPICredentialRequest, Name: "CI", Password: "pw"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(r *APICredentialRequest){
		"schema":   func(r *APICredentialRequest) { r.Schema = SchemaAPICredentialRotate },
		"name":     func(r *APICredentialRequest) { r.Name = " " },
		"control":  func(r *APICredentialRequest) { r.Name = "a\nb" },
		"long":     func(r *APICredentialRequest) { r.Name = strings.Repeat("n", 101) },
		"dup perm": func(r *APICredentialRequest) { r.Permissions = []string{"cluster.read", "cluster.read"} },
		"days":     func(r *APICredentialRequest) { r.ExpiresInDays = MaxAPICredentialDays + 1 },
		"negative": func(r *APICredentialRequest) { r.ExpiresInDays = -1 },
		"password": func(r *APICredentialRequest) { r.Password = "" },
		"code":     func(r *APICredentialRequest) { r.Code = strings.Repeat("1", 65) },
	} {
		r := ok
		mut(&r)
		if err := r.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	rot := APICredentialRotate{Schema: SchemaAPICredentialRotate, Password: "pw", ExpiresInDays: 30}
	if err := rot.Validate(); err != nil {
		t.Fatal(err)
	}
	rot.Password = ""
	if CodeOf(rot.Validate()) != CodeInvalidArgument {
		t.Fatal("rotate without password accepted")
	}
	c := sampleAPICredential()
	c.ExpiresAt = c.CreatedAt
	if CodeOf(c.Validate()) != CodeInvalidArgument {
		t.Fatal("expiry before creation accepted")
	}
	c = sampleAPICredential()
	c.State = "paused"
	if CodeOf(c.Validate()) != CodeInvalidArgument {
		t.Fatal("unknown state accepted")
	}
	if !strings.HasPrefix(NewID(PrefixAPICredential), "apic_") {
		t.Fatal("credential id prefix")
	}
}
