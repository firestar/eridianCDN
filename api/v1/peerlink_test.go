package v1

import "testing"

func TestChooseLink(t *testing.T) {
	lan := func(id, addr string) LinkEndpoint { return LinkEndpoint{NodeID: id, OnLAN: true, Reported: addr} }
	cloud := func(id, addr string) LinkEndpoint { return LinkEndpoint{NodeID: id, Reported: addr} }
	l1, l2 := lan("n_l1", "10.0.0.1:7401"), lan("n_l2", "10.0.0.2:7401")
	c1, c2 := cloud("n_c1", "203.0.113.1:7401"), cloud("n_c2", "198.51.100.2:7401")
	cases := []struct {
		name           string
		puller, server LinkEndpoint
		failing        bool
		mode           LinkMode
		addr           string
	}{
		{"lan pulls lan", l1, l2, false, LinkDirect, "10.0.0.2:7401"},
		{"lan pulls cloud", l1, c1, false, LinkDirect, "203.0.113.1:7401"},
		{"cloud pulls lan: lan dials", c1, l1, false, LinkReverse, "203.0.113.1:7401"},
		{"cloud pulls cloud", c1, c2, false, LinkDirect, "198.51.100.2:7401"},
		{"cloud pulls lan without peer listener on cloud", cloud("n_c3", ""), l1, false, LinkNone, ""},
		{"failing direct with reverse possible", c1, c2, true, LinkReverse, "203.0.113.1:7401"},
		{"failing direct, no reverse path", l1, c1, true, LinkDirect, "203.0.113.1:7401"},
		{"explicit public address from cloud", c1, LinkEndpoint{NodeID: "n_l3", OnLAN: true, LAN: "10.0.0.3:7401", Public: "203.0.113.9:7401"}, false, LinkDirect, "203.0.113.9:7401"},
		{"explicit LAN-only from cloud", c1, LinkEndpoint{NodeID: "n_l4", OnLAN: true, LAN: "10.0.0.4:7401"}, false, LinkReverse, "203.0.113.1:7401"},
		{"both private off each other's networks", cloud("n_c4", ""), LinkEndpoint{NodeID: "n_l5", OnLAN: true, LAN: "10.0.0.5:7401"}, false, LinkNone, ""},
	}
	for _, c := range cases {
		got := ChooseLink(c.puller, c.server, c.failing)
		addr := got.PullAddr
		if got.Mode == LinkReverse {
			addr = got.ServeAddr
		}
		if got.Mode != c.mode || addr != c.addr {
			t.Errorf("%s: got %s %q (%s), want %s %q", c.name, got.Mode, addr, got.Reason, c.mode, c.addr)
		}
		if got.Mode != LinkDirect && got.Reason == "" {
			t.Errorf("%s: no reason", c.name)
		}
	}
	// LAN-preferred dial address for a LAN viewer of a dual-homed node.
	if a := DialAddress(l1, LinkEndpoint{NodeID: "x", LAN: "10.9.9.9:1", Public: "203.0.113.5:1"}); a != "10.9.9.9:1" {
		t.Errorf("dual-homed from LAN: %s", a)
	}
}

func TestLinkEndpointOf(t *testing.T) {
	e := LinkEndpointOf("n", ReachResolution{Mode: ReachControllerDials}, "203.0.113.1:7401")
	if e.OnLAN {
		t.Error("controller_dials without LAN address must be off the LAN")
	}
	e = LinkEndpointOf("n", ReachResolution{Mode: ReachControllerDials, Addresses: []ReachAddress{{Role: ReachRoleControl, LAN: "10.0.0.1:7405"}}}, "")
	if !e.OnLAN {
		t.Error("an explicit LAN address puts the node on the LAN")
	}
	e = LinkEndpointOf("n", ReachResolution{Mode: ReachNodeDials, Addresses: []ReachAddress{{Role: ReachRolePeer, Public: "203.0.113.1:7401"}}}, "x:1")
	if !e.OnLAN || e.Public != "203.0.113.1:7401" {
		t.Errorf("endpoint %+v", e)
	}
}

func TestInternalClient(t *testing.T) {
	for addr, want := range map[string]bool{
		"10.1.2.3:5000": true, "192.168.1.9": true, "172.16.0.1:1": true, "127.0.0.1:80": true, "[::1]:80": true,
		"[fd00::1]:443": true, "100.64.1.1:9": true, "169.254.0.5:1": true, "[::ffff:10.0.0.1]:1": true,
		"203.0.113.7:443": false, "8.8.8.8:53": false, "[2001:db8::1]:80": false, "garbage": false, "192.0.2.1:1234": false,
	} {
		if got := InternalClient(addr); got != want {
			t.Errorf("%s: %v", addr, got)
		}
	}
}

func TestResolveExposure(t *testing.T) {
	g, n := "grp_x", "node_x"
	recs := map[string]NodeReach{g: {Scope: ReachScopeGroup, ID: g, Exposure: ExposureInternal}}
	site := &Site{Exposure: ExposurePublic}
	if e, from := ResolveExposure(ResolveReach(recs, n, []string{g}), site); e != ExposureInternal || from != "group:"+g {
		t.Errorf("group: %s %s", e, from)
	}
	recs[n] = NodeReach{Scope: ReachScopeNode, ID: n, Exposure: ExposurePublic}
	if e, from := ResolveExposure(ResolveReach(recs, n, []string{g}), site); e != ExposurePublic || from != "node" {
		t.Errorf("node: %s %s", e, from)
	}
	if e, from := ResolveExposure(ResolveReach(nil, n, nil), &Site{Exposure: ExposureInternal}); e != ExposureInternal || from != "site" {
		t.Errorf("site: %s %s", e, from)
	}
	if e, from := ResolveExposure(ReachResolution{}, nil); e != ExposurePublic || from != "default" {
		t.Errorf("default: %s %s", e, from)
	}
	if err := (&SiteRequest{Schema: SchemaSiteRequest, Name: "x", Exposure: "dmz"}).Validate(); err == nil {
		t.Error("unknown exposure accepted")
	}
}

func TestValidatePeerLinks(t *testing.T) {
	self, p := NewID(PrefixNode), NewID(PrefixNode)
	ok := []PeerLink{{PeerID: p, Serve: LinkReverse, Address: "203.0.113.1:7401", Reason: "r"}}
	if err := validatePeerLinks(ok, self); err != nil {
		t.Fatal(err)
	}
	for name, ls := range map[string][]PeerLink{
		"self":            {{PeerID: self}},
		"dup":             {{PeerID: p}, {PeerID: p}},
		"bad mode":        {{PeerID: p, Pull: "sideways"}},
		"reverse no addr": {{PeerID: p, Serve: LinkReverse}},
		"bad addr":        {{PeerID: p, Address: "nope"}},
	} {
		if validatePeerLinks(ls, self) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestProbeHost(t *testing.T) {
	ctl := ControllerLinkEndpoint
	cloudPeer := LinkEndpoint{NodeID: "c"}
	lanNode := LinkEndpoint{NodeID: "l", OnLAN: true}
	dual := []ReachAddress{{Role: ReachRoleLookupHTTP, LAN: "10.0.0.7:7480", Public: "203.0.113.7:7480"}}
	if h, ok := ProbeHost(ctl, lanNode, ReachRoleLookupHTTP, dual, "192.0.2.1"); !ok || h != "10.0.0.7" {
		t.Errorf("controller: %s %v", h, ok)
	}
	if h, ok := ProbeHost(cloudPeer, lanNode, ReachRoleLookupHTTP, dual, "192.0.2.1"); !ok || h != "203.0.113.7" {
		t.Errorf("cloud peer, dual-homed: %s %v", h, ok)
	}
	if _, ok := ProbeHost(cloudPeer, lanNode, ReachRoleEdgeHTTP, nil, "10.0.0.7"); ok {
		t.Error("a cloud peer must not probe a LAN node's listener")
	}
	if h, ok := ProbeHost(cloudPeer, LinkEndpoint{NodeID: "c2"}, ReachRoleEdgeHTTP, nil, "198.51.100.4"); !ok || h != "198.51.100.4" {
		t.Errorf("cloud to cloud: %s %v", h, ok)
	}
	if ListenKeyRole(NodeKeyListenEdgeTLS) != ReachRoleEdgeHTTPS || ListenKeyRole("nope") != "" {
		t.Error("listen key roles")
	}
}
