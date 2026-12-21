package v1

import (
	"net/http"
	"strings"
	"time"
)

// Cache to share (v43). A proxy service whose cache policy sets share
// writes the fresh origin fills of its edges into a share as plain files,
// so the share replicates them to its other members: an edge that is a
// member of the share serves a cache miss from its local copy (X-Cache:
// HIT, X-Cache-Fill: share) without an origin request.
//
// Layout inside the member folder (share-relative):
//
//	<request path>                        the body (see the edge's mapping)
//	.eridian-cache/<cache key>.json       eridian.cache_share_meta/v1
//
// Edges write through temporary ".eridian-partial-*" names in the target
// directory (never inventoried, so never replicated mid-write) and rename
// into place. Only fills that cache sync could push are written (200,
// no Authorization on the request, no Set-Cookie, not private/no-store,
// Vary only on key headers, within max_object_bytes, at least
// CacheShareMinTTL of freshness left); entries that came from the share
// or from a peer are never written back.

// Cache to share limits and defaults.
const (
	// DefaultCacheShareMaxObjectBytes is share.max_object_bytes when unset
	// (capped at the policy's max_object_bytes).
	DefaultCacheShareMaxObjectBytes = 64 << 20
	// DefaultCacheShareMaxTotalBytes is share.max_total_bytes when unset.
	DefaultCacheShareMaxTotalBytes = 4 << 30
	// MaxCacheShareTotalBytes bounds share.max_total_bytes.
	MaxCacheShareTotalBytes = 1 << 40
	// CacheShareMinTTL is the freshness (seconds) a fill needs left to be
	// written to the share.
	CacheShareMinTTL = 60
	// CacheShareMetaDir holds the metadata files in the share folder.
	CacheShareMetaDir = ".eridian-cache"
	// CacheFillShare is the X-Cache-Fill value of answers loaded from the
	// share.
	CacheFillShare = "share"
)

// SchemaCacheShareMeta is the metadata file of one cached object in the
// share.
const SchemaCacheShareMeta = "eridian.cache_share_meta/v1"

// CacheShare configures cache to share of a proxy service
// (CachePolicy.share).
type CacheShare struct {
	// ShareID is the share the edges write to and read from; delivering
	// edges that are not members of it neither write nor read.
	ShareID string `json:"share_id"`
	// MaxObjectBytes: larger entries are not written (0 on requests means
	// DefaultCacheShareMaxObjectBytes, capped at the policy's
	// max_object_bytes).
	MaxObjectBytes int64 `json:"max_object_bytes"`
	// MaxTotalBytes bounds what each edge wrote for the service; beyond it
	// the edge removes its least recently used files (0 on requests means
	// DefaultCacheShareMaxTotalBytes).
	MaxTotalBytes int64 `json:"max_total_bytes"`
}

// ShareOn reports whether c writes fills to a share.
func (c *CachePolicy) ShareOn() bool { return c != nil && c.Share != nil && c.Share.ShareID != "" }

// normalizeShare fills share defaults given the policy's object limit.
func normalizeShare(s *CacheShare, maxObject int64) *CacheShare {
	if s == nil {
		return nil
	}
	n := *s
	n.ShareID = strings.TrimSpace(n.ShareID)
	if n.MaxObjectBytes == 0 {
		n.MaxObjectBytes = min(DefaultCacheShareMaxObjectBytes, maxObject)
	}
	if n.MaxTotalBytes == 0 {
		n.MaxTotalBytes = DefaultCacheShareMaxTotalBytes
	}
	return &n
}

// validate checks share invariants against the policy's object limit.
func (s *CacheShare) validate(maxObject int64) error {
	if err := ValidateID(s.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("cache.share.share_id")
	}
	switch {
	case s.MaxObjectBytes < 1 || s.MaxObjectBytes > maxObject:
		return Errorf(CodeInvalidArgument, "share.max_object_bytes must be 1-%d (the policy's max_object_bytes)", maxObject).WithField("cache.share.max_object_bytes")
	case s.MaxTotalBytes < s.MaxObjectBytes || s.MaxTotalBytes > MaxCacheShareTotalBytes:
		return Errorf(CodeInvalidArgument, "share.max_total_bytes must be share.max_object_bytes-%d", int64(MaxCacheShareTotalBytes)).WithField("cache.share.max_total_bytes")
	}
	return nil
}

// NodeCacheShare is this edge's membership of a proxy service's cache
// share (NodeService.cache_share), resolved by the controller: absent when
// the edge is not a member (the feature is then off on it).
type NodeCacheShare struct {
	ShareID string `json:"share_id"`
	// Path is the member folder on this node.
	Path string `json:"path"`
	// Write: the membership sends local changes (read_write, send_only),
	// so the edge writes its fills; otherwise it only reads.
	Write bool `json:"write,omitempty"`
}

func validateNodeCacheShare(s *NodeService) error {
	cs := s.CacheShare
	if cs == nil {
		return nil
	}
	switch {
	case !s.Cache.ShareOn() || s.Cache.Share.ShareID != cs.ShareID:
		return NewError(CodeInvalidArgument, "cache_share needs cache.share with the same share_id").WithField("cache_share.share_id")
	case cs.Path == "" || len(cs.Path) > MaxLocalPathLen:
		return Errorf(CodeInvalidArgument, "cache_share.path must be 1-%d bytes", MaxLocalPathLen).WithField("cache_share.path")
	}
	return nil
}

// CacheShareMeta describes one cached object in the share
// (eridian.cache_share_meta/v1, <folder>/.eridian-cache/<key>.json).
type CacheShareMeta struct {
	Schema    string `json:"schema"`
	ServiceID string `json:"service_id"`
	// Key is the cache key (hex SHA-256; it names this file).
	Key string `json:"key"`
	// Path and Query are the request path (purge matching) and the query
	// in the key (as sent to the origin).
	Path  string `json:"path"`
	Query string `json:"query,omitempty"`
	// File is the body's share-relative path.
	File   string `json:"file"`
	Status int    `json:"status"`
	// Header are the stored response headers served with the body.
	Header       http.Header `json:"header"`
	ETag         string      `json:"etag,omitempty"`
	LastModified string      `json:"last_modified,omitempty"`
	StoredAt     time.Time   `json:"stored_at"`
	// ExpiresAt is the absolute freshness end; edges never serve the body
	// past it without revalidating with the origin.
	ExpiresAt time.Time `json:"expires_at"`
	// PurgeMark is the service's purge sequence when the body was fetched.
	PurgeMark uint64 `json:"purge_mark"`
	Size      int64  `json:"size"`
	// SHA256 is the body's hex digest.
	SHA256 string `json:"sha256"`
	// WriterNodeID wrote the body; only it evicts the file (max_total_bytes)
	// by least recent AccessedAt.
	WriterNodeID string    `json:"writer_node_id,omitempty"`
	AccessedAt   time.Time `json:"accessed_at,omitzero"`
}

// Validate checks CacheShareMeta invariants.
func (m *CacheShareMeta) Validate() error {
	if err := CheckSchema(m.Schema, SchemaCacheShareMeta); err != nil {
		return err
	}
	if err := ValidateID(m.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	switch {
	case !ValidCacheKey(m.Key):
		return NewError(CodeInvalidArgument, "key must be 64 lowercase hex digits").WithField("key")
	case !ValidCacheKey(m.SHA256):
		return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField("sha256")
	case m.Size < 0 || m.Size > MaxObjectBytesLimit:
		return Errorf(CodeInvalidArgument, "size must be 0-%d", int64(MaxObjectBytesLimit)).WithField("size")
	case m.Status != http.StatusOK:
		return NewError(CodeInvalidArgument, "status must be 200").WithField("status")
	case m.Path == "" || len(m.Path) > MaxPurgePathLen || m.Path[0] != '/':
		return NewError(CodeInvalidArgument, "path must be an absolute request path").WithField("path")
	case len(m.Query) > MaxPurgePathLen:
		return NewError(CodeInvalidArgument, "query too long").WithField("query")
	case ValidatePath(m.File) != nil || strings.HasPrefix(strings.ToLower(m.File), ".eridian"):
		return NewError(CodeInvalidArgument, "file must be a share-relative path outside .eridian names").WithField("file")
	case m.ExpiresAt.IsZero() || m.StoredAt.IsZero() || m.ExpiresAt.Before(m.StoredAt):
		return NewError(CodeInvalidArgument, "expires_at must follow stored_at").WithField("expires_at")
	case m.WriterNodeID != "" && ValidateID(m.WriterNodeID, PrefixNode) != nil:
		return NewError(CodeInvalidArgument, "writer_node_id must be a node ID").WithField("writer_node_id")
	}
	for _, seg := range strings.Split(m.File, "/") {
		if strings.HasPrefix(strings.ToLower(seg), ".eridian") {
			return NewError(CodeInvalidArgument, "file must not use .eridian names").WithField("file")
		}
	}
	n := 0
	for k, vs := range m.Header {
		n += len(k)
		for _, v := range vs {
			n += len(v)
		}
	}
	if n > maxAnnounceHeaderBytes {
		return Errorf(CodeInvalidArgument, "headers exceed %d bytes", maxAnnounceHeaderBytes).WithField("header")
	}
	return nil
}
