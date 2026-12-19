package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleRemoteEnrollment() *RemoteEnrollment {
	return &RemoteEnrollment{
		Schema: SchemaRemoteEnrollment, ID: fixedID(PrefixRemoteEnroll, 3), Revision: 9,
		Target: "sfo-07", Transport: RemoteSSH, Address: "10.0.7.7:22", Name: "SFO 07",
		State: RemoteAwaitingApproval, Step: "agent enrolled; approve the node with its fingerprint",
		Attempts: 2, MaxAttempts: 3, JobID: fixedID(PrefixJob, 4),
		HostKey:      "SHA256:" + strings.Repeat("A", 43),
		Package:      &RemotePackage{Name: "meridian_1.0.0_amd64.deb", SHA256: "sha256:" + strings.Repeat("12", 32), Signer: "sha256:" + strings.Repeat("34", 32)},
		InvitationID: fixedID(PrefixInvite, 8), NodeID: fixedID(PrefixNode, 1), Fingerprint: "sha256:" + strings.Repeat("ab", 32),
		Cleanup: "done", CreatedBy: fixedID(PrefixUser, 5), CreatedAt: t0, UpdatedAt: t0.Add(2 * time.Minute),
	}
}

func sampleRemoteTarget() *RemoteTarget {
	return &RemoteTarget{
		Schema: SchemaRemoteTarget, Name: "win-01", Transport: RemoteWinRM, Address: "10.0.8.1:5986",
		HostKey: "sha256:" + strings.Repeat("cd", 32), Credential: "win-admin",
		Platform: &Platform{OS: "windows", Arch: "amd64"}, Package: "Meridian-Node-1.0.0-x64.msi", Roles: []Role{RoleAgent, RoleEdge},
	}
}

func TestRemoteGolden(t *testing.T) {
	checkGolden(t, "remote_enrollment.json", SchemaRemoteEnrollment, sampleRemoteEnrollment(), func() any { return &RemoteEnrollment{} })
	checkGolden(t, "remote_target.json", SchemaRemoteTarget, sampleRemoteTarget(), func() any { return &RemoteTarget{} })
}

func TestRemoteValidation(t *testing.T) {
	for name, mut := range map[string]func(e *RemoteEnrollment){
		"id":           func(e *RemoteEnrollment) { e.ID = fixedID(PrefixNode, 1) },
		"target":       func(e *RemoteEnrollment) { e.Target = "Bad Name" },
		"transport":    func(e *RemoteEnrollment) { e.Transport = "telnet" },
		"state":        func(e *RemoteEnrollment) { e.State = "lost" },
		"node":         func(e *RemoteEnrollment) { e.NodeID = "" },
		"fingerprint":  func(e *RemoteEnrollment) { e.Fingerprint = "nope" },
		"max attempts": func(e *RemoteEnrollment) { e.MaxAttempts = 0 },
		"name":         func(e *RemoteEnrollment) { e.Name = "a\nb" },
		"creator":      func(e *RemoteEnrollment) { e.CreatedBy = "x" },
	} {
		e := sampleRemoteEnrollment()
		mut(e)
		if err := e.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	q := sampleRemoteEnrollment()
	q.State, q.NodeID, q.Fingerprint = RemoteQueued, "", ""
	if err := q.Validate(); err != nil {
		t.Fatalf("queued without node: %v", err)
	}
	if !RemoteAwaitingApproval.Terminal() || RemoteInstalling.Terminal() || !RemoteCanceled.Terminal() {
		t.Fatal("terminal states")
	}

	req := RemoteEnrollmentRequest{Schema: SchemaRemoteEnrollmentRequest, Target: "sfo-07"}
	if err := req.Validate(); err != nil || req.Attempts() != DefaultRemoteAttempts {
		t.Fatalf("default request: %v", err)
	}
	for _, bad := range []RemoteEnrollmentRequest{
		{Schema: SchemaRemoteEnrollmentRequest, Target: ""},
		{Schema: SchemaRemoteEnrollmentRequest, Target: "../etc"},
		{Schema: SchemaRemoteEnrollmentRequest, Target: "a", MaxAttempts: MaxRemoteAttempts + 1},
		{Schema: SchemaRemoteEnrollmentRequest, Target: "a", MaxAttempts: -1},
		{Schema: SchemaInvitationRequest, Target: "a"},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	ar := AgentEnrollRequest{Schema: SchemaAgentEnrollRequest}
	if err := ar.Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Fatal("agent request without token accepted")
	}
	if NewID(PrefixRemoteEnroll) == "" {
		t.Fatal("prefix not registered")
	}
}
