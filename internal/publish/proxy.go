package publish

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
)

// DefaultCacheMaxBytes bounds the proxy cache when Proxy.MaxBytes is 0.
const DefaultCacheMaxBytes = 10 << 30

// fillTimeout bounds one origin download into the cache (it continues
// when the requesting client goes away, for the clients waiting on it).
const fillTimeout = 10 * time.Minute

// defaultBodyIdle is the least time a fill waits for the next byte of a
// body before it gives the endpoint up (longer with a longer endpoint
// timeout_seconds).
const defaultBodyIdle = 10 * time.Second

// defaultRelayIdle is how long an uncached stream waits for the next byte
// from the origin. Time spent waiting for a slow client does not count.
const defaultRelayIdle = 10 * time.Minute

// Proxy serves proxy-origin services for an Edge (card 26): it fetches
// from the service's endpoints in health order, caches GET answers on
// local disk per the service's cache policy, revalidates expired entries,
// serves stale entries within the policy's windows and applies purges.
// Edge gates (approval, delivery, maintenance, policy TTL, suspension)
// run before the proxy is reached.
type Proxy struct {
	// Dir holds the cache (<data_dir>/edge/cache).
	Dir string
	// MaxBytes bounds the cache (0: DefaultCacheMaxBytes).
	MaxBytes int64
	// Allow lists non-public networks origins may resolve to.
	Allow []netip.Prefix
	// Credentials maps credential_ref names to key files.
	Credentials map[string]string
	// Snapshots feeds Run (active health checks, purge sweeps).
	Snapshots Snapshots
	// Sync, when set, pushes fresh fills of services with cache sync to
	// their peer edges and counts in CacheCounters (v42; nil: off).
	Sync *CacheSync
	Now  func() time.Time
	Log  *slog.Logger

	once    sync.Once
	initErr error
	cache   *diskCache
	// client is replaced when the allowed origin networks change (card ST3).
	client atomic.Pointer[http.Client]
	health healthBook
	creds  *credStore

	minBodyIdle time.Duration // set by init unless a test did (defaultBodyIdle)
	relayIdle   time.Duration // likewise (defaultRelayIdle)
	// siteBodyIdle bounds the wait for a site's next request body byte
	// (0: apiv1.SiteBodyIdleTimeout; tests set it).
	siteBodyIdle time.Duration

	fmu     sync.Mutex
	flights map[string]*flight
	bg      sync.WaitGroup
	// uncached are objects recently found too large or not cacheable.
	uncached uncachedBook
	// negative keeps "not found" answers and redirects, in memory (v47).
	negative negativeCache

	// answers by X-Cache state (card 35)
	hits, misses, stale, revalidated, bypass atomic.Uint64
	// peerHits are HITs from entries a peer filled (v42).
	peerHits atomic.Uint64
	// share writes fills to and loads misses from cache shares (v43).
	share shareCache
	// variants are the compressed bodies (v47, variants.go).
	variants variantStore
}

type flight struct {
	done chan struct{}
	// mark and path decide which purges the fill began before.
	mark   uint64
	path   string
	stored bool
	status string
	err    error
}

func (p *Proxy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Proxy) log() *slog.Logger {
	if p.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Log
}

func (p *Proxy) init() error {
	p.once.Do(func() {
		if p.MaxBytes <= 0 {
			p.MaxBytes = DefaultCacheMaxBytes
		}
		if p.minBodyIdle <= 0 {
			p.minBodyIdle = defaultBodyIdle
		}
		if p.relayIdle <= 0 {
			p.relayIdle = defaultRelayIdle
		}
		p.cache, p.initErr = openCache(p.Dir, p.MaxBytes, p.now())
		p.client.Store(newOriginClient(p.Allow))
		p.creds = &credStore{files: p.Credentials}
		p.flights = map[string]*flight{}
		p.share.p = p
	})
	return p.initErr
}

// ---- keys, freshness, purges ----

// originGen digests what decides a cached answer's content besides the
// request: endpoints, index document and key policy.
func originGen(svc *apiv1.NodeService) string {
	var key struct {
		E []apiv1.OriginEndpoint `json:"e"`
		I string                 `json:"i"`
		Q apiv1.CacheQuery       `json:"q"`
		P []string               `json:"p"`
		H []string               `json:"h"`
	}
	key.E, key.I = svc.Endpoints, svc.IndexDocument
	if c := svc.Cache; c != nil {
		key.Q, key.P, key.H = c.Query, c.QueryParams, c.KeyHeaders
	}
	b, _ := json.Marshal(key)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// keyQuery is the query part of the cache key, also forwarded to the
// origin so both agree.
func keyQuery(c *apiv1.CachePolicy, raw string) string {
	if c.Query == apiv1.CacheQueryIgnore || raw == "" {
		return ""
	}
	vals, _ := url.ParseQuery(raw)
	if c.Query == apiv1.CacheQueryAllowlist {
		for k := range vals {
			if !slices.Contains(c.QueryParams, k) {
				delete(vals, k)
			}
		}
	}
	return vals.Encode()
}

// cacheKey: service ID first, so no two services (or customers) share an
// entry.
func cacheKey(svc *apiv1.NodeService, objPath, query string, h http.Header) string {
	return cacheKeyAt(svc, objPath, query, h, "", "")
}

// cacheKeyAt is cacheKey with what a site adds (siteKeyParts); scheme ""
// is files mode, whose keys are as they always were.
func cacheKeyAt(svc *apiv1.NodeService, objPath, query string, h http.Header, scheme, host string) string {
	d := sha256.New()
	for _, s := range []string{"eridian.cache/v1", svc.ServiceID, originGen(svc), objPath, query} {
		d.Write([]byte(s))
		d.Write([]byte{0})
	}
	if svc.Cache != nil {
		for _, k := range svc.Cache.KeyHeaders {
			d.Write([]byte(k + "\x00" + strings.Join(h.Values(k), ",") + "\x00"))
		}
	}
	if scheme != "" {
		d.Write([]byte("site\x00" + scheme + "\x00" + host + "\x00"))
	}
	return hex.EncodeToString(d.Sum(nil))
}

// purged reports whether m is invalid under svc's purges: stored before the
// floor, matched by a later purge, or marked above the current sequence
// (controller state went back, e.g. a restore).
func purged(svc *apiv1.NodeService, m *cacheMeta) bool {
	if m.Mark < svc.PurgeFloor || m.Mark > svc.PurgeSeq {
		return true
	}
	var forms []string
	for i := range svc.Purges {
		if svc.Purges[i].Seq <= m.Mark {
			continue
		}
		if forms == nil {
			forms = purgeForms(svc, m.Path)
		}
		if purgeMatches(&svc.Purges[i], forms) {
			return true
		}
	}
	return false
}

type cacheControl map[string]string

func parseCacheControl(vs []string) cacheControl {
	cc := cacheControl{}
	for _, v := range vs {
		for _, part := range strings.Split(v, ",") {
			k, val, _ := strings.Cut(strings.TrimSpace(part), "=")
			if k = strings.ToLower(strings.TrimSpace(k)); k != "" {
				cc[k] = strings.Trim(strings.TrimSpace(val), `"`)
			}
		}
	}
	return cc
}

func (cc cacheControl) seconds(k string) (int, bool) {
	v, ok := cc[k]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, true
	}
	return n, true
}

// freshness decides whether a 200 answer may be stored and for how long.
func freshness(pol *apiv1.CachePolicy, h http.Header, now time.Time) (time.Duration, bool) {
	cc := parseCacheControl(h.Values("Cache-Control"))
	if _, ok := cc["no-store"]; ok {
		return 0, false
	}
	if _, ok := cc["private"]; ok {
		return 0, false
	}
	if len(h.Values("Set-Cookie")) > 0 {
		return 0, false
	}
	for _, v := range h.Values("Vary") {
		for _, name := range strings.Split(v, ",") {
			name = http.CanonicalHeaderKey(strings.TrimSpace(name))
			if varyIgnored(name) {
				continue
			}
			if name == "*" || !slices.Contains(pol.KeyHeaders, name) {
				return 0, false
			}
		}
	}
	ttl, explicit := time.Duration(pol.DefaultTTLSeconds)*time.Second, false
	if !pol.OverrideOrigin {
		if n, ok := cc.seconds("s-maxage"); ok {
			ttl, explicit = time.Duration(n)*time.Second, true
		} else if n, ok := cc.seconds("max-age"); ok {
			ttl, explicit = time.Duration(n)*time.Second, true
		} else if exp := h.Get("Expires"); exp != "" {
			explicit = true
			ttl = 0
			if t, err := http.ParseTime(exp); err == nil {
				base := now
				if d, err := http.ParseTime(h.Get("Date")); err == nil {
					base = d
				}
				ttl = max(t.Sub(base), 0)
			}
		}
	}
	if !explicit && pol.DefaultTTLSeconds == 0 {
		return 0, false
	}
	if _, ok := cc["no-cache"]; ok {
		ttl = 0
	}
	ttl = min(ttl, time.Duration(pol.MaxTTLSeconds)*time.Second)
	if ttl <= 0 && h.Get("ETag") == "" && h.Get("Last-Modified") == "" {
		return 0, false // nothing to revalidate with
	}
	return ttl, true
}

// storedHeaders are kept with a cached body and sent with it.
var storedHeaders = []string{"Content-Type", "Content-Encoding", "Content-Language", "Content-Disposition",
	"Cache-Control", "Expires", "Etag", "Last-Modified", "Vary", "Access-Control-Allow-Origin",
	"Access-Control-Expose-Headers", "Timing-Allow-Origin", "X-Robots-Tag"}

// relayedHeaders are copied from uncached origin answers.
var relayedHeaders = append(slices.Clone(storedHeaders), "Content-Length", "Content-Range", "Accept-Ranges", "Retry-After")

func pick(h http.Header, names []string) http.Header {
	out := http.Header{}
	for _, n := range names {
		if vs := h.Values(n); len(vs) > 0 {
			out[http.CanonicalHeaderKey(n)] = slices.Clone(vs)
		}
	}
	return out
}

// ---- origin requests ----

var errNoObject = errors.New("no object key for this path")

// outHeaders are the client headers forwarded to origins: key headers,
// and range/conditional headers for uncached passthrough. Credentials
// (Authorization, Cookie) are never forwarded.
func outHeaders(r *http.Request, svc *apiv1.NodeService, passthrough bool) http.Header {
	if isSite(svc) {
		mode := siteFill
		if passthrough {
			mode = siteCachedPass
		}
		return siteOutHeaders(r, svc, mode)
	}
	h := http.Header{}
	if svc.Cache != nil {
		for _, k := range svc.Cache.KeyHeaders {
			if vs := r.Header.Values(k); len(vs) > 0 {
				h[k] = slices.Clone(vs)
			}
		}
	}
	if passthrough {
		for _, k := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since"} {
			if vs := r.Header.Values(k); len(vs) > 0 {
				h[k] = slices.Clone(vs)
			}
		}
		if ae := passthroughEncoding(r, svc); ae != "" {
			h.Set("Accept-Encoding", ae)
		}
	}
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		h.Set("X-Forwarded-For", ip)
	}
	h.Set("X-Forwarded-Host", requestHost(r.Host))
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	h.Set("X-Forwarded-Proto", proto)
	return h
}

func (p *Proxy) originRequest(ctx context.Context, ep apiv1.OriginEndpoint, method, objPath, query string, hdr http.Header) (*http.Request, error) {
	base, err := url.Parse(ep.URL)
	if err != nil {
		return nil, err
	}
	u := &url.URL{Scheme: base.Scheme, Host: base.Host}
	switch ep.Kind {
	case apiv1.EndpointObject:
		// Never a bucket-level request (listing) and never a query
		// (subresources such as ?acl stay unreachable).
		objPath = unmarked(objPath)
		if objPath == "" || strings.HasSuffix(objPath, "/") {
			return nil, errNoObject
		}
		key := objPath
		if ep.KeyPrefix != "" {
			key = ep.KeyPrefix + "/" + objPath
		}
		setEncodedPath(u, "/"+ep.Bucket+"/"+key)
	default:
		setEncodedPath(u, strings.TrimSuffix(base.Path, "/")+"/"+objPath)
		u.RawQuery = query
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://placeholder/", nil)
	if err != nil {
		return nil, err
	}
	req.URL, req.Host = u, u.Host
	_, site := hdr[siteMarker]
	for k, vs := range hdr {
		if k == siteMarker || ep.Kind == apiv1.EndpointObject && strings.HasPrefix(k, "X-Forwarded-") {
			continue
		}
		req.Header[k] = slices.Clone(vs)
	}
	if !site || req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Eridian-Edge/1") // a site's visitors keep theirs
	}
	switch ep.Kind {
	case apiv1.EndpointUpstream:
		if ep.HostHeader != "" {
			req.Host = ep.HostHeader
		} else if h := hdr.Get("X-Forwarded-Host"); ep.HostFromClient && h != "" {
			// Site mode (contract v51 3.2): the client's host as the edge
			// accepted it. TLS still verifies the URL host.
			req.Host = h
		}
	case apiv1.EndpointObject:
		if ep.CredentialRef != "" {
			cred, err := p.creds.get(ep.CredentialRef)
			if err != nil {
				return nil, err
			}
			signV4(req, cred, ep.Region, "s3", p.now(), emptySHA256)
		}
	}
	return req, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

var (
	errTimeout = errors.New("origin timed out")
	errStalled = fmt.Errorf("%w: no data", errTimeout)
)

// withoutURL is err without the request's URL, whose path and query are the
// visitor's: the error goes into logs and health reports.
func withoutURL(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	// The client quotes a Location it cannot read, which may repeat the
	// request.
	if strings.Contains(ue.Err.Error(), "Location header") {
		return errors.New("the origin sent an invalid Location header")
	}
	return withoutURL(ue.Err)
}

// try sends one request to ep; timeout covers connect to response headers.
func (p *Proxy) try(ctx context.Context, ep apiv1.OriginEndpoint, timeout time.Duration, method, objPath, query string, hdr http.Header) (*http.Response, error) {
	tctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(timeout, cancel)
	req, err := p.originRequest(tctx, ep, method, objPath, query, hdr)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, withoutURL(err)
	}
	resp, err := p.client.Load().Do(req)
	if !timer.Stop() && ctx.Err() == nil {
		if resp != nil {
			resp.Body.Close()
		}
		cancel()
		return nil, errTimeout
	}
	if err != nil {
		cancel()
		return nil, withoutURL(err)
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// originError reports that no endpoint answered usably.
type originError struct{ last error }

func (e *originError) Error() string { return "no origin endpoint answered: " + e.last.Error() }
func (e *originError) Unwrap() error { return e.last }

// fetch tries eps (svc's endpoints in health order) in turn. Connection
// errors, timeouts and 5xx answers fail over to the next one. It returns
// the answer and the endpoints from the answering one on; reading the body
// to its end, or failing to, settles that endpoint's health (originBody).
func (p *Proxy) fetch(ctx context.Context, svc *apiv1.NodeService, eps []apiv1.OriginEndpoint, method, objPath, query string, hdr http.Header) (*http.Response, []apiv1.OriginEndpoint, error) {
	var last error = errors.New("no endpoints")
	for i, ep := range eps {
		resp, err := p.try(ctx, ep, time.Duration(ep.TimeoutSeconds)*time.Second, method, objPath, query, hdr)
		if errors.Is(err, errNoObject) {
			return nil, nil, err
		}
		if err == nil && resp.StatusCode < 500 {
			if method == http.MethodHead || resp.StatusCode == http.StatusNotModified || resp.ContentLength == 0 {
				p.health.record(svc, ep, checkNoBody, "", p.now())
			} else {
				cancel := resp.Body.(*cancelBody).cancel
				resp.Body = &originBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, idle: p.relayIdle, settle: func(err error) { p.bodyDone(svc, ep, err) }}
			}
			return resp, eps[i:], nil
		}
		if ctx.Err() != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return nil, nil, ctx.Err()
		}
		if err == nil {
			err = fmt.Errorf("status %d", resp.StatusCode)
			resp.Body.Close()
		}
		p.health.record(svc, ep, checkFailed, err.Error(), p.now())
		p.log().Warn("origin endpoint failed", "service", svc.ServiceID, "endpoint", ep.Name, "err", err)
		last = err
	}
	return nil, nil, &originError{last: last}
}

// bodyDone records how the body of an answer of ep ended.
func (p *Proxy) bodyDone(svc *apiv1.NodeService, ep apiv1.OriginEndpoint, err error) {
	if err == nil {
		p.health.record(svc, ep, checkOK, "", p.now())
		return
	}
	p.health.record(svc, ep, checkBodyFailed, "body: "+err.Error(), p.now())
	p.log().Warn("origin endpoint broke off a body", "service", svc.ServiceID, "endpoint", ep.Name, "err", err)
}

// originBody reports once how reading an answer ended: nil at the end of
// the body, the error when the origin broke off. It reports nothing when
// the request itself was given up (ctx, the client left) or the body is
// closed before its end.
type originBody struct {
	io.ReadCloser
	ctx     context.Context
	settle  func(error)
	settled bool
	// idle gives the origin up when one read waits that long for a byte
	// (errStalled).
	idle    time.Duration
	cancel  context.CancelFunc
	stalled atomic.Bool
}

func (b *originBody) Read(buf []byte) (int, error) {
	defer time.AfterFunc(b.idle, func() { b.stalled.Store(true); b.cancel() }).Stop()
	n, err := b.ReadCloser.Read(buf)
	if err == nil || b.settled {
		return n, err
	}
	if err != io.EOF && b.stalled.Load() {
		err = errStalled
	}
	b.settled = true
	if err == io.EOF {
		b.settle(nil)
	} else if b.ctx.Err() == nil {
		b.settle(err)
	}
	return n, err
}

// drainMax bounds what is read of a body nobody wants: its end settles the
// endpoint's health and lets the connection be reused.
const drainMax = 64 << 10

func drain(body io.ReadCloser) error {
	_, err := io.Copy(io.Discard, io.LimitReader(body, drainMax))
	body.Close()
	return err
}

// ---- serving ----

func secs(n int) time.Duration { return time.Duration(n) * time.Second }

// originContext bounds origin requests made for r. HTTP/1.1 servers end
// r.Context() when the client closes its sending side, which a client may
// do and keep reading, so there it says nothing: a client that is gone
// shows when writing to it fails. An HTTP/2 or HTTP/3 request's context
// ends only when its stream was reset or the connection lost.
func originContext(r *http.Request) context.Context {
	if r.ProtoMajor < 2 {
		return context.WithoutCancel(r.Context())
	}
	return r.Context()
}

// serve answers r for the proxy service of st; rel is the request path
// below the service prefix.
func (p *Proxy) serve(w http.ResponseWriter, r *http.Request, st *reqState, rel string) {
	svc := &st.rt.svc
	if err := p.init(); err != nil {
		p.log().Error("proxy cache unavailable", "dir", p.Dir, "err", err)
		unavailable(w, "proxy origins are not available on this edge")
		return
	}
	if apiv1.ValidateProxyPath(strings.TrimSuffix(rel, "/")) != nil {
		notFound(w)
		return
	}
	if slices.ContainsFunc(svc.Endpoints, func(e apiv1.OriginEndpoint) bool { return e.Kind == apiv1.EndpointUpstream }) {
		rel = objectPath(r.URL, rel) // object keys have no encoded slash
	}
	reqPath := svc.PathPrefix + rel
	objPath := rel
	if (rel == "" || strings.HasSuffix(rel, "/")) && svc.IndexDocument != "" {
		objPath = rel + svc.IndexDocument
	}
	if isSite(svc) && (svc.Cache == nil || !siteCacheable(r, st)) {
		// Site mode (contract v51 4.1): a pass-through request.
		p.servePass(w, r, st, objPath, st.query)
		return
	}
	if svc.Cache == nil || st.bypassCache() {
		p.passthrough(w, r, st, objPath, st.query, "")
		return
	}
	q := keyQuery(svc.Cache, st.query)
	if !slices.ContainsFunc(svc.Endpoints, func(e apiv1.OriginEndpoint) bool { return e.Kind == apiv1.EndpointUpstream }) {
		// Object storage never sees the query: it must not split the cache.
		q = ""
	}
	scheme, khost := siteKeyParts(svc, r)
	key := cacheKeyAt(svc, objPath, q, r.Header, scheme, khost)
	// Fills for requests with credentials are never synced to peers (v42).
	shared := r.Header.Get("Authorization") == ""
	now := p.now()
	m, have := p.cache.get(key, now)
	if have && purged(svc, &m) {
		p.cache.remove(key)
		have = false
	}
	if have {
		if now.Before(m.FreshTill) {
			if p.serveCached(w, r, st, key, "HIT") {
				return
			}
			have = false
		} else if swr := secs(svc.Cache.StaleWhileRevalidateSeconds); swr > 0 && now.Before(m.FreshTill.Add(swr)) {
			p.revalidateAsync(svc, fillRequest{key: key, reqPath: reqPath, objPath: objPath, q: q, hdr: outHeaders(r, svc, false), shared: shared,
				rule: st.rule, neg: p.negKeyFor(svc, key, r), scheme: scheme, host: khost})
			if p.serveCached(w, r, st, key, "STALE") {
				return
			}
			have = false
		}
	}
	neg := p.negKeyFor(svc, key, r)
	if !have && p.serveNegative(w, r, st, neg) {
		return
	}
	if !have && (r.Method == http.MethodHead || p.skipFill(svc, key, r)) {
		p.passthrough(w, r, st, objPath, q, key)
		return
	}
	res := p.fill(originContext(r), svc, fillRequest{key: key, reqPath: reqPath, objPath: objPath, q: q, hdr: outHeaders(r, svc, false), shared: shared,
		rule: st.rule, neg: neg, scheme: scheme, host: khost})
	switch {
	case res.stored:
		if !p.serveCached(w, r, st, key, res.status) {
			p.passthrough(w, r, st, objPath, q, key)
		}
	case res.resp != nil:
		if whole := res.resp.StatusCode == http.StatusOK; whole && notModified(r, res.resp.Header) {
			varyDecoded(r, res.resp.Header) // while the encoding is known
			res.resp.Body.Close()
			res.resp.StatusCode, res.resp.Body = http.StatusNotModified, http.NoBody
			for _, k := range []string{"Content-Type", "Content-Length", "Content-Encoding"} {
				res.resp.Header.Del(k)
			}
		} else if whole && r.Method == http.MethodGet && r.Header.Get("Range") != "" {
			// The whole object was asked for to cache it, which is not
			// possible: let the origin answer the range (and If-Range).
			res.resp.Body.Close()
			p.passthrough(w, r, st, objPath, q, key)
			return
		}
		p.relay(w, r, st, res.resp, res.ep)
	case res.follow:
		if !p.serveNegative(w, r, st, neg) {
			p.passthrough(w, r, st, objPath, q, key)
		}
	case errors.Is(res.err, errNoObject):
		notFound(w)
	default:
		if have && p.now().Before(m.FreshTill.Add(secs(svc.Cache.StaleIfErrorSeconds))) && p.serveCached(w, r, st, key, "STALE") {
			return
		}
		p.originFailed(w, res.err)
	}
}

func (p *Proxy) originFailed(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case errors.Is(err, errOriginForbidden):
		writeStatus(w, http.StatusBadGateway, apiv1.CodeUnavailable, "origin address is not allowed by this edge's origin restrictions")
	case errors.Is(err, errTimeout):
		w.Header().Set("Retry-After", RetryAfter)
		writeStatus(w, http.StatusGatewayTimeout, apiv1.CodeUnavailable, "origin timed out")
	default:
		w.Header().Set("Retry-After", RetryAfter)
		writeStatus(w, http.StatusBadGateway, apiv1.CodeUnavailable, "no origin endpoint answered")
	}
}

// serveCached serves entry key (ranges and conditional requests via
// http.ServeContent); false when the entry vanished meanwhile or a fill
// that began before a purge the service knows of replaced it.
func (p *Proxy) serveCached(w http.ResponseWriter, r *http.Request, st *reqState, key, status string) bool {
	svc := &st.rt.svc
	f, m, err := p.cache.open(key)
	if err != nil {
		return false
	}
	defer f.Close()
	if m.Mark <= svc.PurgeSeq && purged(svc, &m) {
		return false
	}
	h := w.Header()
	for k, vs := range st.edge.originHeaders(st, m.Header, storedHeaders) {
		h[k] = vs
	}
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/octet-stream")
	}
	h.Set("Age", strconv.Itoa(int(max(p.now().Sub(m.StoredAt), 0)/time.Second)))
	h.Set("X-Cache", status)
	p.countCache(status)
	h.Set("X-Content-Type-Options", "nosniff")
	if m.Synced {
		// Filled by a peer edge (v42 cache sync).
		h.Set(apiv1.HeaderCacheFill, "peer")
		if status == "HIT" {
			p.peerHits.Add(1)
		}
	}
	if m.FromShare {
		// Loaded from the service's cache share (v43).
		h.Set(apiv1.HeaderCacheFill, apiv1.CacheFillShare)
		if status == "HIT" {
			p.share.hits.Add(1)
		}
	}
	mod, _ := http.ParseTime(m.Header.Get("Last-Modified"))
	st.edge.writeEntity(w, r, st, &entity{file: f, mod: mod, size: m.Size, body: m.Body})
	return true
}

// relay copies an uncached origin answer to the client. Object-storage
// errors are not relayed verbatim: missing or forbidden keys are 404,
// other non-success answers 502. When the origin breaks off mid-body, the
// client's response is aborted (connection closed or stream reset) so it
// never looks complete.
func (p *Proxy) relay(w http.ResponseWriter, r *http.Request, st *reqState, resp *http.Response, ep apiv1.OriginEndpoint) {
	defer func() { resp.Body.Close() }() // relayDecoded may replace it
	if ep.Kind == apiv1.EndpointObject {
		switch resp.StatusCode {
		case http.StatusOK, http.StatusPartialContent, http.StatusNotModified, http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable:
		case http.StatusNotFound, http.StatusForbidden:
			drain(resp.Body)
			notFound(w)
			return
		default:
			p.log().Warn("object origin answered unexpectedly", "endpoint", ep.Name, "status", resp.StatusCode)
			p.originFailed(w, fmt.Errorf("status %d", resp.StatusCode))
			return
		}
	}
	h := w.Header()
	names := relayedHeaders
	if ep.Kind == apiv1.EndpointUpstream {
		names = append(slices.Clone(names), "Location")
	}
	for k, vs := range st.edge.originHeaders(st, resp.Header, names) {
		h[k] = vs
	}
	st.relayed = true
	h.Set("X-Cache", "BYPASS")
	p.bypass.Add(1)
	h.Set("X-Content-Type-Options", "nosniff")
	if st.edge.relayDecoded(w, r, st, resp) {
		return
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	body := &readErrors{Reader: resp.Body}
	if isSite(&st.rt.svc) {
		copyFlushed(w, body) // streamed answers arrive as they are sent
	} else {
		io.Copy(w, body)
	}
	if body.err != nil {
		if originContext(r).Err() == nil {
			p.log().Warn("origin broke off an uncached answer", "endpoint", ep.Name, "err", body.err)
		}
		panic(http.ErrAbortHandler) // deferred accounting runs; servers do not log it
	}
}

// readErrors remembers a read error other than io.EOF, which tells an
// origin that broke off from a client (or disk) that stopped taking data.
type readErrors struct {
	io.Reader
	err error
}

func (e *readErrors) Read(b []byte) (int, error) {
	n, err := e.Reader.Read(b)
	if err != nil && err != io.EOF {
		e.err = err
	}
	return n, err
}

// passthrough fetches and relays without the cache (range and conditional
// headers forwarded). key is the cache key the request would have, ""
// without a cache policy.
func (p *Proxy) passthrough(w http.ResponseWriter, r *http.Request, st *reqState, objPath, query, key string) {
	svc := &st.rt.svc
	method, ctx := r.Method, originContext(r)
	resp, eps, err := p.fetch(ctx, svc, p.health.order(svc, p.now()), method, objPath, query, outHeaders(r, svc, true))
	if err != nil {
		if errors.Is(err, errNoObject) {
			notFound(w)
			return
		}
		if ctx.Err() != nil {
			return
		}
		p.originFailed(w, err)
		return
	}
	if key != "" {
		p.noteSize(svc, key, svc.PathPrefix+objPath, r, resp)
	}
	p.relay(w, r, st, resp, eps[0])
}

// fillRequest is what a fill needs to know of the request that starts it.
type fillRequest struct {
	key, reqPath, objPath, q string
	hdr                      http.Header
	// shared: the request carried no credentials, so a fresh fill may be
	// synced to peers and written to the cache share.
	shared bool
	rule   *compiledRule // the path rule that matched (contract v47)
	neg    negKey        // the request's negative cache key; zero: off
	// scheme and host are a site's part of the key (siteKeyParts).
	scheme, host string
}

type fillResult struct {
	stored bool
	status string
	resp   *http.Response // uncacheable answer for the caller to relay
	ep     apiv1.OriginEndpoint
	follow bool // another request fetched; its answer was not cacheable
	err    error
}

// fill fetches key into the cache, once per key at a time: concurrent
// requests for the same key wait for the first. A request that knows of a
// purge covering the fill in progress starts a new one, which later
// requests join; the old fill ends for the clients already waiting.
func (p *Proxy) fill(ctx context.Context, svc *apiv1.NodeService, fr fillRequest) fillResult {
	key := fr.key
	p.fmu.Lock()
	if f, ok := p.flights[key]; ok && !purged(svc, &cacheMeta{Mark: f.mark, Path: f.path}) {
		p.fmu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			return fillResult{err: ctx.Err()}
		}
		switch {
		case f.stored:
			if f.status == "HIT" { // loaded from the cache share (v43)
				return fillResult{stored: true, status: f.status}
			}
			return fillResult{stored: true, status: "MISS"}
		case f.err != nil:
			return fillResult{err: f.err}
		}
		return fillResult{follow: true}
	}
	f := &flight{done: make(chan struct{}), mark: svc.PurgeSeq, path: fr.reqPath}
	p.flights[key] = f
	p.fmu.Unlock()
	defer func() {
		p.fmu.Lock()
		if p.flights[key] == f {
			delete(p.flights, key)
		}
		p.fmu.Unlock()
		close(f.done)
	}()
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	timeout := time.AfterFunc(fillTimeout, cancel)
	res := p.fetchAndStore(fctx, svc, fr)
	if res.resp != nil {
		// The caller relays and closes the body. It is this client's stream
		// now: it ends with the client (ctx, or a write that fails), not
		// with the fill timeout.
		timeout.Stop()
		context.AfterFunc(ctx, cancel)
		res.resp.Body = &cancelBody{ReadCloser: res.resp.Body, cancel: cancel}
	} else {
		timeout.Stop()
		cancel()
	}
	f.stored, f.err, f.status = res.stored, res.err, res.status
	return res
}

// fetchAndStore fetches fr from the origin into the cache. Without an entry
// it first tries the service's cache share (v43): a fresh copy is loaded
// without an origin request, a stale one is revalidated with its
// validators.
func (p *Proxy) fetchAndStore(ctx context.Context, svc *apiv1.NodeService, fr fillRequest) fillResult {
	key, hdr := fr.key, fr.hdr
	now := p.now()
	mark := svc.PurgeSeq
	keyHdr := pick(hdr, svc.Cache.KeyHeaders)
	m, have := p.cache.get(key, now)
	var sc *shareCopy
	if !have && svc.CacheShare != nil && !isSite(svc) { // a site never uses a share (v51 4.4)
		if c, fresh := p.share.lookup(svc, key, fr.objPath, fr.q, keyHdr, now); c != nil {
			if fresh {
				err := p.share.load(svc, c, c.meta.Header, c.meta.StoredAt, c.meta.ExpiresAt, c.meta.PurgeMark)
				if err == nil {
					return fillResult{stored: true, status: "HIT"}
				}
				p.log().Debug("cache share copy not loaded", "service", svc.ServiceID, "err", err)
			} else {
				sc = c
				if et := c.meta.Header.Get("ETag"); et != "" {
					hdr.Set("If-None-Match", et)
				}
				if lm := c.meta.Header.Get("Last-Modified"); lm != "" {
					hdr.Set("If-Modified-Since", lm)
				}
			}
		}
	}
	if have {
		if et := m.Header.Get("ETag"); et != "" {
			hdr.Set("If-None-Match", et)
		}
		if lm := m.Header.Get("Last-Modified"); lm != "" {
			hdr.Set("If-Modified-Since", lm)
		}
	}
	return p.download(ctx, originFill{fillRequest: fr, svc: svc, keyHdr: keyHdr, mark: mark, m: m, have: have, sc: sc}, p.health.order(svc, now))
}

// originFill is one fill's origin request and what is known before it.
type originFill struct {
	fillRequest
	svc    *apiv1.NodeService
	keyHdr http.Header
	mark   uint64
	m      cacheMeta // the expired entry, when have
	have   bool
	sc     *shareCopy // the expired share copy, or nil
}

// download asks eps for f and stores the answer. The body is complete
// before a client gets any of it, so when an endpoint breaks off the next
// one is asked.
func (p *Proxy) download(ctx context.Context, f originFill, eps []apiv1.OriginEndpoint) fillResult {
	svc, key, m, have, sc, mark := f.svc, f.key, f.m, f.have, f.sc, f.mark
	resp, eps, err := p.fetch(ctx, svc, eps, http.MethodGet, f.objPath, f.q, f.hdr)
	if err != nil {
		return fillResult{err: err}
	}
	ep, now := eps[0], p.now()
	if have && resp.StatusCode == http.StatusNotModified {
		resp.Body.Close()
		merged := m.Header.Clone()
		for k, vs := range pick(resp.Header, []string{"Cache-Control", "Expires", "Etag", "Last-Modified", "Vary"}) {
			merged[k] = vs
		}
		mergeSecurity(merged, resp.Header)
		if dt := resp.Header.Get("Date"); dt != "" {
			merged.Set("Date", dt)
		}
		ttl, ok := fillFreshness(f.rule, svc, merged, now)
		if ok && isSite(svc) && !siteStorable(svc.Cache, resp.Header) {
			ok = false // the 304 itself sets a cookie or is private
		}
		if !ok {
			p.notCacheable(&f, now)
			return fillResult{follow: true}
		}
		merged.Del("Date")
		if !p.cache.update(key, m.Body, func(cm *cacheMeta) {
			cm.Header, cm.StoredAt, cm.FreshTill, cm.Mark = merged, now, now.Add(ttl), mark
			cm.Synced = false // the origin vouched for it now
			cm.FromShare = false
		}) {
			return fillResult{follow: true}
		}
		return fillResult{stored: true, status: "REVALIDATED"}
	}
	if sc != nil && resp.StatusCode == http.StatusNotModified {
		// Cache to share (v43): the stale share copy is still current.
		resp.Body.Close()
		merged := sc.meta.Header.Clone()
		for k, vs := range pick(resp.Header, []string{"Cache-Control", "Expires", "Etag", "Last-Modified", "Vary"}) {
			merged[k] = vs
		}
		mergeSecurity(merged, resp.Header)
		if dt := resp.Header.Get("Date"); dt != "" {
			merged.Set("Date", dt)
		}
		ttl, ok := fillFreshness(f.rule, svc, merged, now)
		if !ok {
			p.notCacheable(&f, now)
			return fillResult{follow: true}
		}
		merged.Del("Date")
		if err := p.share.load(svc, sc, merged, now, now.Add(ttl), mark); err != nil {
			p.log().Debug("cache share copy not loaded", "service", svc.ServiceID, "err", err)
			return fillResult{follow: true}
		}
		p.share.refreshed(svc, sc, merged, now, now.Add(ttl), mark)
		return fillResult{stored: true, status: "REVALIDATED"}
	}
	if resp.StatusCode != http.StatusOK {
		if have && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone ||
			(ep.Kind == apiv1.EndpointObject && resp.StatusCode == http.StatusForbidden)) {
			p.cache.remove(key)
		}
		if f.neg != (negKey{}) && p.negativePut(f.neg, svc, f.reqPath, ep, resp) && have {
			// A normal entry comes first, so the expired one would hide
			// this answer and every request would go to the origin.
			p.cache.remove(key)
		}
		return fillResult{resp: resp, ep: ep}
	}
	limit := p.objectLimit(svc)
	ttl, ok := fillFreshness(f.rule, svc, resp.Header, now)
	tooLarge := func() {
		p.cache.remove(key) // an older, smaller version
		p.uncached.add(key, uncachedMark{large: true, limit: limit, mark: mark, path: f.reqPath}, now)
	}
	if resp.ContentLength > limit {
		tooLarge()
		return fillResult{resp: resp, ep: ep}
	}
	if !ok {
		p.notCacheable(&f, now)
		return fillResult{resp: resp, ep: ep}
	}
	cw, err := p.cache.begin()
	if err != nil {
		p.log().Warn("cannot write cache", "err", err)
		return fillResult{resp: resp, ep: ep}
	}
	var (
		dst io.Writer = cw
		sum hash.Hash
	)
	if p.Sync != nil && len(svc.CacheSyncPeers) > 0 && svc.Cache.SyncOn() {
		sum = sha256.New()
		dst = io.MultiWriter(cw, sum)
	}
	src := &readErrors{Reader: resp.Body}
	ob, _ := resp.Body.(*originBody)
	if ob != nil {
		ob.idle = max(secs(ep.TimeoutSeconds), p.minBodyIdle)
	}
	n, err := io.Copy(dst, io.LimitReader(src, limit+1))
	if err != nil {
		cw.abort()
		resp.Body.Close()
		if src.err == nil {
			// Not the origin's fault: serve without the cache.
			p.log().Warn("cannot write cache", "err", err)
			return fillResult{follow: true}
		}
		if ctx.Err() != nil {
			p.bodyDone(svc, ep, fmt.Errorf("not complete after %s", fillTimeout))
		} else if len(eps) > 1 {
			return p.download(ctx, f, eps[1:])
		}
		return fillResult{err: &originError{last: err}}
	}
	if n > limit {
		tooLarge()
		ob.idle = p.relayIdle // streamed to one client from here on
		// Too large after all (no Content-Length): send what was read and
		// the rest, uncached.
		part, err := cw.spill()
		if err != nil {
			resp.Body.Close()
			return fillResult{err: &originError{last: err}, ep: ep}
		}
		rest := resp.Body
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(part, rest), closers{part, rest}}
		return fillResult{resp: resp, ep: ep}
	}
	resp.Body.Close()
	kept := keptHeaders(resp.Header)
	if isSite(svc) {
		kept = siteStoredHeaders(resp.Header) // every end-to-end header (v51 3.3)
	}
	meta := cacheMeta{Key: key, ServiceID: svc.ServiceID, Path: f.reqPath, Header: kept,
		StoredAt: now, FreshTill: now.Add(ttl), Mark: mark}
	if err := cw.commit(meta); err != nil {
		p.log().Warn("cannot commit cache entry", "err", err)
		return fillResult{follow: true}
	}
	if f.neg != (negKey{}) {
		p.negativeDrop(key)
	}
	meta.Size = n
	info := fillInfo{objPath: f.objPath, query: f.q, keyHeaders: f.keyHdr, shared: f.shared, header: resp.Header, scheme: f.scheme, host: f.host}
	if sum != nil {
		// Cache sync (v42): offer the fresh fill to the service's peers.
		si := info
		si.sha256 = hex.EncodeToString(sum.Sum(nil))
		p.Sync.filled(svc, meta, si)
	}
	// Cache to share (v43): write the fresh fill to the service's share.
	if !isSite(svc) {
		p.share.filled(svc, meta, info)
	}
	return fillResult{stored: true, status: "MISS"}
}

type closers []io.Closer

func (c closers) Close() error {
	var err error
	for _, x := range c {
		if e := x.Close(); e != nil && err == nil {
			err = e
		}
	}
	return err
}

// revalidateAsync refreshes key in the background (stale-while-revalidate).
func (p *Proxy) revalidateAsync(svc *apiv1.NodeService, fr fillRequest) {
	p.fmu.Lock()
	_, busy := p.flights[fr.key]
	p.fmu.Unlock()
	if busy {
		return
	}
	p.bg.Add(1)
	go func() {
		defer p.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), fillTimeout)
		defer cancel()
		res := p.fill(ctx, svc, fr)
		if res.resp != nil {
			drain(res.resp.Body)
		}
	}()
}

// ---- background work ----

// Run probes endpoints with an active health check and sweeps purged and
// unpublished entries off disk (lifecycle service "edge.origins").
func (p *Proxy) Run(ctx context.Context) error {
	if err := p.init(); err != nil {
		return fmt.Errorf("edge cache %s: %w", p.Dir, err)
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var (
		lastSweep time.Time
		seen      = map[string]uint64{} // purge seq swept per service
	)
	for {
		select {
		case <-ctx.Done():
			p.variants.stop()
			p.bg.Wait()
			return nil
		case <-t.C:
		}
		if p.Snapshots == nil {
			continue
		}
		snap, ok := p.Snapshots.Snapshot()
		if !ok {
			continue
		}
		p.tick(ctx, &snap, &lastSweep, seen)
	}
}

func (p *Proxy) tick(ctx context.Context, snap *apiv1.ClusterSnapshot, lastSweep *time.Time, seen map[string]uint64) {
	now := p.now()
	svcs := map[string]*apiv1.NodeService{}
	keep := map[string]bool{}
	sweep := now.Sub(*lastSweep) > 30*time.Second
	for i := range snap.Services {
		s := &snap.Services[i]
		if s.OriginKind != apiv1.OriginProxy {
			continue
		}
		svcs[s.ServiceID] = s
		for _, e := range s.Endpoints {
			keep[endpointKey(s.ServiceID, e)] = true
		}
		if seen[s.ServiceID] != s.PurgeSeq {
			seen[s.ServiceID] = s.PurgeSeq
			sweep = true
		}
		for _, e := range p.health.dueProbes(s, now) {
			p.bg.Add(1)
			go func(s apiv1.NodeService, e apiv1.OriginEndpoint) {
				defer p.bg.Done()
				defer p.health.probeDone(&s, e)
				p.probe(ctx, &s, e)
			}(*s, e)
		}
	}
	if sweep {
		*lastSweep = now
		n := p.cache.sweep(func(m *cacheMeta) bool {
			s, ok := svcs[m.ServiceID]
			return !ok || s.Cache == nil || purged(s, m)
		})
		if n > 0 {
			p.log().Info("cache entries removed", "entries", n)
		}
		p.sweepNegative(svcs)
		p.sweepVariants(svcs)
		p.health.prune(keep)
		// Cache to share (v43): purges and caps apply to the share copies.
		var shared []apiv1.NodeService
		for _, s := range svcs {
			if s.CacheShare != nil && s.Cache.ShareOn() {
				shared = append(shared, *s)
			}
		}
		p.share.sweepAsync(shared)
		for id := range seen {
			if svcs[id] == nil {
				delete(seen, id)
			}
		}
	}
}

// probe runs one active health check of e.
func (p *Proxy) probe(ctx context.Context, svc *apiv1.NodeService, e apiv1.OriginEndpoint) {
	resp, err := p.try(ctx, e, time.Duration(svc.HealthCheck.TimeoutSeconds)*time.Second, http.MethodGet, svc.HealthCheck.Path, "", http.Header{})
	if ctx.Err() != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return
	}
	res, msg := checkProbeOK, ""
	if err != nil {
		res, msg = checkFailed, err.Error()
	} else if err := p.drainProbe(resp, secs(svc.HealthCheck.TimeoutSeconds)); resp.StatusCode >= 400 {
		res, msg = checkFailed, fmt.Sprintf("health check status %d", resp.StatusCode)
	} else if err != nil {
		if ctx.Err() != nil {
			return
		}
		res, msg = checkFailed, "health check body: "+err.Error()
	}
	p.health.record(svc, e, res, msg, p.now())
}

// drainProbe reads a probe's body, for at most timeout.
func (p *Proxy) drainProbe(resp *http.Response, timeout time.Duration) error {
	if b, ok := resp.Body.(*cancelBody); ok {
		defer time.AfterFunc(timeout, b.cancel).Stop()
	}
	return drain(resp.Body)
}

// Status reports endpoint health for the proxy services in snap.
func (p *Proxy) Status(snap *apiv1.ClusterSnapshot) []EndpointStatus {
	var out []EndpointStatus
	for i := range snap.Services {
		if snap.Services[i].OriginKind == apiv1.OriginProxy {
			out = append(out, p.health.status(&snap.Services[i])...)
		}
	}
	return out
}

// CacheStats reports cached entries and bytes (0, 0 when the cache could
// not be opened). It may run before Run (heartbeat telemetry), so it goes
// through init's sync.Once instead of reading p.cache unsynchronized.
func (p *Proxy) CacheStats() (int, int64) {
	if p.init() != nil || p.cache == nil {
		return 0, 0
	}
	return p.cache.stats()
}

func (p *Proxy) countCache(status string) {
	switch status {
	case "HIT":
		p.hits.Add(1)
	case "MISS":
		p.misses.Add(1)
	case "STALE":
		p.stale.Add(1)
	case "REVALIDATED":
		p.revalidated.Add(1)
	}
}

// CacheCounters returns cumulative cache answers since process start and
// the cache's current size (card 35), plus cache sync (v42) and cache to
// share (v43) counters.
func (p *Proxy) CacheCounters() apiv1.CacheCounters {
	n, b := p.CacheStats()
	cc := apiv1.CacheCounters{Hits: p.hits.Load(), Misses: p.misses.Load(), Stale: p.stale.Load(),
		Revalidated: p.revalidated.Load(), Bypass: p.bypass.Load(), Entries: int64(n), Bytes: b, PeerHits: p.peerHits.Load()}
	if p.Sync != nil {
		cc.SyncOut, cc.SyncIn, cc.SyncDropped = p.Sync.Counters()
	}
	cc.ShareWritten, cc.ShareHits, cc.ShareDropped, cc.ShareEvicted = p.share.counters()
	return cc
}
