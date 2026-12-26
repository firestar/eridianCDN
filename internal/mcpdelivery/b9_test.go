package mcpdelivery_test

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestRemoveServerThroughMCPSettlesProvision (B9): eridian_cloud_provision_action
// remove_server on every server of a provision waiting for approval ends it
// canceled ("every server removed"); after the first of two it still waits.
func TestRemoveServerThroughMCPSettlesProvision(t *testing.T) {
	f := newFixture(t, withCloudWorker)
	var acc apiv1.CloudAccount
	f.owner.ok("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudFake, Name: "Sandbox", CredentialRef: "fake-main"}, nil, &acc)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	pa := map[string]any{"account_id": acc.ID, "region": "us-west-1", "image": "ubuntu-24.04", "size": "small", "network": "edge-net",
		"disk_gib": 64, "quantity": 2}
	var p apiv1.CloudProvision
	ed.confirm("eridian_cloud_provision", pa, ed.preview("eridian_cloud_provision", pa), &p)
	status := func(what string, cond func(apiv1.CloudProvision) bool) apiv1.CloudProvision {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			var q apiv1.CloudProvision
			ed.call("eridian_cloud_provision_status", map[string]any{"provision_id": p.ID}, &q)
			if cond(q) {
				return q
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s %q %s %+v", what, q.State, q.Step, q.Error, q.Servers)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	remove := func(index int) {
		t.Helper()
		args := map[string]any{"provision_id": p.ID, "action": "remove_server", "server_index": index}
		ed.confirm("eridian_cloud_provision_action", args, ed.preview("eridian_cloud_provision_action", args), nil)
	}
	status("awaiting approval", func(q apiv1.CloudProvision) bool { return q.State == apiv1.CloudAwaitingApproval })
	remove(1)
	q := status("first removed", func(q apiv1.CloudProvision) bool {
		return q.Cleanup == "done" && q.Servers[0].State == apiv1.CloudServerDeleted
	})
	if q.State != apiv1.CloudAwaitingApproval {
		t.Fatalf("one of two removed: %s", q.State)
	}
	remove(2)
	q = status("every server removed", func(q apiv1.CloudProvision) bool {
		return q.Cleanup == "done" && q.Servers[1].State == apiv1.CloudServerDeleted
	})
	if q.State != apiv1.CloudCanceled || q.Step != "every server removed" {
		t.Fatalf("every server removed: %s %q", q.State, q.Step)
	}
}
