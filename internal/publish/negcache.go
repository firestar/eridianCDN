package publish

import (
	"bytes"
	"container/list"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Negative caching (package C, contract section 8): "not found" answers and
// permanent redirects of the origin, kept for a short time in memory only.
// Requests for junk paths push out other negative entries of the same
// service; they touch neither the disk nor the cached objects.

const negativeCacheBuilt = true

// Limits. Sizes count body, headers, path and a flat overhead.
const (
	negMaxEntries        = 8192 // per edge
	negMaxBytes          = 16 << 20
	negMaxServiceEntries = 1024
	negMaxServiceBytes   = 4 << 20
	negMaxBody           = 64 << 10
	negMaxEntryBytes     = 96 << 10
	negOverhead          = 512
)

// negKey is the key of a negative entry: the cache key with the request's
// host and scheme, which the origin sees. The zero key means off.
type negKey struct{ key, host, scheme string }

// negEntry is a kept answer. Nothing in it changes once it is stored.
type negEntry struct {
	key     negKey
	service string
	path    string // request path and purge sequence, for purged
	mark    uint64
	status  int
	object  bool // from object storage: the edge writes the answer itself
	header  http.Header
	body    []byte
	stored  time.Time
	ttl     time.Duration
	size    int64
	elem    *list.Element
}

// negativeCache holds the entries of an edge. Each service has its own
// order of use, so that a flood evicts only what belongs to its service.
type negativeCache struct {
	mu       sync.Mutex
	byKey    map[string][]*negEntry // by cache key: one per host and scheme
	services map[string]*negService
	entries  int
	bytes    int64
}

type negService struct {
	used  list.List // of *negEntry, last used first
	bytes int64
}

func (c *negativeCache) find(key negKey) *negEntry {
	for _, e := range c.byKey[key.key] {
		if e.key == key {
			return e
		}
	}
	return nil
}

func (c *negativeCache) remove(e *negEntry) {
	if l := slices.DeleteFunc(c.byKey[e.key.key], func(x *negEntry) bool { return x == e }); len(l) > 0 {
		c.byKey[e.key.key] = l
	} else {
		delete(c.byKey, e.key.key)
	}
	s := c.services[e.service]
	s.used.Remove(e.elem)
	s.bytes -= e.size
	if s.used.Len() == 0 {
		delete(c.services, e.service)
	}
	c.entries--
	c.bytes -= e.size
}

func (c *negativeCache) removeOldest(s *negService) { c.remove(s.used.Back().Value.(*negEntry)) }

// largest is the service with the largest share of the edge's limits.
func (c *negativeCache) largest() *negService {
	var (
		out  *negService
		most int64
	)
	for _, s := range c.services {
		if n := max(int64(s.used.Len())*(negMaxBytes/negMaxEntries), s.bytes); out == nil || n > most {
			out, most = s, n
		}
	}
	return out
}

func (c *negativeCache) put(e *negEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.find(e.key); old != nil {
		c.remove(old)
	}
	for s := c.services[e.service]; s != nil && s.used.Len() > 0 && (s.used.Len() >= negMaxServiceEntries || s.bytes+e.size > negMaxServiceBytes); {
		c.removeOldest(s)
	}
	for c.entries > 0 && (c.entries >= negMaxEntries || c.bytes+e.size > negMaxBytes) {
		c.removeOldest(c.largest())
	}
	if c.byKey == nil {
		c.byKey, c.services = map[string][]*negEntry{}, map[string]*negService{}
	}
	s := c.services[e.service]
	if s == nil {
		s = &negService{}
		c.services[e.service] = s
	}
	e.elem = s.used.PushFront(e)
	s.bytes += e.size
	c.byKey[e.key.key] = append(c.byKey[e.key.key], e)
	c.entries++
	c.bytes += e.size
}

// get returns key's entry when valid says so and forgets it otherwise.
func (c *negativeCache) get(key negKey, valid func(*negEntry) bool) (negEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.find(key)
	if e == nil {
		return negEntry{}, false
	}
	if !valid(e) {
		c.remove(e)
		return negEntry{}, false
	}
	c.services[e.service].used.MoveToFront(e.elem)
	return *e, true
}

func (c *negativeCache) drop(cacheKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range slices.Clone(c.byKey[cacheKey]) {
		c.remove(e)
	}
}

// sweep forgets every entry that valid refuses.
func (c *negativeCache) sweep(valid func(*negEntry) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.byKey {
		for _, e := range slices.Clone(l) {
			if !valid(e) {
				c.remove(e)
			}
		}
	}
}

// negKeyFor is r's negative key, or the zero key without cache.negative.
func (p *Proxy) negKeyFor(svc *apiv1.NodeService, key string, r *http.Request) negKey {
	if svc.Cache == nil || svc.Cache.Negative == nil {
		return negKey{}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return negKey{key: key, host: requestHost(r.Host), scheme: scheme}
}

// negativeSeconds is how long svc keeps answers with status (0: not).
// Temporary redirects are not kept, nor is 403, which may be a credential
// fault that is repaired in a moment.
func negativeSeconds(svc *apiv1.NodeService, status int) int {
	if svc.Cache == nil || svc.Cache.Negative == nil {
		return 0
	}
	switch status {
	case http.StatusNotFound, http.StatusGone:
		return svc.Cache.Negative.NotFoundTTLSeconds
	case http.StatusMovedPermanently, http.StatusPermanentRedirect:
		return svc.Cache.Negative.RedirectTTLSeconds
	}
	return 0
}

// negativeValid reports whether e may be served for svc at now. A setting
// that was lowered since e was stored applies to it, too.
func negativeValid(e *negEntry, svc *apiv1.NodeService, now time.Time) bool {
	ttl := min(e.ttl, secs(negativeSeconds(svc, e.status)))
	return now.Before(e.stored.Add(ttl)) && !purged(svc, &cacheMeta{Mark: e.mark, Path: e.path})
}

// negativeGet returns the entry of key unless it expired or was purged.
func (p *Proxy) negativeGet(key negKey, svc *apiv1.NodeService) (negEntry, bool) {
	now := p.now()
	return p.negative.get(key, func(e *negEntry) bool { return negativeValid(e, svc, now) })
}

// negativePut keeps resp, an answer of ep other than 200, when the settings
// and the answer allow it. It may read resp.Body and must leave a body with
// the same bytes. It runs before requests waiting for the same fetch go on.
func (p *Proxy) negativePut(key negKey, svc *apiv1.NodeService, reqPath string, ep apiv1.OriginEndpoint, resp *http.Response) bool {
	n := negativeSeconds(svc, resp.StatusCode)
	object := ep.Kind == apiv1.EndpointObject
	if n <= 0 || object && resp.StatusCode != http.StatusNotFound {
		return false // clients get a 502 for other answers of object storage
	}
	site := isSite(svc)
	if site && !siteVaryOK(svc.Cache, resp.Header) {
		return false // contract v51 4.4: Vary: Cookie and the like are not kept
	}
	// The rules for a 200, with the setting as both default and maximum: a
	// shorter origin lifetime wins, a longer one does not.
	now := p.now()
	ttl, ok := freshness(&apiv1.CachePolicy{DefaultTTLSeconds: n, MaxTTLSeconds: n, KeyHeaders: svc.Cache.KeyHeaders}, resp.Header, now)
	if !ok || ttl <= 0 {
		return false
	}
	// svc is the service as the fetch began, so a purge that arrived
	// meanwhile has a later sequence and covers the entry.
	e := &negEntry{key: key, service: svc.ServiceID, path: reqPath, mark: svc.PurgeSeq, status: resp.StatusCode, object: object,
		stored: now, ttl: ttl, size: int64(negOverhead + len(reqPath) + len(key.key) + len(key.host))}
	if !object {
		if site {
			e.header = siteStoredHeaders(resp.Header)
		} else {
			e.header = pick(resp.Header, negativeHeaders())
			mergeSecurity(e.header, resp.Header)
		}
		for k, vs := range e.header {
			for _, v := range vs {
				e.size += int64(len(k) + len(v))
			}
		}
		if resp.ContentLength > negMaxBody || e.size > negMaxEntryBytes {
			return false
		}
		if e.body, ok = p.readSmall(ep, resp); !ok {
			return false
		}
		e.size += int64(len(e.body))
	}
	if e.size > negMaxEntryBytes {
		return false
	}
	p.negative.put(e)
	return true
}

// negativeHeaders are the headers kept: those relayed from an upstream,
// without the ones that describe one transfer.
func negativeHeaders() []string {
	return slices.DeleteFunc(append(slices.Clone(relayedHeaders), "Location"), func(n string) bool {
		return n == "Content-Length" || n == "Content-Range" || n == "Accept-Ranges"
	})
}

// readSmall reads resp's body when it has at most negMaxBody bytes. In any
// case resp.Body afterwards gives what the origin sent, a read error
// included.
func (p *Proxy) readSmall(ep apiv1.OriginEndpoint, resp *http.Response) ([]byte, bool) {
	ob, _ := resp.Body.(*originBody)
	if ob != nil {
		// Other requests may be waiting for this one, as in a fill.
		ob.idle = max(secs(ep.TimeoutSeconds), p.minBodyIdle)
	}
	rest := resp.Body
	b, err := io.ReadAll(io.LimitReader(rest, negMaxBody+1))
	if err == nil && len(b) <= negMaxBody {
		rest.Close()
		resp.Body = io.NopCloser(bytes.NewReader(b))
		return b, true
	}
	if ob != nil {
		ob.idle = p.relayIdle
	}
	var tail io.Reader = rest
	if err != nil {
		tail = failedReader{err}
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(b), tail), rest}
	return nil, false
}

type failedReader struct{ err error }

func (r failedReader) Read([]byte) (int, error) { return 0, r.err }

// negativeDrop forgets the entries of cache key after a 200 was stored.
func (p *Proxy) negativeDrop(cacheKey string) { p.negative.drop(cacheKey) }

// sweepNegative forgets entries that expired or were purged and those of
// services that are gone or no longer keep them.
func (p *Proxy) sweepNegative(svcs map[string]*apiv1.NodeService) {
	now := p.now()
	p.negative.sweep(func(e *negEntry) bool {
		svc := svcs[e.service]
		return svc != nil && negativeValid(e, svc, now)
	})
}

// serveNegative answers r from the negative cache. Proxy.serve calls it when
// there is no normal entry, and again after another request's fetch.
func (p *Proxy) serveNegative(w http.ResponseWriter, r *http.Request, st *reqState, key negKey) bool {
	if key == (negKey{}) {
		return false
	}
	e, ok := p.negativeGet(key, &st.rt.svc)
	if !ok {
		return false
	}
	h := w.Header()
	for k, vs := range st.edge.originHeaders(st, e.header, negativeHeaders()) {
		h[k] = vs
	}
	h.Set("Age", strconv.Itoa(int(max(p.now().Sub(e.stored), 0)/time.Second)))
	h.Set("X-Cache", "HIT")
	p.countCache("HIT")
	if e.object {
		notFound(w) // as relay does
		return true
	}
	st.relayed = true // the origin's answer, as in relay
	h.Set("X-Content-Type-Options", "nosniff")
	resp := &http.Response{StatusCode: e.status, Header: e.header.Clone(), Body: io.NopCloser(bytes.NewReader(e.body)), ContentLength: int64(len(e.body))}
	defer func() { resp.Body.Close() }()
	if st.edge.relayDecoded(w, r, st, resp) {
		return true
	}
	h.Set("Content-Length", strconv.Itoa(len(e.body)))
	w.WriteHeader(e.status)
	if r.Method != http.MethodHead {
		w.Write(e.body)
	}
	return true
}

func previewNegativeCache(in *previewInput) ([]apiv1.ValidationProblem, error) { return nil, nil }
