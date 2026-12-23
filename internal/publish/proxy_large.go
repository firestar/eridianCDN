package publish

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Objects that do not go through the cache. A fill asks for the whole
// object without the client's Range; when the answer turns out too large
// for the cache (or not cacheable), the client's own request is sent
// instead, and the edge remembers the object so that later requests skip
// the useless download.

const (
	// uncachedFor is how long an object is remembered.
	uncachedFor = 10 * time.Minute
	// uncachedMax bounds the remembered objects.
	uncachedMax = 8192
)

type uncachedMark struct {
	// large: over limit bytes, for every request. Otherwise the answer was
	// not cacheable: only range requests skip the fill, so that a changed
	// answer is still found and cached.
	large bool
	limit int64
	mark  uint64 // purge sequence and path: a purge forgets the object
	path  string
	at    time.Time // of the origin's answer
	until time.Time
}

type uncachedBook struct {
	mu sync.Mutex
	m  map[string]uncachedMark // by cache key
}

func (b *uncachedBook) add(key string, m uncachedMark, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]uncachedMark{}
	}
	if len(b.m) >= uncachedMax {
		for k, x := range b.m {
			if !now.Before(x.until) {
				delete(b.m, k)
			}
		}
		if len(b.m) >= uncachedMax {
			clear(b.m)
		}
	}
	m.at, m.until = now, now.Add(uncachedFor)
	b.m[key] = m
}

// outdates reports whether the origin has said that key is not cached since
// a copy stored at stored was fetched.
func (b *uncachedBook) outdates(key string, stored, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.m[key]
	return ok && now.Before(m.until) && !stored.After(m.at)
}

// notCacheable drops what is stored for f after the origin answered at now
// that it may not be: the entry, which stale-if-error must not serve any
// more, and the share's copy, which would come back on the next miss.
// Copies peers fetched before are refused (outdates).
func (p *Proxy) notCacheable(f *originFill, now time.Time) {
	p.cache.remove(f.key)
	p.uncached.add(f.key, uncachedMark{mark: f.mark, path: f.reqPath}, now)
	if cs := f.svc.CacheShare; cs != nil && f.svc.Cache.ShareOn() {
		if m, err := readShareMeta(cs.Path, f.key); err == nil && m.ServiceID == f.svc.ServiceID && !m.StoredAt.After(now) {
			removeShared(cs.Path, m)
			p.share.forget(f.svc.ServiceID, f.key)
		}
	}
}

// objectLimit is the largest body svc may have in the cache.
func (p *Proxy) objectLimit(svc *apiv1.NodeService) int64 {
	return min(svc.Cache.MaxObjectBytes, p.cache.limit()/2)
}

// noteSize remembers or forgets key as too large, from an answer to r that
// was not stored.
func (p *Proxy) noteSize(svc *apiv1.NodeService, key, reqPath string, r *http.Request, resp *http.Response) {
	size := int64(-1)
	switch resp.StatusCode {
	case http.StatusOK:
		size = resp.ContentLength
	case http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		cr := resp.Header.Get("Content-Range")
		if n, err := strconv.ParseInt(cr[strings.LastIndexByte(cr, '/')+1:], 10, 64); err == nil {
			size = n
		}
	}
	limit := p.objectLimit(svc)
	switch {
	case size > limit:
		p.uncached.add(key, uncachedMark{large: true, limit: limit, mark: svc.PurgeSeq, path: reqPath}, p.now())
	case size >= 0 && r.Method == http.MethodGet:
		p.uncached.mu.Lock()
		if p.uncached.m[key].large {
			delete(p.uncached.m, key)
		}
		p.uncached.mu.Unlock()
	}
}

// skipFill reports whether r for key should go straight to the origin.
func (p *Proxy) skipFill(svc *apiv1.NodeService, key string, r *http.Request) bool {
	p.uncached.mu.Lock()
	m, ok := p.uncached.m[key]
	p.uncached.mu.Unlock()
	if !ok || !p.now().Before(m.until) || purged(svc, &cacheMeta{Mark: m.mark, Path: m.path}) {
		return false
	}
	if m.large {
		return m.limit == p.objectLimit(svc)
	}
	return r.Header.Get("Range") != ""
}

// notModified evaluates r's If-None-Match or If-Modified-Since against the
// headers of a full answer.
func notModified(r *http.Request, h http.Header) bool {
	if inm := r.Header.Values("If-None-Match"); len(inm) > 0 {
		etag := strings.TrimPrefix(h.Get("Etag"), "W/")
		for _, t := range strings.Split(strings.Join(inm, ","), ",") {
			if t = strings.TrimSpace(t); t == "*" || (etag != "" && strings.TrimPrefix(t, "W/") == etag) {
				return true
			}
		}
		return false
	}
	since, err := http.ParseTime(r.Header.Get("If-Modified-Since"))
	if err != nil {
		return false
	}
	mod, err := http.ParseTime(h.Get("Last-Modified"))
	return err == nil && !mod.After(since)
}
