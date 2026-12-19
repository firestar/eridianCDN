package v1

import (
	"testing"
	"time"
)

func sampleCluster() *Cluster {
	done := t0.Add(time.Hour)
	return &Cluster{Schema: SchemaCluster, ID: ClusterID, Name: "Meridian West", CreatedAt: t0, Revision: 5,
		Setup: ClusterSetup{Mode: SetupSingleHost, InvitationID: fixedID(PrefixInvite, 3), NodeID: fixedID(PrefixNode, 1),
			ShareID: fixedID(PrefixShare, 4), CompletedAt: &done, CompletedBy: fixedID(PrefixUser, 5)}}
}

func TestSetupGolden(t *testing.T) {
	c := sampleCluster()
	w := &SetupWizard{Schema: SchemaSetupWizard, Completed: true, Current: StepFinish, Cluster: c, Revision: c.Revision,
		NodeListener: true, ControllerURL: "https://ctl.example.internal:7404", LocalNode: SetupLocalNode{Available: true, NodeID: c.Setup.NodeID},
		Steps: []SetupStep{{ID: StepOwner, State: StepDone}, {ID: StepCluster, State: StepDone, Detail: "Meridian West"},
			{ID: StepJoin, State: StepDone}, {ID: StepApprove, State: StepDone}, {ID: StepShare, State: StepDone}, {ID: StepFinish, State: StepDone}},
		Commands: []SetupCommand{{ID: "linux-status", Purpose: "validate", Platform: "linux", Title: "Show state", Command: "sudo -u meridian meridian node status"}}}
	checkGolden(t, "cluster.json", SchemaCluster, c, func() any { return &Cluster{} })
	checkGolden(t, "setup_wizard.json", SchemaSetupWizard, w, func() any { return &SetupWizard{} })
}

func TestSetupValidate(t *testing.T) {
	for name, ok := range map[string]bool{"Meridian West": true, "": false, " x": false, "x ": false, "a\nb": false,
		string(make([]byte, 65)): false, "ünïcode ok": true} {
		if err := ValidateClusterName(name); (err == nil) != ok {
			t.Errorf("%q: %v", name, err)
		}
	}
	c := sampleCluster()
	c.Setup.CompletedBy = ""
	if CodeOf(c.Validate()) != CodeInvalidArgument {
		t.Fatal("completed_at without completed_by accepted")
	}
	c = sampleCluster()
	c.Setup.Mode = "push"
	if c.Validate() == nil {
		t.Fatal("unknown mode accepted")
	}
	bad := []SetupJoinRequest{
		{Schema: SchemaSetupJoinRequest},
		{Schema: SchemaSetupJoinRequest, Mode: SetupInvitation, ExpiresIn: 10},
		{Schema: SchemaSetupJoinRequest, Mode: SetupSingleHost, Name: "a\nb"},
	}
	for _, r := range bad {
		if r.Validate() == nil {
			t.Errorf("accepted %+v", r)
		}
	}
	good := SetupJoinRequest{Schema: SchemaSetupJoinRequest, Mode: SetupInvitation, ExpiresIn: 600}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []SetupShareRequest{
		{Schema: SchemaSetupShareRequest, Name: "1web", Path: "/srv"},
		{Schema: SchemaSetupShareRequest, Name: "web"},
		{Schema: SchemaSetupShareRequest, Name: "web", Path: "/srv", Role: "mirror"},
	} {
		if r.Validate() == nil {
			t.Errorf("accepted %+v", r)
		}
	}
}
