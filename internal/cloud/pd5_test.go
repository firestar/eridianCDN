package cloud_test

import (
	"context"
	"sync"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// TestOpenWebRedirectsEdgePorts (card PD5): edges created with open_web
// get the in-VM redirect of public 80/443 to the edge listeners from the
// installer (the managed firewall opens 80/443); other servers do not.
func TestOpenWebRedirectsEdgePorts(t *testing.T) {
	f := newFixture(t)
	var web struct {
		sync.Mutex
		nodes map[string]bool
	}
	web.nodes = map[string]bool{}
	f.opts.WebListeners = func(_ context.Context, _ apiv1.Actor, nodeID string) error {
		web.Lock()
		defer web.Unlock()
		web.nodes[nodeID] = true
		return nil
	}
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 1)
	req.Roles, req.OpenWeb = []apiv1.Role{apiv1.RoleEdge}, true
	p := f.waitState(f.provision(req).ID, apiv1.CloudAwaitingApproval)
	vm := f.ctl.VMs.Get(p.Servers[0].Address)
	if vm.WebRedirect == nil || *vm.WebRedirect != (cloud.WebRedirect{HTTPPort: 7403, HTTPSPort: 7443}) {
		t.Fatalf("open_web edge redirect: %+v", vm.WebRedirect)
	}
	plain := request(a.ID, 1)
	plain.Roles, plain.NamePrefix = []apiv1.Role{apiv1.RoleEdge}, "plain"
	q := f.waitState(f.provision(plain).ID, apiv1.CloudAwaitingApproval)
	if vm := f.ctl.VMs.Get(q.Servers[0].Address); vm.WebRedirect != nil {
		t.Fatalf("redirect without open_web: %+v", vm.WebRedirect)
	}
	// The open_web edge's HTTPS listener is turned on; the other's is not.
	web.Lock()
	defer web.Unlock()
	if !web.nodes[p.Servers[0].NodeID] || web.nodes[q.Servers[0].NodeID] || p.Servers[0].NodeID == "" {
		t.Fatalf("web listeners turned on for %v (open_web node %s, plain node %s)", web.nodes, p.Servers[0].NodeID, q.Servers[0].NodeID)
	}
}
