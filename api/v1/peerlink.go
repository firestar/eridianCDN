package v1

import (
	"fmt"
	"net"
	"net/netip"
)

// Peer links across private networks (card PD3, contract v38). The
// controller sits on a private network nothing can dial into, and so may
// some nodes ("on the LAN"); others (cloud VMs) are reachable from the
// internet. A replication pull or a lookup's index and status reads
// normally dial the serving node's peer listener. When the puller cannot
// reach the server but the server can reach the puller, the controller
// reverses the link: the serving node dials the puller's peer listener
// (mutual TLS both ways, POST PeerReversePath upgrading to
// PeerReverseProto) and the puller sends its usual requests over that
// connection, the serving node answering them with its peer endpoints.
// The protocol on the connection is unchanged.
//
// The controller decides each link from reachability (ResolveReach:
// mode and explicit LAN/public addresses) and live link health
// (telemetry), and delivers the result to both ends in
// ClusterSnapshot.peer_links. Only links that differ from the default
// (direct pull at the delivered address) are listed, so clusters without
// reach records get no entries.
//
// Exposure marks edges internal (only clients on private networks may be
// sent to them) or public (default), per site and per node or group
// (reach records); lookups never send a public client to an internal
// edge, whatever the route's strategy.

// PeerReversePath is the peer listener endpoint a serving node opens a
// reversed connection on; PeerReverseProto the HTTP Upgrade token.
const (
	PeerReversePath  = "/peer/v1/reverse"
	PeerReverseProto = "eridian-peer-reverse/1"
)

// MaxPeerLinks bounds a snapshot's peer links.
const MaxPeerLinks = 4096

// Exposure says which clients an edge may serve.
type Exposure string

const (
	ExposurePublic   Exposure = "public"
	ExposureInternal Exposure = "internal"
)

// Valid reports whether e is a known exposure.
func (e Exposure) Valid() bool { return e == ExposurePublic || e == ExposureInternal }

func validateExposure(e Exposure, field string) error {
	if e != "" && !e.Valid() {
		return Errorf(CodeInvalidArgument, "exposure must be public or internal, got %q", e).WithField(field)
	}
	return nil
}

// LinkMode is how one side of a link reaches the other.
type LinkMode string

const (
	// LinkDirect: the pulling node dials the serving node (default).
	LinkDirect LinkMode = "direct"
	// LinkReverse: the serving node dials the pulling node, which sends
	// its requests over that connection.
	LinkReverse LinkMode = "reverse"
	// LinkNone: neither can dial the other.
	LinkNone LinkMode = "none"
)

// Valid reports whether m is a known mode.
func (m LinkMode) Valid() bool { return m == LinkDirect || m == LinkReverse || m == LinkNone }

// PeerLink is this node's link with one peer (share peer, or lookup and
// edge) as delivered in its snapshot.
type PeerLink struct {
	PeerID string `json:"peer_id"`
	// Pull is how this node fetches from PeerID; empty: direct.
	Pull LinkMode `json:"pull,omitempty"`
	// Serve is how PeerID fetches from this node; reverse: this node
	// dials PeerID at Address and answers PeerID's requests over the
	// connection. Empty: direct (PeerID dials).
	Serve LinkMode `json:"serve,omitempty"`
	// Address is where this node dials PeerID when it differs from the
	// address in its share peers and routes (e.g. the public address of a
	// node off this node's network), and always when Serve is reverse.
	Address string `json:"address,omitempty"`
	// Reason explains a reversed or impossible direction.
	Reason string `json:"reason,omitempty"`
}

// PullMode is l's pull mode with the default filled in.
func (l PeerLink) PullMode() LinkMode {
	if l.Pull == "" {
		return LinkDirect
	}
	return l.Pull
}

// ServeMode is l's serve mode with the default filled in.
func (l PeerLink) ServeMode() LinkMode {
	if l.Serve == "" {
		return LinkDirect
	}
	return l.Serve
}

func validatePeerLinks(ls []PeerLink, self string) error {
	if len(ls) > MaxPeerLinks {
		return Errorf(CodeInvalidArgument, "at most %d peer links", MaxPeerLinks).WithField("peer_links")
	}
	seen := map[string]bool{}
	for i, l := range ls {
		f := fmt.Sprintf("peer_links[%d]", i)
		if err := ValidateID(l.PeerID, PrefixNode); err != nil || l.PeerID == self || seen[l.PeerID] {
			return NewError(CodeInvalidArgument, "invalid or duplicate peer").WithField(f + ".peer_id")
		}
		seen[l.PeerID] = true
		if l.Pull != "" && !l.Pull.Valid() {
			return Errorf(CodeInvalidArgument, "unknown link mode %q", l.Pull).WithField(f + ".pull")
		}
		if l.Serve != "" && !l.Serve.Valid() {
			return Errorf(CodeInvalidArgument, "unknown link mode %q", l.Serve).WithField(f + ".serve")
		}
		if l.Address != "" {
			if err := ValidatePeerAddress(l.Address, false); err != nil {
				return err.(*Error).WithField(f + ".address")
			}
		}
		if l.ServeMode() == LinkReverse && l.Address == "" {
			return NewError(CodeInvalidArgument, "a reversed link needs the address to dial").WithField(f + ".address")
		}
		if !validText(l.Reason, 256) {
			return NewError(CodeInvalidArgument, "reason must be at most 256 printable characters").WithField(f + ".reason")
		}
	}
	return nil
}

// LinkEndpoint is one node's side of the reachability computation.
type LinkEndpoint struct {
	NodeID string
	// OnLAN: the node is on the controller's private network: it dials
	// the controller itself (node_dials) or has an explicit LAN address.
	OnLAN bool
	// LAN and Public are its explicit peer addresses; Reported the peer
	// address in use (heartbeat) when there is no explicit one.
	LAN, Public, Reported string
}

// LinkEndpointOf builds node id's endpoint from its reach resolution and
// reported peer address.
func LinkEndpointOf(id string, res ReachResolution, reported string) LinkEndpoint {
	e := LinkEndpoint{NodeID: id, OnLAN: res.Mode != ReachControllerDials, Reported: reported}
	for _, a := range res.Addresses {
		if a.LAN != "" {
			e.OnLAN = true
		}
		if a.Role == ReachRolePeer {
			e.LAN, e.Public = a.LAN, a.Public
		}
	}
	return e
}

// HasPeer reports whether the node runs a peer listener others know of.
func (e LinkEndpoint) HasPeer() bool { return e.LAN != "" || e.Public != "" || e.Reported != "" }

// DialAddress is where from reaches to's peer listener; "" when it
// cannot. A public address is reachable from anywhere, a LAN address only
// from the LAN; a reported (not explicit) address from the same side, or
// from the LAN when to is off it (an internet host).
func DialAddress(from, to LinkEndpoint) string {
	switch {
	case to.Public != "":
		if from.OnLAN && to.LAN != "" {
			return to.LAN
		}
		return to.Public
	case to.LAN != "":
		if from.OnLAN {
			return to.LAN
		}
		return ""
	case to.Reported == "":
		return ""
	case from.OnLAN || !to.OnLAN:
		return to.Reported
	}
	return ""
}

// LinkChoice is the controller's decision for one directional link.
type LinkChoice struct {
	Mode LinkMode
	// PullAddr is where the puller dials (direct); ServeAddr where the
	// server dials the puller (reverse).
	PullAddr, ServeAddr string
	Reason              string
}

// ChooseLink decides how puller fetches from server: direct when the
// puller can dial the server, unless that link was seen failing and the
// server can dial the puller; reversed when only the server can dial;
// none otherwise.
func ChooseLink(puller, server LinkEndpoint, directFailing bool) LinkChoice {
	direct, reverse := DialAddress(puller, server), DialAddress(server, puller)
	switch {
	case direct != "" && (!directFailing || reverse == ""):
		return LinkChoice{Mode: LinkDirect, PullAddr: direct}
	case reverse != "" && direct != "":
		return LinkChoice{Mode: LinkReverse, ServeAddr: reverse, Reason: "direct connections fail; the serving node dials instead"}
	case reverse != "":
		return LinkChoice{Mode: LinkReverse, ServeAddr: reverse, Reason: reachWhy(puller, server) + "; the serving node dials instead"}
	}
	return LinkChoice{Mode: LinkNone, Reason: reachWhy(puller, server) + " and " + reachWhy(server, puller)}
}

// reachWhy says why from cannot dial to.
func reachWhy(from, to LinkEndpoint) string {
	if !to.HasPeer() {
		return to.NodeID + " has no peer listener"
	}
	if from.OnLAN {
		return from.NodeID + " cannot reach " + to.NodeID
	}
	return to.NodeID + " is on the private network, " + from.NodeID + " is not"
}

// InternalClient reports whether a client address (host or host:port)
// is on a private network: RFC 1918, unique local, loopback, link-local
// or shared address space (100.64/10). Unparseable addresses are public.
func InternalClient(addr string) bool {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || cgnat.Contains(ip)
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// ResolveExposure is a node's effective exposure: its reach resolution's
// (node or group record), else its site's, else public. from names the
// level ("node", "group:<id>", "site" or "default").
func ResolveExposure(res ReachResolution, site *Site) (Exposure, string) {
	if res.Exposure != "" {
		return res.Exposure, res.ExposureFrom
	}
	if site != nil && site.Exposure != "" {
		return site.Exposure, "site"
	}
	return ExposurePublic, "default"
}

// ListenKeyRole is the reach role of a node listen key ("" when none).
func ListenKeyRole(key string) ReachRole {
	switch key {
	case NodeKeyListenAgent:
		return ReachRolePeer
	case NodeKeyListenLookup:
		return ReachRoleLookupHTTP
	case NodeKeyListenEdge:
		return ReachRoleEdgeHTTP
	case NodeKeyListenEdgeTLS:
		return ReachRoleEdgeHTTPS
	}
	return ""
}

// ControllerLinkEndpoint is the controller's side of the reachability
// computation: it is on its private network (the LAN).
var ControllerLinkEndpoint = LinkEndpoint{NodeID: "controller", OnLAN: true}

// ProbeHost is the host from reaches node to's role listener at (card
// PD3): the explicit role address (LAN for viewers on the LAN, else the
// public one), else fallback (the host the node is otherwise known at)
// when from is on the node's side or the node is off the LAN. ok false:
// from cannot reach it.
func ProbeHost(from, to LinkEndpoint, role ReachRole, toAddrs []ReachAddress, fallback string) (host string, ok bool) {
	hostOf := func(a string) string {
		h, _, err := net.SplitHostPort(a)
		if err != nil {
			return a
		}
		return h
	}
	for _, a := range toAddrs {
		if a.Role != role {
			continue
		}
		if from.OnLAN && a.LAN != "" {
			return hostOf(a.LAN), true
		}
		if a.Public != "" {
			return hostOf(a.Public), true
		}
		return "", false
	}
	if to.OnLAN && !from.OnLAN {
		return "", false
	}
	return fallback, fallback != ""
}
