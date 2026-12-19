package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Share peer sets (card 40 follow-up). Listing every share-mate in every
// member's snapshot made snapshots grow with fleet size x share size and
// re-sent all of them whenever one member's liveness flipped. Agents that
// advertise CapabilityPeerSets instead get their memberships with
// NodeShare.PeerSet set and no inline Peers; the share's members are one
// shared document per share with its own revision, delivered beside the
// snapshot in ControlResponse.PeerSets as a full set or as a delta from
// the revision the agent acknowledged (Heartbeat.PeerSets). A liveness
// change bumps one peer-set revision per share and sends each member a
// one-entry delta; no snapshot revision moves. Agents without the
// capability keep getting inline peers (meridian.cluster_snapshot/v1 is
// unchanged for them).

// Agent capabilities sent in Heartbeat.Capabilities.
const (
	// CapabilityPeerSets: the agent applies ControlResponse.PeerSets and
	// accepts NodeShare.PeerSet memberships without inline peers.
	CapabilityPeerSets = "peer_sets"

	// MaxCapabilities bounds Heartbeat.Capabilities.
	MaxCapabilities = 16
	// MaxPeerSetMembers bounds one share's peer set: the MaxSharePeers
	// peers a member may list plus the member itself.
	MaxPeerSetMembers = MaxSharePeers + 1
)

var capabilityRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// PeerSetAck is the peer set revision an agent holds for one share
// (Heartbeat.PeerSets). Epoch names the revision lineage (the controller
// boot that first built the set; controllers persist it across
// restarts); Hash is PeerSetHash of the held set, so a controller can
// confirm an unchanged set from another epoch without re-sending it.
// controller can confirm an unchanged set without re-sending it.
type PeerSetAck struct {
	ShareID  string `json:"share_id"`
	Epoch    string `json:"epoch"`
	Revision uint64 `json:"revision"`
	Hash     string `json:"hash"`
}

// PeerSetUpdate brings an agent's peer set of one share to Revision
// (ControlResponse.PeerSets). Full: Peers replace the set. Otherwise Peers
// are added or replaced by node ID and Removed are dropped, relative to
// the revision the agent acknowledged; an update without changes only
// moves the agent to Epoch/Revision (unchanged set). Hash is PeerSetHash
// of the set after applying; an agent whose result differs drops the set
// and acknowledges revision 0 to get a full one.
//
// A peer set lists every approved member of the share, the receiving
// agent included; agents drop themselves before use.
type PeerSetUpdate struct {
	ShareID  string      `json:"share_id"`
	Epoch    string      `json:"epoch"`
	Revision uint64      `json:"revision"`
	Hash     string      `json:"hash"`
	Full     bool        `json:"full,omitempty"`
	Peers    []SharePeer `json:"peers,omitempty"`
	Removed  []string    `json:"removed,omitempty"`
}

// PeerSetHash is the content hash of a peer set ("sha256:<hex>" of its
// peers in node ID order, canonical JSON). Controller and agents compute
// it the same way.
func PeerSetHash(peers []SharePeer) string {
	s := append([]SharePeer{}, peers...) // never nil: empty sets hash as []
	slices.SortFunc(s, func(a, b SharePeer) int { return strings.Compare(a.NodeID, b.NodeID) })
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// HasCapability reports whether the heartbeat advertises capability c.
func (h *Heartbeat) HasCapability(c string) bool { return slices.Contains(h.Capabilities, c) }

func validateCapabilities(cs []string) error {
	if len(cs) > MaxCapabilities {
		return Errorf(CodeInvalidArgument, "at most %d capabilities", MaxCapabilities).WithField("capabilities")
	}
	for i, c := range cs {
		// Unknown capabilities are allowed (newer agents); malformed are not.
		if !capabilityRe.MatchString(c) || slices.Contains(cs[:i], c) {
			return Errorf(CodeInvalidArgument, "invalid or duplicate capability %q", c).WithField(fmt.Sprintf("capabilities[%d]", i))
		}
	}
	return nil
}

func validatePeerSetAcks(acks []PeerSetAck) error {
	if len(acks) > MaxNodeShares {
		return Errorf(CodeInvalidArgument, "at most %d peer sets", MaxNodeShares).WithField("peer_sets")
	}
	seen := map[string]bool{}
	for i, a := range acks {
		f := fmt.Sprintf("peer_sets[%d]", i)
		if err := ValidateID(a.ShareID, PrefixShare); err != nil || seen[a.ShareID] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate share id %q", a.ShareID).WithField(f + ".share_id")
		}
		seen[a.ShareID] = true
		if a.Epoch != "" && !bootIDRe.MatchString(a.Epoch) {
			return NewError(CodeInvalidArgument, "malformed epoch").WithField(f + ".epoch")
		}
		if a.Hash != "" && !hashRe.MatchString(a.Hash) {
			return NewError(CodeInvalidArgument, "hash must be sha256:<64 lowercase hex>").WithField(f + ".hash")
		}
	}
	return nil
}

// Validate checks PeerSetUpdate invariants.
func (u *PeerSetUpdate) Validate() error {
	if err := ValidateID(u.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if !bootIDRe.MatchString(u.Epoch) {
		return NewError(CodeInvalidArgument, "malformed epoch").WithField("epoch")
	}
	if u.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if !hashRe.MatchString(u.Hash) {
		return NewError(CodeInvalidArgument, "hash must be sha256:<64 lowercase hex>").WithField("hash")
	}
	if len(u.Peers) > MaxPeerSetMembers || len(u.Removed) > MaxPeerSetMembers {
		return Errorf(CodeInvalidArgument, "at most %d peers per peer set", MaxPeerSetMembers).WithField("peers")
	}
	if u.Full && len(u.Removed) > 0 {
		return NewError(CodeInvalidArgument, "a full peer set removes nothing").WithField("removed")
	}
	seen := map[string]bool{}
	for i, p := range u.Peers {
		f := fmt.Sprintf("peers[%d]", i)
		if err := ValidateID(p.NodeID, PrefixNode); err != nil || seen[p.NodeID] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate node id %q", p.NodeID).WithField(f + ".node_id")
		}
		seen[p.NodeID] = true
		if !p.Role.Valid() {
			return Errorf(CodeInvalidArgument, "unknown role %q", p.Role).WithField(f + ".role")
		}
		if p.Address != "" {
			if err := ValidatePeerAddress(p.Address, false); err != nil {
				return err.(*Error).WithField(f + ".address")
			}
		}
	}
	for i, id := range u.Removed {
		if err := ValidateID(id, PrefixNode); err != nil || seen[id] {
			return Errorf(CodeInvalidArgument, "invalid, duplicate or re-added node id %q", id).WithField(fmt.Sprintf("removed[%d]", i))
		}
		seen[id] = true
	}
	return nil
}

func validatePeerSetUpdates(us []PeerSetUpdate) error {
	if len(us) > MaxNodeShares {
		return Errorf(CodeInvalidArgument, "at most %d peer sets", MaxNodeShares).WithField("peer_sets")
	}
	seen := map[string]bool{}
	for i := range us {
		if err := us[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("peer_sets[%d].%s", i, e.Field))
		}
		if seen[us[i].ShareID] {
			return Errorf(CodeInvalidArgument, "duplicate share id %q", us[i].ShareID).WithField(fmt.Sprintf("peer_sets[%d].share_id", i))
		}
		seen[us[i].ShareID] = true
	}
	return nil
}
