package v1

import (
	"strings"
	"testing"
)

func samplePeerSetUpdate() PeerSetUpdate {
	peers := []SharePeer{
		{NodeID: fixedID(PrefixNode, 2), Role: ShareReadWrite, Address: "10.0.0.2:7401", SiteID: fixedID(PrefixSite, 2)},
		{NodeID: fixedID(PrefixNode, 1), Role: ShareReceiveOnly, Lost: true},
	}
	return PeerSetUpdate{ShareID: fixedID(PrefixShare, 1), Epoch: "Y29udHJvbGxlcmJvb3Q", Revision: 3,
		Hash: PeerSetHash(peers), Full: true, Peers: peers}
}

func TestPeerSetHash(t *testing.T) {
	u := samplePeerSetUpdate()
	rev := []SharePeer{u.Peers[1], u.Peers[0]}
	if PeerSetHash(rev) != u.Hash || !ValidHash(u.Hash) {
		t.Fatalf("hash depends on order or is malformed: %s", u.Hash)
	}
	changed := []SharePeer{u.Peers[0], u.Peers[1]}
	changed[1].Lost = false
	if PeerSetHash(changed) == u.Hash {
		t.Fatal("hash ignores lost")
	}
	if PeerSetHash(nil) != PeerSetHash([]SharePeer{}) {
		t.Fatal("empty sets hash differently")
	}
}

func TestPeerSetValidation(t *testing.T) {
	hb := sampleHeartbeat()
	hb.Capabilities = []string{CapabilityPeerSets, "future_thing"}
	hb.PeerSets = []PeerSetAck{{ShareID: fixedID(PrefixShare, 1), Epoch: "Y29udHJvbGxlcmJvb3Q", Revision: 3, Hash: samplePeerSetUpdate().Hash}, {ShareID: fixedID(PrefixShare, 2)}}
	if err := hb.Validate(); err != nil {
		t.Fatal(err)
	}
	if !hb.HasCapability(CapabilityPeerSets) {
		t.Fatal("capability not found")
	}
	for name, mut := range map[string]func(h *Heartbeat){
		"bad capability": func(h *Heartbeat) { h.Capabilities = []string{"Peer Sets"} },
		"dup capability": func(h *Heartbeat) { h.Capabilities = []string{"a", "a"} },
		"many":           func(h *Heartbeat) { h.Capabilities = strings.Split(strings.Repeat("a,", MaxCapabilities+1), ",") },
		"ack share":      func(h *Heartbeat) { h.PeerSets[0].ShareID = "x" },
		"dup ack":        func(h *Heartbeat) { h.PeerSets[1].ShareID = h.PeerSets[0].ShareID },
		"ack epoch":      func(h *Heartbeat) { h.PeerSets[0].Epoch = "short" },
		"ack hash":       func(h *Heartbeat) { h.PeerSets[0].Hash = "abc" },
	} {
		h := *hb
		h.PeerSets = append([]PeerSetAck(nil), hb.PeerSets...)
		mut(&h)
		if err := h.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := sampleControl()
	c.PeerSets = []PeerSetUpdate{samplePeerSetUpdate()}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(u *PeerSetUpdate){
		"share":       func(u *PeerSetUpdate) { u.ShareID = "x" },
		"epoch":       func(u *PeerSetUpdate) { u.Epoch = "" },
		"revision":    func(u *PeerSetUpdate) { u.Revision = 0 },
		"hash":        func(u *PeerSetUpdate) { u.Hash = "" },
		"dup peer":    func(u *PeerSetUpdate) { u.Peers[1].NodeID = u.Peers[0].NodeID },
		"role":        func(u *PeerSetUpdate) { u.Peers[0].Role = "x" },
		"address":     func(u *PeerSetUpdate) { u.Peers[0].Address = ":1" },
		"full remove": func(u *PeerSetUpdate) { u.Removed = []string{fixedID(PrefixNode, 3)} },
		"re-added":    func(u *PeerSetUpdate) { u.Full = false; u.Removed = []string{u.Peers[0].NodeID} },
		"removed id":  func(u *PeerSetUpdate) { u.Full = false; u.Removed = []string{"x"} },
	} {
		u := samplePeerSetUpdate()
		u.Peers = append([]SharePeer(nil), u.Peers...)
		mut(&u)
		cc := *c
		cc.PeerSets = []PeerSetUpdate{u}
		if err := cc.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	cc := *c
	cc.PeerSets = []PeerSetUpdate{samplePeerSetUpdate(), samplePeerSetUpdate()}
	if err := cc.Validate(); err == nil {
		t.Error("duplicate share accepted")
	}
}
