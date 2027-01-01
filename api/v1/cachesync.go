package v1

import (
	"fmt"
	"net/http"
	"regexp"
	"time"
)

// Cache sync (v42). A proxy service whose cache policy sets sync.mode
// "push" shares fresh origin fills between its edges: the edge that
// filled a cacheable object from the origin announces it to the service's
// other delivering edges (NodeService.cache_sync_peers, one per other site
// first), each of which pulls the body from the announcer over the agent
// peer listener (mutual TLS, reversed peer links where the announcer
// cannot be dialed), verifies size and SHA-256 and stores it with the
// announced headers and expiry. Their first visitor is then a HIT
// (X-Cache: HIT, X-Cache-Fill: peer) without an origin request.
//
//	POST /peer/v1/cache/announce                      eridian.cache_announce/v1 -> eridian.cache_announce_result/v1
//	GET  /peer/v1/cache/objects/{service}/{key}       the cached body
//
// Only entries a peer could have filled itself are synced: 200 answers
// that the policy stores, without credentials in the request, within the
// sync size limit and with at least min_ttl_seconds of freshness left.
// Entries received by sync are never announced again.

// Cache sync modes.
const (
	CacheSyncOff  CacheSyncMode = "off"
	CacheSyncPush CacheSyncMode = "push"
)

// Cache sync limits and defaults.
const (
	// DefaultCacheSyncMaxObjectBytes is sync.max_object_bytes when unset
	// (capped at the policy's max_object_bytes).
	DefaultCacheSyncMaxObjectBytes = 64 << 20
	// DefaultCacheSyncMinTTL is sync.min_ttl_seconds when unset.
	DefaultCacheSyncMinTTL = 60
	// MaxCacheSyncPeers bounds NodeService.cache_sync_peers.
	MaxCacheSyncPeers = 64
	// maxAnnounceHeaderBytes bounds the stored headers of an announcement.
	maxAnnounceHeaderBytes = 16 << 10
)

// Peer listener paths of cache sync.
const (
	PeerCacheAnnouncePath = "/peer/v1/cache/announce"
	// PeerCacheObjectsPath is followed by {service}/{key}.
	PeerCacheObjectsPath = "/peer/v1/cache/objects/"
	// HeaderCacheFill marks answers served from an entry another edge
	// filled (value "peer").
	HeaderCacheFill = "X-Cache-Fill"
)

// Cache sync peer message schemas.
const (
	SchemaCacheAnnounce       = "eridian.cache_announce/v1"
	SchemaCacheAnnounceResult = "eridian.cache_announce_result/v1"
)

// CacheSyncMode selects whether fills are shared between edges.
type CacheSyncMode string

// Valid reports whether m is a known mode.
func (m CacheSyncMode) Valid() bool { return m == CacheSyncOff || m == CacheSyncPush }

// CacheSync configures cache sync of a proxy service (CachePolicy.sync).
type CacheSync struct {
	// Mode is off (default) or push.
	Mode CacheSyncMode `json:"mode"`
	// MaxObjectBytes: larger entries are not synced (0 on requests means
	// DefaultCacheSyncMaxObjectBytes, capped at the policy's
	// max_object_bytes).
	MaxObjectBytes int64 `json:"max_object_bytes"`
	// MinTTLSeconds: only entries with at least this much freshness left
	// are synced (0 on requests means DefaultCacheSyncMinTTL).
	MinTTLSeconds int `json:"min_ttl_seconds"`
}

// SyncOn reports whether c pushes fills to peers.
func (c *CachePolicy) SyncOn() bool { return c != nil && c.Sync != nil && c.Sync.Mode == CacheSyncPush }

// normalizeSync fills sync defaults given the policy's object limit.
func normalizeSync(s *CacheSync, maxObject int64) *CacheSync {
	if s == nil {
		return nil
	}
	n := *s
	if n.Mode == "" {
		n.Mode = CacheSyncOff
	}
	if n.MaxObjectBytes == 0 {
		n.MaxObjectBytes = min(DefaultCacheSyncMaxObjectBytes, maxObject)
	}
	if n.MinTTLSeconds == 0 {
		n.MinTTLSeconds = DefaultCacheSyncMinTTL
	}
	return &n
}

// validate checks sync invariants against the policy's object limit.
func (s *CacheSync) validate(maxObject int64) error {
	switch {
	case !s.Mode.Valid():
		return Errorf(CodeInvalidArgument, "sync.mode must be off or push, got %q", s.Mode).WithField("cache.sync.mode")
	case s.MaxObjectBytes < 1 || s.MaxObjectBytes > maxObject:
		return Errorf(CodeInvalidArgument, "sync.max_object_bytes must be 1-%d (the policy's max_object_bytes)", maxObject).WithField("cache.sync.max_object_bytes")
	case s.MinTTLSeconds < 1 || s.MinTTLSeconds > MaxCacheTTL:
		return Errorf(CodeInvalidArgument, "sync.min_ttl_seconds must be 1-%d", MaxCacheTTL).WithField("cache.sync.min_ttl_seconds")
	}
	return nil
}

// CacheSyncPeer is another delivering edge of a proxy service that syncs
// its cache (NodeService.cache_sync_peers): it runs the agent role, so it
// has a peer listener.
type CacheSyncPeer struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	SiteID string `json:"site_id,omitempty"`
	// Address is its peer listener address as it reported it (peer_links
	// may re-address or reverse the link).
	Address string `json:"address,omitempty"`
}

func validateCacheSyncPeers(s *NodeService) error {
	if len(s.CacheSyncPeers) == 0 {
		return nil
	}
	if !s.Cache.SyncOn() {
		return NewError(CodeInvalidArgument, "cache sync peers need cache.sync.mode push").WithField("cache_sync_peers")
	}
	if len(s.CacheSyncPeers) > MaxCacheSyncPeers {
		return Errorf(CodeInvalidArgument, "at most %d cache sync peers", MaxCacheSyncPeers).WithField("cache_sync_peers")
	}
	seen := map[string]bool{}
	for i, p := range s.CacheSyncPeers {
		f := fmt.Sprintf("cache_sync_peers[%d]", i)
		if err := ValidateID(p.NodeID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".node_id")
		}
		if seen[p.NodeID] {
			return Errorf(CodeInvalidArgument, "duplicate peer %s", p.NodeID).WithField(f + ".node_id")
		}
		seen[p.NodeID] = true
		if p.SiteID != "" {
			if err := ValidateID(p.SiteID, PrefixSite); err != nil {
				return err.(*Error).WithField(f + ".site_id")
			}
		}
	}
	return nil
}

// CacheAnnounce tells a peer edge that the sender filled one cache entry
// from the origin (eridian.cache_announce/v1). The receiver recomputes the
// key from object_path, query and key_headers under its own copy of the
// service, so it only ever stores what it would have fetched itself.
type CacheAnnounce struct {
	Schema    string `json:"schema"`
	ServiceID string `json:"service_id"`
	// Key is the cache key (hex SHA-256; it also names the object).
	Key string `json:"key"`
	// Path is the request path (purge matching); ObjectPath and Query
	// what was fetched from the origin.
	Path       string      `json:"path"`
	ObjectPath string      `json:"object_path"`
	Query      string      `json:"query,omitempty"`
	KeyHeaders http.Header `json:"key_headers,omitempty"`
	Size       int64       `json:"size"`
	// SHA256 is the body's hex digest.
	SHA256 string `json:"sha256"`
	// Header are the stored response headers served with the body.
	Header       http.Header `json:"header"`
	ETag         string      `json:"etag,omitempty"`
	LastModified string      `json:"last_modified,omitempty"`
	StoredAt     time.Time   `json:"stored_at"`
	// ExpiresAt is the entry's absolute freshness end; receivers keep it
	// (never extend it).
	ExpiresAt time.Time `json:"expires_at"`
	// PurgeMark is the service's purge sequence when the sender fetched
	// the entry; receivers apply their purges to it.
	PurgeMark uint64 `json:"purge_mark"`
	// Scheme and Host are part of a site's key (contract v51 4.3, 4.4):
	// scheme always (http or https), host with an endpoint that sends the
	// client's host upstream. Both absent in files mode.
	Scheme string `json:"scheme,omitempty"`
	Host   string `json:"host,omitempty"`
}

var cacheKeyRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidCacheKey reports whether k is a cache key (64 lowercase hex).
func ValidCacheKey(k string) bool { return cacheKeyRe.MatchString(k) }

// Validate checks CacheAnnounce invariants.
func (a *CacheAnnounce) Validate() error {
	if err := CheckSchema(a.Schema, SchemaCacheAnnounce); err != nil {
		return err
	}
	if err := ValidateID(a.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	switch {
	case !ValidCacheKey(a.Key):
		return NewError(CodeInvalidArgument, "key must be 64 lowercase hex digits").WithField("key")
	case !cacheKeyRe.MatchString(a.SHA256):
		return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField("sha256")
	case a.Size < 0 || a.Size > MaxObjectBytesLimit:
		return Errorf(CodeInvalidArgument, "size must be 0-%d", int64(MaxObjectBytesLimit)).WithField("size")
	case a.Path == "" || len(a.Path) > MaxPurgePathLen || a.Path[0] != '/':
		return NewError(CodeInvalidArgument, "path must be an absolute request path").WithField("path")
	case len(a.ObjectPath) > MaxPurgePathLen || len(a.Query) > MaxPurgePathLen:
		return NewError(CodeInvalidArgument, "object_path or query too long").WithField("object_path")
	case a.ExpiresAt.IsZero() || a.StoredAt.IsZero() || a.ExpiresAt.Before(a.StoredAt):
		return NewError(CodeInvalidArgument, "expires_at must follow stored_at").WithField("expires_at")
	case len(a.KeyHeaders) > MaxCacheKeyHeaders:
		return Errorf(CodeInvalidArgument, "at most %d key_headers", MaxCacheKeyHeaders).WithField("key_headers")
	case a.Scheme != "" && a.Scheme != "http" && a.Scheme != "https" || a.Scheme == "" && a.Host != "":
		return NewError(CodeInvalidArgument, "scheme must be http or https, and host needs it").WithField("scheme")
	case len(a.Host) > 253:
		return NewError(CodeInvalidArgument, "host too long").WithField("host")
	}
	n := 0
	for k, vs := range a.Header {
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

// Cache announce decisions.
const (
	CacheAnnouncePull = "pull" // the receiver queued a pull
	CacheAnnounceSkip = "skip" // it needs nothing (see reason)
)

// CacheAnnounceResult is a receiver's answer to an announcement
// (eridian.cache_announce_result/v1).
type CacheAnnounceResult struct {
	Schema   string `json:"schema"`
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}
