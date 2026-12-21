package cloud_test

import (
	"net"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/config"
)

// TestProvisionLookupOnlyPeerListener (card PD3 gap 2): a cloud server
// with the lookup role and no agent role gets the peer listener: the
// configuration its installer writes (`config example`) sets agent.listen
// :7401, the firewall plan opens 7401 and the controller records the peer
// address next to the lookup one, so LAN edges that only dial out can open
// reversed links to it.
func TestProvisionLookupOnlyPeerListener(t *testing.T) {
	ex := config.Example([]apiv1.Role{apiv1.RoleLookup})
	if !ex.HasPeerListener() || ex.Agent.Listen != ":7401" {
		t.Fatalf("lookup-only example config has no peer listener: %+v", ex.Agent)
	}
	if err := ex.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := cloud.PortRoles([]apiv1.Role{apiv1.RoleLookup, apiv1.RoleEdge}); !slices.Contains(got, apiv1.RoleAgent) {
		t.Fatalf("port roles %v", got)
	}

	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 1)
	req.Roles = []apiv1.Role{apiv1.RoleLookup}
	est, err := f.svc.Estimate(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var peer, lookup bool
	for _, e := range est.Firewall.Entries {
		if e.Purpose == apiv1.FirewallPurposeController || e.Purpose == apiv1.FirewallPurposeWeb {
			continue
		}
		if slices.Contains(e.Ports, 7401) && slices.Equal(e.Roles, []apiv1.Role{apiv1.RoleLookup}) {
			peer = true
		}
		lookup = lookup || slices.Contains(e.Ports, 7402)
	}
	if !peer || !lookup {
		t.Fatalf("lookup-only firewall plan lacks 7401/7402: %+v", est.Firewall.Entries)
	}
	p := f.provision(req)
	p = f.waitState(p.ID, apiv1.CloudAwaitingApproval)
	sv := p.Servers[0]
	st, err := f.ctl.Reach.Status(f.ctx, sv.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	host, _, _ := net.SplitHostPort(sv.ControlAddress)
	want := net.JoinHostPort(host, "7401")
	var got string
	for _, ad := range st.Addresses {
		if ad.Role == apiv1.ReachRolePeer {
			got = ad.LAN + ad.Public
		}
	}
	if got != want {
		t.Fatalf("peer address of the lookup-only server = %q, want %q (addresses %+v)", got, want, st.Addresses)
	}
	// The recorded addresses make the lookup a peer endpoint others can
	// dial; with a public address (a real cloud server) a node_dials LAN
	// edge serves it reversed (control peerlinks:
	// TestPeerLinksProvisionedLookup).
	ep := apiv1.LinkEndpointOf(sv.NodeID, apiv1.ReachResolution{Mode: st.Mode, Addresses: st.Addresses}, "")
	if !ep.HasPeer() {
		t.Fatalf("lookup endpoint without peer: %+v", ep)
	}
}
