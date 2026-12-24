package cloud

import (
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestReachAddressesOpenWeb: a public open_web edge is advertised on
// public 80 and 443 (the VM redirects both to the edge listeners), so
// route tests reach HTTPS on 443 rather than the guessed internal 7443.
func TestReachAddressesOpenWeb(t *testing.T) {
	roles := []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge, apiv1.RoleLookup}
	got, ok := reachAddresses(roles, true, false, "203.0.113.7:7405")
	if !ok {
		t.Fatal("not ok")
	}
	want := []apiv1.ReachAddress{
		{Role: apiv1.ReachRoleControl, Public: "203.0.113.7:7405"},
		{Role: apiv1.ReachRolePeer, Public: "203.0.113.7:7401"},
		{Role: apiv1.ReachRoleLookupHTTP, Public: "203.0.113.7:7402"},
		{Role: apiv1.ReachRoleEdgeHTTP, Public: "203.0.113.7:80"},
		{Role: apiv1.ReachRoleEdgeHTTPS, Public: "203.0.113.7:443"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("open_web public:\n got %+v\nwant %+v", got, want)
	}

	// Without open_web: the edge's own port, no HTTPS entry.
	got, _ = reachAddresses([]apiv1.Role{apiv1.RoleEdge}, false, false, "203.0.113.7:7405")
	if len(got) != 2 || got[1] != (apiv1.ReachAddress{Role: apiv1.ReachRoleEdgeHTTP, Public: "203.0.113.7:7403"}) {
		t.Fatalf("plain edge: %+v", got)
	}
	// A private address never claims the public redirect.
	got, _ = reachAddresses([]apiv1.Role{apiv1.RoleEdge}, true, false, "10.0.0.5:7405")
	if len(got) != 2 || got[1] != (apiv1.ReachAddress{Role: apiv1.ReachRoleEdgeHTTP, LAN: "10.0.0.5:7403"}) {
		t.Fatalf("private open_web edge: %+v", got)
	}
	// Open web without the edge role adds nothing for HTTPS.
	got, _ = reachAddresses([]apiv1.Role{apiv1.RoleAgent}, true, false, "203.0.113.7:7405")
	if slices.ContainsFunc(got, func(a apiv1.ReachAddress) bool { return a.Role == apiv1.ReachRoleEdgeHTTPS }) {
		t.Fatalf("agent-only open_web: %+v", got)
	}
	if _, ok := reachAddresses(roles, true, false, "no-port"); ok {
		t.Fatal("bad control address accepted")
	}
}

// TestReachAddressesNameserver (D5 gap 3): a server planned as a
// nameserver gets reach role dns at port 53 on its host, public or LAN;
// without the switch no dns entry is recorded.
func TestReachAddressesNameserver(t *testing.T) {
	dns := func(got []apiv1.ReachAddress) []apiv1.ReachAddress {
		var out []apiv1.ReachAddress
		for _, a := range got {
			if a.Role == apiv1.ReachRoleDNS {
				out = append(out, a)
			}
		}
		return out
	}
	got, _ := reachAddresses([]apiv1.Role{apiv1.RoleAgent}, false, true, "203.0.113.7:7405")
	if d := dns(got); len(d) != 1 || d[0] != (apiv1.ReachAddress{Role: apiv1.ReachRoleDNS, Public: "203.0.113.7:53"}) {
		t.Fatalf("public nameserver: %+v", got)
	}
	got, _ = reachAddresses([]apiv1.Role{apiv1.RoleAgent}, false, true, "10.0.0.5:7405")
	if d := dns(got); len(d) != 1 || d[0] != (apiv1.ReachAddress{Role: apiv1.ReachRoleDNS, LAN: "10.0.0.5:53"}) {
		t.Fatalf("LAN nameserver: %+v", got)
	}
	got, _ = reachAddresses([]apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, true, false, "203.0.113.7:7405")
	if d := dns(got); len(d) != 0 {
		t.Fatalf("switch off: %+v", got)
	}
	// The record passes the reach request validation.
	got, _ = reachAddresses([]apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge, apiv1.RoleLookup}, true, true, "203.0.113.7:7405")
	req := apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Mode: apiv1.ReachControllerDials, Addresses: got}
	if err := req.Validate(apiv1.ReachScopeNode); err != nil {
		t.Fatalf("reach request with dns: %v", err)
	}
}
