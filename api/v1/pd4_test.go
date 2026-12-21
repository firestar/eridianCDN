package v1

import (
	"strings"
	"testing"
)

// TestSetupJoinElsewhere (card PD4): a first server elsewhere joins in
// invitation mode with the address the controller dials; the LAN path
// takes no address.
func TestSetupJoinElsewhere(t *testing.T) {
	ok := SetupJoinRequest{Schema: SchemaSetupJoinRequest, Mode: SetupInvitation, Location: SetupElsewhere,
		Address: "203.0.113.9:7405", HostKey: "sha256:" + strings.Repeat("ab", 32), Public: true}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*SetupJoinRequest){
		"single host":   func(r *SetupJoinRequest) { r.Mode = SetupSingleHost },
		"no address":    func(r *SetupJoinRequest) { r.Address = "" },
		"bad address":   func(r *SetupJoinRequest) { r.Address = "203.0.113.9" },
		"bad key":       func(r *SetupJoinRequest) { r.HostKey = "SHA256:x" },
		"bad location":  func(r *SetupJoinRequest) { r.Location = "mars" },
		"lan + address": func(r *SetupJoinRequest) { r.Location = SetupOnLAN },
	} {
		r := ok
		mut(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	lan := SetupJoinRequest{Schema: SchemaSetupJoinRequest, Mode: SetupInvitation}
	if err := lan.Validate(); err != nil {
		t.Fatalf("LAN join: %v", err)
	}
	c := Cluster{Schema: SchemaCluster, ID: ClusterID, Name: "c", Setup: ClusterSetup{ReachEnrollmentID: "nope"}}
	if err := c.Validate(); err == nil {
		t.Fatal("bad reach_enrollment_id accepted")
	}
	c.Setup.ReachEnrollmentID = NewID(PrefixReachEnrollment)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if !RemoteNetwork("").Valid() || !RemoteElsewhere.Valid() || RemoteNetwork("wan").Valid() {
		t.Fatal("RemoteNetwork.Valid")
	}
	if !RetiredSettingKeys["remote.callback_url"] {
		t.Fatal("remote.callback_url must be retired")
	}
}
