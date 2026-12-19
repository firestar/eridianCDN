package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleInvitation() *Invitation {
	used := t0.Add(10 * time.Minute)
	return &Invitation{
		Schema: SchemaInvitation, ID: fixedID(PrefixInvite, 8), Label: "sfo rack 2", State: InvitationUsed,
		CreatedBy: fixedID(PrefixUser, 5), CreatedAt: t0, ExpiresAt: t0.Add(time.Hour),
		UsedAt: &used, NodeID: fixedID(PrefixNode, 1),
	}
}

func sampleEnrollment() *Enrollment {
	na := t0.Add(30 * 24 * time.Hour)
	ra := t0.Add(20 * 24 * time.Hour)
	return &Enrollment{
		Schema: SchemaEnrollment, NodeID: fixedID(PrefixNode, 1), Fingerprint: "sha256:" + strings.Repeat("ab", 32),
		Membership: MembershipApproved, Delivery: DeliveryHeld,
		CA:          "-----BEGIN CERTIFICATE-----\nMIIB...\n-----END CERTIFICATE-----\n",
		Certificate: "-----BEGIN CERTIFICATE-----\nMIIC...\n-----END CERTIFICATE-----\n",
		NotAfter:    &na, RenewAfter: &ra,
	}
}

func TestEnrollDocumentValidation(t *testing.T) {
	if err := sampleInvitation().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(i *Invitation){
		"id":         func(i *Invitation) { i.ID = fixedID(PrefixNode, 1) },
		"state":      func(i *Invitation) { i.State = "lost" },
		"used state": func(i *Invitation) { i.State = InvitationActive },
		"expiry":     func(i *Invitation) { i.ExpiresAt = i.CreatedAt },
		"label":      func(i *Invitation) { i.Label = "a\nb" },
		"creator":    func(i *Invitation) { i.CreatedBy = "nobody" },
	} {
		i := sampleInvitation()
		mut(i)
		if err := i.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("invitation %s: %v", name, err)
		}
	}

	req := InvitationRequest{Schema: SchemaInvitationRequest}
	if err := req.Validate(); err != nil || req.TTL() != DefaultInvitationTTL {
		t.Fatalf("default request: %v %v", err, req.TTL())
	}
	for _, s := range []int64{-1, 1, 299, int64(MaxInvitationTTL/time.Second) + 1} {
		r := InvitationRequest{Schema: SchemaInvitationRequest, ExpiresIn: s}
		if err := r.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("expires_in %d accepted", s)
		}
	}

	ok := EnrollRequest{Schema: SchemaEnrollRequest, Token: "t", Hostname: "web-1.example", Platform: Platform{"windows", "amd64"},
		Roles: []Role{RoleAgent}, Version: "1.0.0"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(r *EnrollRequest){
		"token":      func(r *EnrollRequest) { r.Token = "" },
		"hostname":   func(r *EnrollRequest) { r.Hostname = "bad host" },
		"platform":   func(r *EnrollRequest) { r.Platform = Platform{"darwin", "arm64"} },
		"no roles":   func(r *EnrollRequest) { r.Roles = nil },
		"controller": func(r *EnrollRequest) { r.Roles = []Role{RoleController} },
		"dup role":   func(r *EnrollRequest) { r.Roles = []Role{RoleEdge, RoleEdge} },
		"version":    func(r *EnrollRequest) { r.Version = "" },
	} {
		r := ok
		mut(&r)
		if err := r.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("enroll request %s: %v", name, err)
		}
	}

	e := sampleEnrollment()
	e.Membership = MembershipPending
	if err := e.Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Fatal("certificate for a pending node accepted")
	}

	fp := "sha256:" + strings.Repeat("ab", 32)
	for _, in := range []string{fp, strings.ToUpper(fp), strings.Repeat("AB:", 31) + "AB", " " + strings.Repeat("ab", 32) + " "} {
		if got := NormalizeFingerprint(in); got != fp {
			t.Errorf("normalize %q = %q", in, got)
		}
	}
	for _, in := range []string{"", "sha256:", "sha1:" + strings.Repeat("ab", 20), "sha256:" + strings.Repeat("zz", 32)} {
		if NormalizeFingerprint(in) != "" {
			t.Errorf("accepted %q", in)
		}
	}
	if err := (&CertRequest{Schema: SchemaCertRequest, CSR: "nope"}).Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Fatal("non-PEM CSR accepted")
	}
}
