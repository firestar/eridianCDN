package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/transfer"
)

// Cache sync defaults (v42).
const (
	// DefaultSyncQueue bounds pending announcements (and pulls) per peer;
	// beyond it the oldest is dropped.
	DefaultSyncQueue = 256
	// syncDedupeMax bounds the remembered announcements (key + ETag).
	syncDedupeMax = 8192
	// syncTimeout bounds one announcement or pull.
	syncTimeout = 10 * time.Minute
	// maxAnnounceBody bounds an announcement document.
	maxAnnounceBody = 64 << 10
)

// CacheSync shares fresh proxy-cache fills between the edges of a service
// whose cache policy sets sync.mode push (v42, api/v1/cachesync.go). It
// runs on edges with the agent role, on the agent peer listener (mutual
// TLS, node certificates):
//
//	POST /peer/v1/cache/announce                  a peer filled an entry
//	GET  /peer/v1/cache/objects/{service}/{key}   the entry's body
//
// Announcer: after the proxy stores a fresh 200 answer that passes the
// filters (syncable), every peer of the service gets an announcement,
// queued per peer (one at a time, bounded, oldest dropped).
//
// Receiver: an announcement is accepted only from a node listed in the
// service's cache_sync_peers in this node's own snapshot, for a service
// this edge serves. It recomputes the key under its own copy of the
// service and pulls the body when it lacks the entry, verifies size and
// SHA-256, and stores it with the announced headers and expiry (never
// extended), marked synced: served as X-Cache: HIT with X-Cache-Fill:
// peer, and never announced again. Purges and the purge floor apply to
// the announced purge mark like to local fills. Peers that cannot be
// dialed are reached over reversed links (card PD3) like replication.
type CacheSync struct {
	Creds     transfer.Credentials
	Snapshots Snapshots
	// Reverse carries reversed peer links (card PD3); nil: direct only.
	Reverse *transfer.Reverse
	// Edge serves the services (gates) and holds the proxy cache; nil
	// until the edge role sets it: nothing is announced or accepted.
	Edge *Edge
	// QueueLimit bounds pending jobs per peer (0: DefaultSyncQueue).
	QueueLimit int
	Now        func() time.Time
	Log        *slog.Logger

	once    sync.Once
	mu      sync.Mutex
	ctx     context.Context // set by Run; nil: not running
	wg      sync.WaitGroup
	out     map[string]*syncQueue // receiver node -> announcements
	in      map[string]*syncQueue // announcer node -> pulls
	sent    map[string]time.Time  // key|etag -> freshness end announced
	pending map[string]bool       // keys queued or being pulled
	trs     map[string]*syncTransport
	limit   *transfer.Limiter // node transfer cap (agent settings)

	announced, stored, dropped atomic.Uint64
}

type syncTransport struct {
	key string
	tr  *http.Transport
}

// syncJob is one announcement to send or one pull to make.
type syncJob struct {
	peer apiv1.CacheSyncPeer
	ann  apiv1.CacheAnnounce
}

type syncQueue struct {
	jobs    []syncJob
	running bool
}

// fillInfo describes an origin fill the proxy just stored.
type fillInfo struct {
	objPath, query string
	keyHeaders     http.Header
	sha256         string
	// shared: the request carried no Authorization.
	shared bool
	// header is the origin's full response header.
	header http.Header
	// scheme and host are a site's part of the key (siteKeyParts; "" in
	// files mode).
	scheme, host string
}

func (c *CacheSync) init() {
	c.once.Do(func() {
		c.out, c.in = map[string]*syncQueue{}, map[string]*syncQueue{}
		c.sent, c.pending = map[string]time.Time{}, map[string]bool{}
		c.trs = map[string]*syncTransport{}
		c.limit = transfer.NewLimiter(0)
	})
}

func (c *CacheSync) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *CacheSync) log() *slog.Logger {
	if c.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return c.Log
}

// Run enables announcing and pulling until ctx ends (lifecycle service
// "edge.cache_sync").
func (c *CacheSync) Run(ctx context.Context) error {
	c.init()
	c.mu.Lock()
	c.ctx = ctx
	c.mu.Unlock()
	<-ctx.Done()
	// enqueue starts workers under mu while ctx is set: none starts after
	// this, so Wait sees them all.
	c.mu.Lock()
	c.ctx = nil
	c.mu.Unlock()
	c.wg.Wait()
	c.mu.Lock()
	for id, t := range c.trs {
		t.tr.CloseIdleConnections()
		delete(c.trs, id)
	}
	c.mu.Unlock()
	return nil
}

// Routes registers the peer endpoints on the agent peer listener's mux.
func (c *CacheSync) Routes(mux *http.ServeMux) {
	c.init()
	mux.HandleFunc("POST "+apiv1.PeerCacheAnnouncePath, c.handleAnnounce)
	mux.HandleFunc("GET "+apiv1.PeerCacheObjectsPath+"{service}/{key}", c.handleObject)
}

// Counters returns announced, stored and dropped counts since start.
func (c *CacheSync) Counters() (announced, stored, dropped uint64) {
	return c.announced.Load(), c.stored.Load(), c.dropped.Load()
}

// syncable reports whether an entry just filled from the origin may be
// pushed to peers, and otherwise why not.
func syncable(svc *apiv1.NodeService, m *cacheMeta, f *fillInfo, now time.Time) (bool, string) {
	pol := svc.Cache
	if !pol.SyncOn() {
		return false, "sync is off"
	}
	if reason := fillShareable(pol, m, f, now, pol.Sync.MaxObjectBytes, time.Duration(pol.Sync.MinTTLSeconds)*time.Second); reason != "" {
		return false, reason
	}
	return true, ""
}

// fillShareable reports why an entry just filled from the origin may not
// leave this edge ("" = it may), for cache sync (v42) and cache to share
// (v43) alike: only fresh origin fills of 200 answers without credentials
// on the request, without cookies, not private or no-store, varying only
// on key headers, within maxBytes and with at least minTTL freshness left.
func fillShareable(pol *apiv1.CachePolicy, m *cacheMeta, f *fillInfo, now time.Time, maxBytes int64, minTTL time.Duration) string {
	switch {
	case m.Synced:
		return "received by sync"
	case m.FromShare:
		return "loaded from the share"
	case !f.shared:
		return "request carried Authorization"
	case len(f.header.Values("Set-Cookie")) > 0:
		return "response sets a cookie"
	case m.Size > maxBytes:
		return "larger than max_object_bytes"
	case m.FreshTill.Sub(now) < minTTL:
		return "less freshness left than the minimum"
	}
	cc := parseCacheControl(f.header.Values("Cache-Control"))
	if _, ok := cc["private"]; ok {
		return "Cache-Control private"
	}
	if _, ok := cc["no-store"]; ok {
		return "Cache-Control no-store"
	}
	for _, v := range f.header.Values("Vary") {
		for _, name := range strings.Split(v, ",") {
			name = http.CanonicalHeaderKey(strings.TrimSpace(name))
			if varyIgnored(name) {
				continue
			}
			if name == "*" || !slices.Contains(pol.KeyHeaders, name) {
				return "Vary beyond the key headers"
			}
		}
	}
	return ""
}

// filled is called by the proxy after it stored m from the origin.
func (c *CacheSync) filled(svc *apiv1.NodeService, m cacheMeta, f fillInfo) {
	if c == nil || len(svc.CacheSyncPeers) == 0 {
		return
	}
	c.init()
	now := c.now()
	if ok, _ := syncable(svc, &m, &f, now); !ok {
		return
	}
	etag := m.Header.Get("Etag")
	dk := m.Key + "|" + etag
	c.mu.Lock()
	if c.ctx == nil {
		c.mu.Unlock()
		return
	}
	if until, ok := c.sent[dk]; ok && now.Before(until) {
		c.mu.Unlock()
		return // announced already and still fresh there
	}
	if len(c.sent) >= syncDedupeMax {
		for k, t := range c.sent {
			if !now.Before(t) {
				delete(c.sent, k)
			}
		}
		if len(c.sent) >= syncDedupeMax {
			clear(c.sent)
		}
	}
	c.sent[dk] = m.FreshTill
	c.mu.Unlock()
	ann := apiv1.CacheAnnounce{Schema: apiv1.SchemaCacheAnnounce, ServiceID: svc.ServiceID, Key: m.Key, Path: m.Path,
		ObjectPath: f.objPath, Query: f.query, KeyHeaders: f.keyHeaders, Size: m.Size, SHA256: f.sha256,
		Header: m.Header.Clone(), ETag: etag, LastModified: m.Header.Get("Last-Modified"),
		StoredAt: m.StoredAt.UTC(), ExpiresAt: m.FreshTill.UTC(), PurgeMark: m.Mark, Scheme: f.scheme, Host: f.host}
	if len(ann.KeyHeaders) == 0 {
		ann.KeyHeaders = nil
	}
	for _, p := range svc.CacheSyncPeers {
		c.enqueue(false, syncJob{peer: p, ann: ann}, c.announce)
	}
}

// enqueue adds j to its peer's queue (pulls: by announcer, else by
// receiver), dropping the oldest job when full and replacing a queued job
// for the same key; a worker per peer runs fn one job at a time. False
// when sync is not running.
func (c *CacheSync) enqueue(pull bool, j syncJob, fn func(context.Context, syncJob)) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx == nil || c.ctx.Err() != nil {
		c.dropped.Add(1)
		return false
	}
	qs := c.out
	if pull {
		qs = c.in
	}
	q := qs[j.peer.NodeID]
	if q == nil {
		q = &syncQueue{}
		qs[j.peer.NodeID] = q
	}
	if i := slices.IndexFunc(q.jobs, func(x syncJob) bool { return x.ann.Key == j.ann.Key }); i >= 0 {
		q.jobs[i] = j
	} else {
		limit := c.QueueLimit
		if limit <= 0 {
			limit = DefaultSyncQueue
		}
		for len(q.jobs) >= limit {
			c.dropped.Add(1)
			if pull {
				delete(c.pending, q.jobs[0].ann.Key)
			}
			q.jobs = q.jobs[1:]
		}
		q.jobs = append(q.jobs, j)
	}
	if !q.running {
		q.running = true
		c.wg.Add(1)
		go c.work(c.ctx, q, fn)
	}
	return true
}

func (c *CacheSync) work(ctx context.Context, q *syncQueue, fn func(context.Context, syncJob)) {
	defer c.wg.Done()
	for {
		c.mu.Lock()
		if len(q.jobs) == 0 || ctx.Err() != nil {
			q.running = false
			c.mu.Unlock()
			return
		}
		j := q.jobs[0]
		q.jobs = q.jobs[1:]
		c.mu.Unlock()
		jctx, cancel := context.WithTimeout(ctx, syncTimeout)
		fn(jctx, j)
		cancel()
	}
}

// announce sends one announcement.
func (c *CacheSync) announce(ctx context.Context, j syncJob) {
	body, _ := json.Marshal(j.ann)
	res, err := c.request(ctx, j.peer, http.MethodPost, apiv1.PeerCacheAnnouncePath, body)
	if err != nil {
		c.dropped.Add(1)
		c.log().Debug("cache sync announcement failed", "peer", j.peer.NodeID, "service", j.ann.ServiceID, "err", err)
		return
	}
	defer res.Body.Close()
	var r apiv1.CacheAnnounceResult
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if apiv1.Decode(data, apiv1.SchemaCacheAnnounceResult, &r) != nil {
		c.dropped.Add(1)
		return
	}
	c.announced.Add(1)
}

// ---- peer requests ----

// route resolves how peer is reached (card PD3): the transport and URL
// host, or an error when there is no path.
func (c *CacheSync) route(peer apiv1.CacheSyncPeer) (*http.Transport, string, error) {
	l := c.Reverse.Link(peer.NodeID)
	switch l.PullMode() {
	case apiv1.LinkNone:
		return nil, "", apiv1.Errorf(apiv1.CodeUnavailable, "no network path to peer %s: %s", peer.NodeID, l.Reason)
	case apiv1.LinkReverse:
		if c.Reverse == nil {
			return nil, "", apiv1.Errorf(apiv1.CodeUnavailable, "peer %s must dial this node, which has no peer listener", peer.NodeID)
		}
		return c.Reverse.Transport(peer.NodeID, apiv1.DefaultTransportSettings()), transfer.ReverseHost(peer.NodeID), nil
	}
	addr := peer.Address
	if l.Address != "" {
		addr = l.Address
	}
	if addr == "" {
		return nil, "", apiv1.Errorf(apiv1.CodeUnavailable, "peer %s has no peer listener address", peer.NodeID)
	}
	cert, _, _, ok := c.Creds.PeerCredentials()
	if !ok {
		return nil, "", apiv1.NewError(apiv1.CodeUnavailable, "node has no certificate yet")
	}
	key := addr
	if cert.Leaf != nil {
		key += "|" + cert.Leaf.SerialNumber.String()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.trs[peer.NodeID]; t != nil {
		if t.key == key {
			return t.tr, addr, nil
		}
		t.tr.CloseIdleConnections()
	}
	tr := &http.Transport{TLSClientConfig: transfer.ClientTLS(c.Creds, peer.NodeID, c.now), ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 90 * time.Second,
		MaxIdleConnsPerHost: 2}
	c.trs[peer.NodeID] = &syncTransport{key: key, tr: tr}
	return tr, addr, nil
}

// request sends one peer request; non-2xx answers become the peer's typed
// error.
func (c *CacheSync) request(ctx context.Context, peer apiv1.CacheSyncPeer, method, path string, body []byte) (*http.Response, error) {
	tr, host, err := c.route(peer)
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+host+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, fmt.Sprintf("peer %s unreachable", peer.NodeID))
	}
	if res.StatusCode/100 == 2 {
		return res, nil
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var env apiv1.ErrorEnvelope
	if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code.Known() {
		return nil, env.Error
	}
	return nil, apiv1.Errorf(apiv1.CodeUnavailable, "peer %s answered HTTP %d", peer.NodeID, res.StatusCode)
}

// ---- receiver and object server ----

// authorize checks a peer request about service id: the caller is a cache
// sync peer of the service in this node's snapshot and this edge serves
// it. It returns the caller as listed and the service.
func (c *CacheSync) authorize(r *http.Request, id string) (apiv1.CacheSyncPeer, apiv1.NodeService, *Proxy, error) {
	var none apiv1.CacheSyncPeer
	_, ca, _, ok := c.Creds.PeerCredentials()
	if !ok {
		return none, apiv1.NodeService{}, nil, apiv1.NewError(apiv1.CodeUnavailable, "node is not enrolled")
	}
	if r.TLS == nil {
		return none, apiv1.NodeService{}, nil, apiv1.NewError(apiv1.CodeUnauthenticated, "peer certificate required")
	}
	peer, err := transfer.VerifyPeer(r.TLS.PeerCertificates, ca, "", c.now())
	if err != nil {
		return none, apiv1.NodeService{}, nil, apiv1.Wrap(apiv1.CodeUnauthenticated, err, "peer certificate required")
	}
	if err := apiv1.ValidateID(id, apiv1.PrefixService); err != nil {
		return none, apiv1.NodeService{}, nil, err.(*apiv1.Error).WithField("service_id")
	}
	e := c.Edge
	if e == nil || e.Proxy == nil || e.Proxy.init() != nil {
		return none, apiv1.NodeService{}, nil, apiv1.NewError(apiv1.CodeUnavailable, "this node has no edge proxy cache")
	}
	snap, ok := c.Snapshots.Snapshot()
	if !ok {
		return none, apiv1.NodeService{}, nil, apiv1.NewError(apiv1.CodeUnavailable, "no cluster snapshot yet")
	}
	i := slices.IndexFunc(snap.Services, func(s apiv1.NodeService) bool { return s.ServiceID == id })
	if i < 0 {
		return none, apiv1.NodeService{}, nil, apiv1.Errorf(apiv1.CodeNotFound, "service %s is not delivered to this edge", id)
	}
	svc := snap.Services[i]
	j := slices.IndexFunc(svc.CacheSyncPeers, func(p apiv1.CacheSyncPeer) bool { return p.NodeID == peer })
	if svc.OriginKind != apiv1.OriginProxy || !svc.Cache.SyncOn() || j < 0 {
		return none, apiv1.NodeService{}, nil, apiv1.Errorf(apiv1.CodePermissionDenied, "node %s is not a cache sync peer of service %s", peer, id)
	}
	if ok, reason := e.ServiceStatus(id); !ok {
		return none, apiv1.NodeService{}, nil, apiv1.Errorf(apiv1.CodeUnavailable, "service %s is not served here: %s", id, reason)
	}
	return svc.CacheSyncPeers[j], svc, e.Proxy, nil
}

func (c *CacheSync) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	data, err := io.ReadAll(io.LimitReader(r.Body, maxAnnounceBody+1))
	if err != nil || len(data) > maxAnnounceBody {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "announcement too large"))
		return
	}
	var ann apiv1.CacheAnnounce
	if err := apiv1.Decode(data, apiv1.SchemaCacheAnnounce, &ann); err != nil {
		httpapi.WriteError(w, err)
		return
	}
	peer, svc, p, err := c.authorize(r, ann.ServiceID)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	decision, reason := c.decide(p, &svc, &ann)
	if decision == apiv1.CacheAnnouncePull {
		c.mu.Lock()
		dup := c.pending[ann.Key]
		if !dup {
			c.pending[ann.Key] = true
		}
		c.mu.Unlock()
		switch {
		case dup:
			decision, reason = apiv1.CacheAnnounceSkip, "already queued"
		case !c.enqueue(true, syncJob{peer: peer, ann: ann}, c.pull):
			c.mu.Lock()
			delete(c.pending, ann.Key)
			c.mu.Unlock()
			decision, reason = apiv1.CacheAnnounceSkip, "cache sync is not running"
		}
	}
	httpapi.WriteJSON(w, http.StatusAccepted, apiv1.CacheAnnounceResult{Schema: apiv1.SchemaCacheAnnounceResult,
		Decision: decision, Reason: reason})
}

// decide is the receiver's choice for ann under its copy svc.
func (c *CacheSync) decide(p *Proxy, svc *apiv1.NodeService, ann *apiv1.CacheAnnounce) (string, string) {
	now := c.now()
	if reason := c.storable(svc, ann, now); reason != "" {
		return apiv1.CacheAnnounceSkip, reason
	}
	if p.uncached.outdates(ann.Key, ann.StoredAt, now) {
		return apiv1.CacheAnnounceSkip, "the origin no longer lets it be cached"
	}
	if m, have := p.cache.get(ann.Key, now); have && !purged(svc, &m) {
		if m.Header.Get("Etag") == ann.ETag && !m.FreshTill.Before(ann.ExpiresAt) {
			return apiv1.CacheAnnounceSkip, "already cached"
		}
		if now.Before(m.FreshTill) && m.StoredAt.After(ann.StoredAt) {
			return apiv1.CacheAnnounceSkip, "a newer copy is cached"
		}
	}
	p.fmu.Lock()
	_, busy := p.flights[ann.Key]
	p.fmu.Unlock()
	if busy {
		return apiv1.CacheAnnounceSkip, "filling from the origin"
	}
	return apiv1.CacheAnnouncePull, ""
}

// storable reports why ann may not be stored under svc ("" = it may).
func (c *CacheSync) storable(svc *apiv1.NodeService, ann *apiv1.CacheAnnounce, now time.Time) string {
	pol := svc.Cache
	switch {
	case !pol.SyncOn():
		return "sync is off"
	case ann.Size > pol.Sync.MaxObjectBytes || ann.Size > pol.MaxObjectBytes:
		return "larger than sync.max_object_bytes"
	case ann.ExpiresAt.Sub(now) < time.Duration(pol.Sync.MinTTLSeconds)*time.Second:
		return "less freshness left than sync.min_ttl_seconds"
	case !syncPathOK(svc, ann.Path, ann.ObjectPath):
		return "path outside the service or not the object's request path"
	case isSite(svc) != (ann.Scheme != ""):
		return "delivery mode differs"
	case cacheKeyAt(svc, ann.ObjectPath, ann.Query, ann.KeyHeaders, ann.Scheme, ann.Host) != ann.Key:
		return "cache key differs (service changed)"
	case isSite(svc) && !siteStorable(pol, ann.Header):
		return "a site does not keep this answer"
	}
	cc := parseCacheControl(ann.Header.Values("Cache-Control"))
	if _, ok := cc["private"]; ok {
		return "Cache-Control private"
	}
	if _, ok := cc["no-store"]; ok {
		return "Cache-Control no-store"
	}
	if purged(svc, &cacheMeta{Mark: ann.PurgeMark, Path: ann.Path}) {
		return "purged"
	}
	return ""
}

// pull fetches, verifies and stores one announced entry.
func (c *CacheSync) pull(ctx context.Context, j syncJob) {
	defer func() {
		c.mu.Lock()
		delete(c.pending, j.ann.Key)
		c.mu.Unlock()
	}()
	if err := c.fetch(ctx, j); err != nil {
		c.dropped.Add(1)
		c.log().Warn("cache sync pull failed", "peer", j.peer.NodeID, "service", j.ann.ServiceID, "err", err)
	}
}

// fetch pulls j's body from the announcer and stores it when it verifies
// and the entry is still storable under the current snapshot.
func (c *CacheSync) fetch(ctx context.Context, j syncJob) error {
	ann := j.ann
	e := c.Edge
	if e == nil || e.Proxy == nil || e.Proxy.init() != nil {
		return errors.New("no edge proxy cache")
	}
	p := e.Proxy
	snap, ok := c.Snapshots.Snapshot()
	if ok && snap.Agent != nil {
		c.limit.SetRate(snap.Agent.TransferCapBytes()) // node transfer cap (card 42b)
	} else {
		c.limit.SetRate(0)
	}
	res, err := c.request(ctx, j.peer, http.MethodGet, apiv1.PeerCacheObjectsPath+ann.ServiceID+"/"+ann.Key, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	cw, err := p.cache.begin()
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(cw, h), transfer.LimitReader(ctx, io.LimitReader(res.Body, ann.Size+1), c.limit))
	if err == nil && n != ann.Size {
		err = fmt.Errorf("body is %d bytes, announced %d", n, ann.Size)
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != ann.SHA256 {
		err = errors.New("body does not match the announced sha256")
	}
	if err != nil {
		cw.abort()
		return err
	}
	// Re-check under the snapshot now applied: purges may have arrived and
	// the service may have changed or been withdrawn during the download.
	now := c.now()
	snap, ok = c.Snapshots.Snapshot()
	i := -1
	if ok {
		i = slices.IndexFunc(snap.Services, func(s apiv1.NodeService) bool { return s.ServiceID == ann.ServiceID })
	}
	if i < 0 {
		cw.abort()
		return fmt.Errorf("service %s is no longer delivered", ann.ServiceID)
	}
	svc := snap.Services[i]
	if reason := c.storable(&svc, &ann, now); reason != "" {
		cw.abort()
		c.log().Debug("cache sync entry not stored", "service", ann.ServiceID, "reason", reason)
		return nil
	}
	if p.uncached.outdates(ann.Key, ann.StoredAt, now) {
		cw.abort()
		return nil
	}
	if m, have := p.cache.get(ann.Key, now); have && now.Before(m.FreshTill) && !m.StoredAt.Before(ann.StoredAt) {
		cw.abort()
		return nil // a local fill won meanwhile
	}
	kept := keptHeaders(ann.Header)
	if isSite(&svc) {
		kept = siteStoredHeaders(ann.Header)
	}
	meta := cacheMeta{Key: ann.Key, ServiceID: ann.ServiceID, Path: ann.Path, Header: kept,
		StoredAt: ann.StoredAt, FreshTill: ann.ExpiresAt, Mark: ann.PurgeMark, Synced: true}
	if meta.StoredAt.After(now) {
		meta.StoredAt = now
	}
	if err := cw.commit(meta); err != nil {
		return err
	}
	c.stored.Add(1)
	return nil
}

func (c *CacheSync) handleObject(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, svc, p, err := c.authorize(r, r.PathValue("service"))
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	key := r.PathValue("key")
	if !validKey(key) {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "invalid cache key").WithField("key"))
		return
	}
	f, m, err := p.cache.open(key)
	if err != nil {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeNotFound, "entry is not cached"))
		return
	}
	defer f.Close()
	if m.ServiceID != svc.ServiceID || purged(&svc, &m) || !c.now().Before(m.FreshTill) {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeNotFound, "entry is not cached"))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprint(m.Size))
	w.WriteHeader(http.StatusOK)
	io.Copy(w, f)
}

// syncPathOK reports whether path is the request path that fetches obj
// under svc (as Proxy.serve maps them), so purges match a synced entry
// exactly like a local fill.
func syncPathOK(svc *apiv1.NodeService, path, obj string) bool {
	rel, ok := strings.CutPrefix(path, svc.PathPrefix)
	if !ok {
		return false
	}
	if rel == obj {
		return true
	}
	return svc.IndexDocument != "" && (rel == "" || strings.HasSuffix(rel, "/")) && rel+svc.IndexDocument == obj
}
