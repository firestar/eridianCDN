package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleSite() *Site {
	return &Site{Schema: SchemaSite, ID: fixedID(PrefixSite, 2), Name: "San Francisco", Description: "SFO rack 2", Revision: 3}
}

func sampleGroup() *Group {
	return &Group{Schema: SchemaGroup, ID: fixedID(PrefixGroup, 3), Name: "edge-west", Revision: 1}
}

func sampleHeartbeat() *Heartbeat {
	return &Heartbeat{
		Schema: SchemaHeartbeat, NodeID: fixedID(PrefixNode, 1), BootID: "Zm9vYmFyYmF6cXV4", Seq: 42,
		StartedAt: t0, SentAt: t0.Add(time.Hour), Version: "0.1.0", Roles: []Role{RoleAgent, RoleEdge},
		AppliedRevision: 7, ControllerBoot: "Y29udHJvbGxlcmJvb3Q", Status: StatusDegraded,
		Checks:   []HealthCheck{{Name: "inventory", Status: StatusOK}, {Name: "disk", Status: StatusDegraded, Message: "92% full"}},
		InFlight: 3, WaitSeconds: 25,
	}
}

func sampleSnapshot() *ClusterSnapshot {
	n := sampleNode()
	n.Membership, n.Delivery, n.Revision = MembershipApproved, DeliveryActive, 5
	return &ClusterSnapshot{Schema: SchemaClusterSnapshot, NodeID: n.ID, Revision: 8, GeneratedAt: t0,
		Node: *n, Site: sampleSite(), Groups: []Group{*sampleGroup()}}
}

func sampleControl() *ControlResponse {
	return &ControlResponse{Schema: SchemaControl, NodeID: fixedID(PrefixNode, 1), ControllerBoot: "Y29udHJvbGxlcmJvb3Q",
		Time: t0, Revision: 8, Snapshot: sampleSnapshot(), HeartbeatSeconds: 25, StaleAfterSeconds: 60}
}

func sampleNodeHealth() *NodeHealth {
	hb := t0.Add(time.Hour)
	return &NodeHealth{
		Schema: SchemaNodeHealth, NodeID: fixedID(PrefixNode, 1), Name: "sfo-edge-01", Membership: MembershipApproved,
		Delivery: DeliveryDraining, SiteID: fixedID(PrefixSite, 2), GroupIDs: []string{fixedID(PrefixGroup, 3)},
		Connectivity: ConnOnline, Status: StatusOK, Checks: []HealthCheck{{Name: "inventory", Status: StatusOK}},
		LastHeartbeatAt: &hb, BootID: "Zm9vYmFyYmF6cXV4", AgentStartedAt: &t0, Version: "0.1.0",
		DesiredRevision: 8, AppliedRevision: 8, InSync: true, Drained: true,
	}
}

func TestControlGolden(t *testing.T) {
	// Reuse TestGolden's machinery through its table shape.
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"heartbeat.json", SchemaHeartbeat, sampleHeartbeat(), func() any { return &Heartbeat{} }},
		{"control.json", SchemaControl, sampleControl(), func() any { return &ControlResponse{} }},
		{"node_health.json", SchemaNodeHealth, sampleNodeHealth(), func() any { return &NodeHealth{} }},
		{"site.json", SchemaSite, sampleSite(), func() any { return &Site{} }},
		{"group.json", SchemaGroup, sampleGroup(), func() any { return &Group{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

func TestControlValidation(t *testing.T) {
	if err := sampleHeartbeat().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(h *Heartbeat){
		"node":       func(h *Heartbeat) { h.NodeID = "node_x" },
		"boot":       func(h *Heartbeat) { h.BootID = "short" },
		"seq":        func(h *Heartbeat) { h.Seq = 0 },
		"version":    func(h *Heartbeat) { h.Version = "" },
		"controller": func(h *Heartbeat) { h.Roles = []Role{RoleController} },
		"no roles":   func(h *Heartbeat) { h.Roles = nil },
		"status":     func(h *Heartbeat) { h.Status = "sad" },
		"check name": func(h *Heartbeat) { h.Checks = []HealthCheck{{Name: "Disk Space", Status: StatusOK}} },
		"dup check": func(h *Heartbeat) {
			h.Checks = []HealthCheck{{Name: "a", Status: StatusOK}, {Name: "a", Status: StatusOK}}
		},
		"message":   func(h *Heartbeat) { h.Checks = []HealthCheck{{Name: "a", Status: StatusOK, Message: "a\x00b"}} },
		"in flight": func(h *Heartbeat) { h.InFlight = -1 },
		"wait":      func(h *Heartbeat) { h.WaitSeconds = MaxControlWait + 1 },
		"sent":      func(h *Heartbeat) { h.SentAt = time.Time{} },
	} {
		h := sampleHeartbeat()
		mut(h)
		if err := h.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("heartbeat %s: %v", name, err)
		}
	}

	if err := sampleControl().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(c *ControlResponse){
		"revision":  func(c *ControlResponse) { c.Snapshot.Revision = 9 },
		"node":      func(c *ControlResponse) { c.Snapshot.NodeID = fixedID(PrefixNode, 9) },
		"heartbeat": func(c *ControlResponse) { c.StaleAfterSeconds = c.HeartbeatSeconds },
		"boot":      func(c *ControlResponse) { c.ControllerBoot = "" },
		"site":      func(c *ControlResponse) { c.Snapshot.Site.ID = fixedID(PrefixSite, 9) },
		"group":     func(c *ControlResponse) { c.Snapshot.Groups[0].Name = "" },
		"held":      func(c *ControlResponse) { c.Snapshot.Node.Membership = MembershipPending },
	} {
		c := sampleControl()
		mut(c)
		if err := c.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("control %s: %v", name, err)
		}
	}
	// Errors inside the snapshot keep their path.
	c := sampleControl()
	c.Snapshot.Node.Hostname = "bad host"
	if err := c.Validate(); err == nil || err.(*Error).Field != "snapshot.node.hostname" {
		t.Fatalf("nested field: %v", err)
	}

	ok := NodeAssignment{Schema: SchemaNodeAssignment, SiteID: fixedID(PrefixSite, 2), GroupIDs: []string{fixedID(PrefixGroup, 3)}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	dup := ok
	dup.GroupIDs = []string{fixedID(PrefixGroup, 3), fixedID(PrefixGroup, 3)}
	wrong := ok
	wrong.SiteID = fixedID(PrefixGroup, 3)
	for _, a := range []NodeAssignment{dup, wrong} {
		if err := a.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("assignment %+v accepted", a)
		}
	}
	if err := (&NodeDelivery{Schema: SchemaNodeDelivery, Delivery: "paused"}).Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Error("unknown delivery accepted")
	}
	if err := (&NodeMaintenance{Schema: SchemaNodeMaintenance, Reason: strings.Repeat("x", 300)}).Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Error("long reason accepted")
	}
	if err := (&SiteRequest{Schema: SchemaSiteRequest, Name: "  "}).Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Error("blank site name accepted")
	}
	if err := (&GroupRequest{Schema: SchemaSiteRequest, Name: "x"}).Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Error("wrong schema accepted")
	}
	h := sampleNodeHealth()
	h.Connectivity = "lost"
	if err := h.Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Error("unknown connectivity accepted")
	}
}
