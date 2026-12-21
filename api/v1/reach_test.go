package v1

import (
	"slices"
	"strings"
	"testing"
)

func TestNodeReachRequestValidate(t *testing.T) {
	ok := NodeReachRequest{Schema: SchemaNodeReachRequest, Mode: ReachControllerDials,
		Addresses:      []ReachAddress{{Role: ReachRoleControl, LAN: "10.0.0.5:7405", Public: "203.0.113.9:7405"}, {Role: ReachRolePeer, Public: "203.0.113.9:7401"}},
		ControllerURLs: []string{"https://ctl.lan:7404"}}
	if err := ok.Validate(ReachScopeNode); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		scope string
		mut   func(*NodeReachRequest)
		field string
	}{
		"mode":            {ReachScopeNode, func(q *NodeReachRequest) { q.Mode = "sideways" }, "mode"},
		"group addresses": {ReachScopeGroup, func(q *NodeReachRequest) {}, "addresses"},
		"no control":      {ReachScopeNode, func(q *NodeReachRequest) { q.Addresses = q.Addresses[1:] }, "addresses"},
		"dup role":        {ReachScopeNode, func(q *NodeReachRequest) { q.Addresses[1].Role = ReachRoleControl }, "addresses[1].role"},
		"empty address":   {ReachScopeNode, func(q *NodeReachRequest) { q.Addresses[1] = ReachAddress{Role: ReachRolePeer} }, "addresses[1].lan"},
		"bare port":       {ReachScopeNode, func(q *NodeReachRequest) { q.Addresses[0].LAN = ":7405" }, "addresses[0].lan"},
		"http url":        {ReachScopeNode, func(q *NodeReachRequest) { q.ControllerURLs = []string{"http://ctl:7404"} }, "controller_urls[0]"},
		"url path":        {ReachScopeNode, func(q *NodeReachRequest) { q.ControllerURLs = []string{"https://ctl:7404/x"} }, "controller_urls[0]"},
		"duplicate url":   {ReachScopeNode, func(q *NodeReachRequest) { q.ControllerURLs = []string{"https://a", "https://a"} }, "controller_urls[1]"},
		"too many urls": {ReachScopeNode, func(q *NodeReachRequest) {
			q.ControllerURLs = []string{"https://a", "https://b", "https://c", "https://d", "https://e"}
		}, "controller_urls"},
		"wrong schema": {ReachScopeNode, func(q *NodeReachRequest) { q.Schema = SchemaNodeReach }, ""},
	}
	for name, c := range cases {
		q := ok
		q.Addresses = slices.Clone(ok.Addresses)
		c.mut(&q)
		err := q.Validate(c.scope)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if c.field != "" && err.(*Error).Field != c.field {
			t.Errorf("%s: field %q, want %q (%v)", name, err.(*Error).Field, c.field, err)
		}
	}
	// Groups carry mode and URLs only.
	g := NodeReachRequest{Schema: SchemaNodeReachRequest, Mode: ReachControllerDials, ControllerURLs: []string{"https://ctl.public:7404"}}
	if err := g.Validate(ReachScopeGroup); err != nil {
		t.Fatal(err)
	}
}

func TestResolveReach(t *testing.T) {
	g1, g2, n := NewID(PrefixGroup), NewID(PrefixGroup), NewID(PrefixNode)
	recs := map[string]NodeReach{
		g1: {Scope: ReachScopeGroup, ID: g1, ControllerURLs: []string{"https://g1"}},
		g2: {Scope: ReachScopeGroup, ID: g2, Mode: ReachControllerDials, ControllerURLs: []string{"https://g2"}},
	}
	r := ResolveReach(recs, n, []string{g1, g2})
	if r.Mode != ReachControllerDials || r.ModeFrom != "group:"+g2 || !slices.Equal(r.ControllerURLs, []string{"https://g1"}) || r.URLsFrom != "group:"+g1 {
		t.Fatalf("groups: %+v", r)
	}
	recs[n] = NodeReach{Scope: ReachScopeNode, ID: n, Mode: ReachNodeDials, Addresses: []ReachAddress{{Role: ReachRolePeer, Public: "203.0.113.1:7401", LAN: "10.0.0.1:7401"}}}
	r = ResolveReach(recs, n, []string{g1, g2})
	if r.Mode != ReachNodeDials || r.ModeFrom != "node" || r.URLsFrom != "group:"+g1 || r.Address(ReachRolePeer) != "10.0.0.1:7401" || r.Address(ReachRoleControl) != "" {
		t.Fatalf("node: %+v", r)
	}
	if d := ResolveReach(nil, n, nil); d.Mode != ReachNodeDials || d.ModeFrom != "default" || d.ControllerURLs != nil {
		t.Fatalf("default: %+v", d)
	}
}

func TestReachEnrollValidate(t *testing.T) {
	q := ReachEnroll{Schema: SchemaReachEnroll, Address: "203.0.113.9:7405", HostKey: "sha256:" + strings.Repeat("0", 64)}
	if err := q.Validate(); err != nil {
		t.Fatal(err)
	}
	q.Address = ":7405"
	if err := q.Validate(); err == nil || err.(*Error).Field != "address" {
		t.Fatalf("bare port: %v", err)
	}
	q.Address, q.HostKey = "h:1", "md5:x"
	if err := q.Validate(); err == nil || err.(*Error).Field != "host_key" {
		t.Fatalf("host key: %v", err)
	}
}

func TestHeartbeatControlListen(t *testing.T) {
	h := Heartbeat{ControlListen: "bad"}
	if err := ValidatePeerAddress(h.ControlListen, true); err == nil {
		t.Fatal("bad control_listen accepted")
	}
	if err := ValidatePeerAddress(":7405", true); err != nil {
		t.Fatal(err)
	}
	if err := (&NodeReachDelivery{Mode: "x"}).Validate(); err == nil {
		t.Fatal("bad reach mode accepted")
	}
}
