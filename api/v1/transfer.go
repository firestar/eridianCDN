package v1

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Replication transfers (card 10). Nodes replicate share content directly
// with each other over mutual TLS on the agent peer listener; the
// controller only tells each member who its peers are (NodeShare.Peers)
// and never carries content. A receiving member pulls a peer's inventory,
// fetches a FileManifest for each file version it needs and downloads the
// file chunk by chunk, verifying every chunk against the manifest and the
// whole file against the inventory hash before it is renamed into place.

// Transfer limits.
const (
	// MaxSharePeers bounds the peers listed for one share in a snapshot.
	MaxSharePeers = 1000
	// MinChunkSize is the smallest manifest chunk size (bytes); chunk sizes
	// are powers of two chosen so a file has at most MaxManifestChunks.
	MinChunkSize int64 = 4 << 20
	// MaxManifestChunks bounds the chunks of one manifest.
	MaxManifestChunks = 16384
	maxPeerAddressLen = 261
)

// SharePeer is another member of a share as delivered in its members'
// snapshots: its role and, when it runs a peer listener, the address
// other members reach it at. Site, groups and Lost let every member
// compute the same replica placement (card 12).
type SharePeer struct {
	NodeID   string    `json:"node_id"`
	Role     ShareRole `json:"role"`
	Address  string    `json:"address,omitempty"` // host:port of the peer listener
	SiteID   string    `json:"site_id,omitempty"`
	GroupIDs []string  `json:"group_ids,omitempty"`
	// Lost: offline, never connected, or its folder is rejected or
	// unavailable; placement skips it until it returns.
	Lost bool `json:"lost,omitempty"`
}

// ChunkSize returns the manifest chunk size for a file of size bytes: the
// smallest power of two >= MinChunkSize that keeps the file within
// MaxManifestChunks chunks. Every node computes the same value, so a
// partial download can resume from any peer holding the same version.
func ChunkSize(size int64) int64 {
	c := MinChunkSize
	for c < (1<<62) && (size+c-1)/c > MaxManifestChunks {
		c <<= 1
	}
	return c
}

// FileManifest describes one file version for a chunked transfer
// (meridian.file_manifest/v1): its size, content hash and the SHA-256 of
// every ChunkSize slice in order (the last may be shorter).
type FileManifest struct {
	Schema    string    `json:"schema"`
	NodeID    string    `json:"node_id"` // source node
	ShareID   string    `json:"share_id"`
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	Hash      string    `json:"hash"` // sha256:<hex> of the whole content
	Mode      uint32    `json:"mode"`
	ModTime   time.Time `json:"mtime"`
	ChunkSize int64     `json:"chunk_size"`
	Chunks    []string  `json:"chunks"` // sha256:<hex> per chunk
}

// ChunkCount returns the number of chunks a file of size bytes has with
// chunk size cs (0 for an empty file).
func ChunkCount(size, cs int64) int {
	if size <= 0 || cs <= 0 {
		return 0
	}
	return int((size + cs - 1) / cs)
}

// Validate checks FileManifest invariants.
func (m *FileManifest) Validate() error {
	if err := CheckSchema(m.Schema, SchemaFileManifest); err != nil {
		return err
	}
	if err := ValidateID(m.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if err := ValidateID(m.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if err := ValidatePath(m.Path); err != nil {
		return err.(*Error).WithField("path")
	}
	if m.Size < 0 {
		return NewError(CodeInvalidArgument, "size must be >= 0").WithField("size")
	}
	if !hashRe.MatchString(m.Hash) {
		return NewError(CodeInvalidArgument, "hash must be sha256:<64 lowercase hex>").WithField("hash")
	}
	if m.Mode&^0o777 != 0 {
		return NewError(CodeInvalidArgument, "mode may only carry permission bits").WithField("mode")
	}
	if m.ModTime.IsZero() {
		return NewError(CodeInvalidArgument, "mtime required").WithField("mtime")
	}
	if m.ChunkSize != ChunkSize(m.Size) {
		return Errorf(CodeInvalidArgument, "chunk_size must be %d for size %d", ChunkSize(m.Size), m.Size).WithField("chunk_size")
	}
	if len(m.Chunks) != ChunkCount(m.Size, m.ChunkSize) {
		return Errorf(CodeInvalidArgument, "want %d chunks, got %d", ChunkCount(m.Size, m.ChunkSize), len(m.Chunks)).WithField("chunks")
	}
	for i, c := range m.Chunks {
		if !hashRe.MatchString(c) {
			return NewError(CodeInvalidArgument, "chunk hash must be sha256:<64 lowercase hex>").WithField(fmt.Sprintf("chunks[%d]", i))
		}
	}
	return nil
}

// ValidHash reports whether h is "sha256:<64 lowercase hex>".
func ValidHash(h string) bool { return hashRe.MatchString(h) }

// ValidatePeerAddress checks a peer listener address "host:port". With
// allowEmptyHost a bare ":port" is accepted (heartbeats: the controller
// substitutes the address the node connected from).
func ValidatePeerAddress(addr string, allowEmptyHost bool) error {
	if len(addr) > maxPeerAddressLen {
		return NewError(CodeInvalidArgument, "peer address too long")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return Errorf(CodeInvalidArgument, "peer address %q must be host:port", addr)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return Errorf(CodeInvalidArgument, "peer address %q has an invalid port", addr)
	}
	switch {
	case host == "":
		if !allowEmptyHost {
			return Errorf(CodeInvalidArgument, "peer address %q needs a host", addr)
		}
	case net.ParseIP(host) != nil:
		if ip := net.ParseIP(host); ip.IsUnspecified() || ip.IsMulticast() {
			return Errorf(CodeInvalidArgument, "peer address %q must not be unspecified or multicast", addr)
		}
	case len(host) > 253 || !hostnameRe.MatchString(host) || strings.HasSuffix(host, "."):
		return Errorf(CodeInvalidArgument, "peer address %q has an invalid host", addr)
	}
	return nil
}

func validateSharePeers(peers []SharePeer, self string) error {
	if len(peers) > MaxSharePeers {
		return Errorf(CodeInvalidArgument, "at most %d peers per share", MaxSharePeers).WithField("peers")
	}
	seen := map[string]bool{}
	for i, p := range peers {
		f := fmt.Sprintf("peers[%d]", i)
		if err := ValidateID(p.NodeID, PrefixNode); err != nil || seen[p.NodeID] || p.NodeID == self {
			return Errorf(CodeInvalidArgument, "invalid, duplicate or own node id %q", p.NodeID).WithField(f + ".node_id")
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
	return nil
}

// Sends reports whether the role offers its local changes to peers.
func (r ShareRole) Sends() bool { return r == ShareReadWrite || r == ShareSendOnly }
