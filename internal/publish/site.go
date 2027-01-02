package publish

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

// Site delivery (contract v51, docs/site-mode-contract.md sections 3, 4 and
// 7): a service with delivery mode site fronts a web application. Its
// requests pass to the origin with every method of apiv1.SiteMethods, the
// body, cookies and credentials; only what is the same for everybody is
// cached. Services in files mode never reach anything in this file: each
// hook elsewhere asks isSite first.
const siteBuilt = true

// siteAllow is the Allow header of a site's 405.
const siteAllow = "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS"

// siteCORSMethods are the methods a site's preflight allows.
const siteCORSMethods = "GET, HEAD, POST, PUT, PATCH, DELETE"

// Refusal reasons of site mode (contract section 3, table).
const (
	reasonUpgrade      = "upgrade_unsupported"
	reasonBodyTooLarge = "body_too_large"
	reasonBodyTimeout  = "body_timeout"
)

var (
	errBodyTooLarge = errors.New("request body larger than max_body_bytes")
	errBodyTimeout  = errors.New("request body sent nothing for too long")
)

// siteMarker marks origin request headers built for a site (siteOutHeaders)
// for originRequest, which takes it out. Clients cannot send it: every
// Eridian-* header of a request is dropped.
const siteMarker = "Eridian-Site-Request"

// isSite reports whether svc is delivered in site mode.
func isSite(svc *apiv1.NodeService) bool { return svc.Delivery.Site() }

// compileSite checks that a site can be served as one (the controller
// refuses the rest; a snapshot that has it anyway is not served).
func compileSite(sv *apiv1.NodeService) error {
	if !isSite(sv) {
		return nil
	}
	if sv.OriginKind != apiv1.OriginProxy {
		return errors.New("delivery mode site without a proxy origin")
	}
	for _, e := range sv.Endpoints {
		if e.Kind != apiv1.EndpointUpstream {
			return errors.New("delivery mode site with an endpoint that is not upstream")
		}
	}
	return nil
}

// siteMaxBody is the request body limit of a site.
func siteMaxBody(svc *apiv1.NodeService) int64 {
	if n := svc.Delivery.MaxBodyBytes; n > 0 {
		return n
	}
	return apiv1.DefaultSiteMaxBody
}

// checkSiteMethod is steps 6 and 6a of a site: methods outside
// apiv1.SiteMethods are 405, any protocol upgrade 501.
func checkSiteMethod(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	if !slices.Contains(apiv1.SiteMethods, r.Method) {
		st.reason = "method"
		w.Header().Set("Allow", siteAllow)
		writeStatus(w, http.StatusMethodNotAllowed, apiv1.CodeInvalidArgument, "this site allows GET, HEAD, POST, PUT, PATCH, DELETE and OPTIONS")
		return true
	}
	if len(r.Header.Values("Upgrade")) > 0 {
		st.reason = reasonUpgrade
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusNotImplemented, apiv1.ErrorEnvelope{Schema: apiv1.SchemaError, Error: &apiv1.Error{
			Code: apiv1.CodeNotImplemented, Message: "this edge does not pass WebSocket or other protocol upgrades",
			Details: map[string]string{"reason": reasonUpgrade}}})
		return true
	}
	return false
}

// hasBody reports whether r carries a body (also an empty chunked one).
// HTTP/3 requests without a Content-Length have length -1 whether or not a
// body follows: a GET or HEAD among them is an ordinary one without body.
func hasBody(r *http.Request) bool {
	if r.ProtoMajor == 3 && r.ContentLength == -1 && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return false
	}
	return r.ContentLength != 0 || len(r.TransferEncoding) > 0
}

// siteCacheable is section 4.1: may r use the cache? Only GET and HEAD
// without a body, without Cookie and Authorization (any value, also empty)
// and without a bypass rule.
func siteCacheable(r *http.Request, st *reqState) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && !hasBody(r) &&
		len(r.Header.Values("Cookie")) == 0 && len(r.Header.Values("Authorization")) == 0 && !st.bypassCache() &&
		!hidesKeyHeader(r, st.rt.svc.Cache)
}

// hidesKeyHeader reports whether r's Connection header names a key header:
// the origin would not see it (siteOutHeaders), so its answer does not
// belong under the key made with it.
func hidesKeyHeader(r *http.Request, pol *apiv1.CachePolicy) bool {
	if pol == nil {
		return false
	}
	listed := connectionListed(r.Header)
	return slices.ContainsFunc(pol.KeyHeaders, func(k string) bool { return listed[http.CanonicalHeaderKey(k)] })
}

// siteKeyParts are what a site adds to the cache key (section 4.3): the
// scheme, and the host when an endpoint sends the client's host upstream.
// Files mode: both "".
func siteKeyParts(svc *apiv1.NodeService, r *http.Request) (scheme, host string) {
	if !isSite(svc) {
		return "", ""
	}
	scheme = "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if slices.ContainsFunc(svc.Endpoints, func(e apiv1.OriginEndpoint) bool { return e.HostFromClient }) {
		host = requestHost(r.Host)
	}
	return scheme, host
}

// ---- request headers (section 3.1) ----

// siteHeaderMode says which request this is for.
type siteHeaderMode int

const (
	// sitePass: a pass-through request; every end-to-end header.
	sitePass siteHeaderMode = iota
	// siteFill: a cache fill; the fill owns range, conditional and
	// encoding headers, as in files mode.
	siteFill
	// siteCachedPass: a cacheable request answered without the cache
	// (HEAD, ranges, uncacheable objects): Accept-Encoding as in files
	// mode (edge features 6.4).
	siteCachedPass
)

// siteDropped are request headers never forwarded: hop-by-hop, headers that
// claim a client or host, and framing the edge sets itself.
var siteDropped = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Connection": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true, "Expect": true, "Host": true, "Content-Length": true,
	"Forwarded": true, "X-Real-Ip": true, "X-Client-Ip": true, "True-Client-Ip": true, "X-Host": true, "X-Original-Url": true,
	"X-Rewrite-Url": true, "X-Original-Host": true, "X-Http-Method-Override": true, "Cf-Connecting-Ip": true, "X-Cluster-Client-Ip": true,
}

// siteFillDropped are what a fill sets itself (or never sends).
var siteFillDropped = []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since", "Accept-Encoding"}

// edgeOwned reports headers of Eridian's own that never pass in either
// direction.
func edgeOwned(k string) bool {
	return strings.HasPrefix(k, "Eridian-") || strings.HasPrefix(k, "X-Eridian-")
}

// connectionListed are the header names a Connection header names.
func connectionListed(h http.Header) map[string]bool {
	var out map[string]bool
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				if out == nil {
					out = map[string]bool{}
				}
				out[http.CanonicalHeaderKey(name)] = true
			}
		}
	}
	return out
}

// siteOutHeaders are the headers of a site's origin request for r.
func siteOutHeaders(r *http.Request, svc *apiv1.NodeService, mode siteHeaderMode) http.Header {
	listed := connectionListed(r.Header)
	h := make(http.Header, len(r.Header)+4)
	for k, vs := range r.Header {
		// Applications that turn header names into variables (CGI, WSGI)
		// read X_Forwarded_For as X-Forwarded-For.
		name := http.CanonicalHeaderKey(strings.ReplaceAll(k, "_", "-"))
		if siteDropped[name] || listed[k] || edgeOwned(k) || strings.HasPrefix(name, "X-Forwarded-") {
			continue
		}
		h[k] = slices.Clone(vs)
	}
	switch mode {
	case siteFill:
		for _, k := range siteFillDropped {
			delete(h, k)
		}
	case siteCachedPass:
		delete(h, "Accept-Encoding")
		if ae := passthroughEncoding(r, svc); ae != "" {
			h.Set("Accept-Encoding", ae)
		}
	}
	// Always the edge's own values, never appended to the client's.
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		h.Set("X-Forwarded-For", ip)
	}
	h.Set("X-Forwarded-Host", requestHost(r.Host))
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	h.Set("X-Forwarded-Proto", proto)
	h.Set(siteMarker, "1")
	return h
}

// ---- answer headers (section 3.3) ----

// siteAnswerDropped are answer headers never relayed: hop-by-hop ones and
// the ones the edge owns.
var siteAnswerDropped = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Connection": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// siteAnswerHeaders are the headers relayed of an origin answer (or kept
// with an entry): every end-to-end header but the edge's own.
func siteAnswerHeaders(h http.Header) http.Header {
	listed := connectionListed(h)
	out := make(http.Header, len(h))
	for k, vs := range h {
		if siteAnswerDropped[k] || listed[k] || edgeOwned(k) || strings.HasPrefix(k, "X-Cache") {
			continue
		}
		out[k] = slices.Clone(vs)
	}
	return out
}

// siteStoredHeaders are the headers kept with a site's cache entry or
// negative entry: those relayed, without what describes one transfer.
func siteStoredHeaders(h http.Header) http.Header {
	out := siteAnswerHeaders(h)
	for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Date", "Age", "Set-Cookie"} {
		delete(out, k)
	}
	return out
}

// siteVaryOK reports whether an answer's Vary lets it be kept for a site:
// never Cookie, Authorization or *, and Origin only as a key header (the
// v47 exception does not hold, Origin is forwarded).
func siteVaryOK(pol *apiv1.CachePolicy, h http.Header) bool {
	for _, v := range h.Values("Vary") {
		for _, name := range strings.Split(v, ",") {
			switch name = http.CanonicalHeaderKey(strings.TrimSpace(name)); name {
			case "*", "Cookie", "Authorization":
				return false
			case "Origin":
				if !slices.Contains(pol.KeyHeaders, name) {
					return false
				}
			}
		}
	}
	return true
}

// siteStorable is section 4.2 beyond freshness: may this answer be stored?
func siteStorable(pol *apiv1.CachePolicy, h http.Header) bool {
	if len(h.Values("Set-Cookie")) > 0 || !siteVaryOK(pol, h) {
		return false
	}
	cc := parseCacheControl(h.Values("Cache-Control"))
	for _, k := range []string{"private", "no-store", "no-cache"} {
		if _, ok := cc[k]; ok {
			return false
		}
	}
	return headerBytes(siteStoredHeaders(h)) <= maxStoredBytes
}

// fillFreshness decides what a fill or revalidation stores: ruleFreshness,
// and for a site section 4.2 (no default lifetime, whatever the snapshot
// says: an answer without cache headers is not stored).
func fillFreshness(rule *compiledRule, svc *apiv1.NodeService, h http.Header, now time.Time) (time.Duration, bool) {
	pol := svc.Cache
	if isSite(svc) {
		if !siteStorable(pol, h) {
			return 0, false
		}
		p := *pol
		p.DefaultTTLSeconds, p.OverrideOrigin = 0, false
		pol = &p
	}
	return ruleFreshness(rule, pol, h, now)
}

// ---- pass-through (sections 3.4, 4.1) ----

// siteBody is a request body on its way to the origin: counted against
// max_body_bytes, cut off when the client sends nothing for the idle time,
// never buffered. Close does nothing: the server closes the request body,
// and the transport closes it on errors, also before a fail-over.
type siteBody struct {
	r     io.Reader
	rc    *http.ResponseController
	limit int64
	idle  time.Duration
	n     atomic.Int64
	mu    sync.Mutex
	err   error // errBodyTooLarge, errBodyTimeout, or the client's read error
}

func (b *siteBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	err := b.err
	b.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if b.rc != nil {
		b.rc.SetReadDeadline(time.Now().Add(b.idle))
	}
	n, err := b.r.Read(p)
	if total := b.n.Add(int64(n)); total > b.limit {
		b.fail(errBodyTooLarge)
		return 0, errBodyTooLarge
	}
	switch {
	case err == io.EOF:
		if b.rc != nil {
			b.rc.SetReadDeadline(time.Time{})
		}
	case err != nil:
		var ne net.Error
		if errors.Is(err, os.ErrDeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
			err = errBodyTimeout
		}
		b.fail(err)
	}
	return n, err
}

func (b *siteBody) Close() error { return nil }

func (b *siteBody) fail(err error) {
	b.mu.Lock()
	if b.err == nil {
		b.err = err
	}
	b.mu.Unlock()
}

// failure is why reading the body stopped early (nil: it did not).
func (b *siteBody) failure() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

// bodyIdle is how long a site's request body may send nothing.
func (p *Proxy) bodyIdle() time.Duration {
	if p.siteBodyIdle > 0 {
		return p.siteBodyIdle
	}
	return apiv1.SiteBodyIdleTimeout
}

// servePass answers a site's pass-through request: it neither reads nor
// makes a cache entry, never joins another request's fill, and is never
// announced to cache sync or written to a share.
func (p *Proxy) servePass(w http.ResponseWriter, r *http.Request, st *reqState, objPath, query string) {
	svc := &st.rt.svc
	limit := siteMaxBody(svc)
	if r.ContentLength > limit {
		bodyRefused(w, st, http.StatusRequestEntityTooLarge, reasonBodyTooLarge, fmt.Sprintf("the request body is larger than this site accepts (%d bytes)", limit))
		return
	}
	var body *siteBody
	if hasBody(r) {
		body = &siteBody{r: r.Body, rc: http.NewResponseController(w), limit: limit, idle: p.bodyIdle()}
		if st.rec != nil {
			defer func() { st.rec.reqBytes = body.n.Load() }()
		}
	}
	ctx := originContext(r)
	resp, ep, err := p.siteFetch(ctx, svc, r.Method, objPath, query, siteOutHeaders(r, svc, sitePass), body, r.ContentLength)
	if err != nil {
		switch berr := body.failure(); {
		case errors.Is(berr, errBodyTooLarge):
			bodyRefused(w, st, http.StatusRequestEntityTooLarge, reasonBodyTooLarge, fmt.Sprintf("the request body is larger than this site accepts (%d bytes)", limit))
		case errors.Is(berr, errBodyTimeout):
			bodyRefused(w, st, http.StatusRequestTimeout, reasonBodyTimeout, "the request body sent nothing for too long")
		case berr != nil:
			// The client stopped sending: nobody to answer.
		case ctx.Err() == nil:
			p.originFailed(w, err)
		}
		return
	}
	p.relay(w, r, st, resp, ep)
}

// bodyRefused answers a body the edge does not pass on. The connection is
// closed after it: the client may still be sending.
func bodyRefused(w http.ResponseWriter, st *reqState, status int, reason, msg string) {
	st.reason = reason
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "close")
	code := apiv1.CodeInvalidArgument
	if status == http.StatusRequestTimeout {
		code = apiv1.CodeDeadlineExceeded
	}
	httpapi.WriteJSON(w, status, apiv1.ErrorEnvelope{Schema: apiv1.SchemaError, Error: &apiv1.Error{
		Code: code, Message: msg, Details: map[string]string{"reason": reason}}})
}

// siteFetch is fetch for a site's pass-through request (section 3.4). A
// GET, HEAD or OPTIONS without body fails over as in files mode. Any other
// request goes to the next endpoint only when no connection to this one
// was made, so not a byte of it was written: it is never sent twice. The
// origin's answer is relayed, a 5xx too; passive health counts connection
// errors, timeouts, 502, 503 and 504.
func (p *Proxy) siteFetch(ctx context.Context, svc *apiv1.NodeService, method, objPath, query string, hdr http.Header, body *siteBody, size int64) (*http.Response, apiv1.OriginEndpoint, error) {
	eps := p.health.order(svc, p.now())
	replayable := body == nil && (method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions)
	var last error = errors.New("no endpoints")
	for i, ep := range eps {
		resp, sent, err := p.siteTry(ctx, ep, method, objPath, query, hdr, body, size)
		if err == nil {
			failed := resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout
			if replayable && resp.StatusCode >= 500 && i < len(eps)-1 {
				if failed {
					p.health.record(svc, ep, checkFailed, fmt.Sprintf("status %d", resp.StatusCode), p.now())
				}
				p.log().Warn("origin endpoint failed", "service", svc.ServiceID, "endpoint", ep.Name, "status", resp.StatusCode)
				resp.Body.Close()
				continue
			}
			switch {
			case failed:
				p.health.record(svc, ep, checkFailed, fmt.Sprintf("status %d", resp.StatusCode), p.now())
			case method == http.MethodHead || resp.StatusCode == http.StatusNotModified || resp.ContentLength == 0:
				p.health.record(svc, ep, checkNoBody, "", p.now())
			default:
				cancel := resp.Body.(*cancelBody).cancel
				resp.Body = &originBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, idle: p.relayIdle, settle: func(err error) { p.bodyDone(svc, ep, err) }}
			}
			return resp, ep, nil
		}
		if ctx.Err() != nil {
			return nil, ep, ctx.Err()
		}
		if berr := body.failure(); berr != nil {
			return nil, ep, berr // the client's doing, not the endpoint's
		}
		p.health.record(svc, ep, checkFailed, err.Error(), p.now())
		p.log().Warn("origin endpoint failed", "service", svc.ServiceID, "endpoint", ep.Name, "err", err)
		last = err
		if !replayable && sent {
			break
		}
	}
	return nil, apiv1.OriginEndpoint{}, &originError{last: last}
}

// siteTry sends one request to ep. sent reports that a connection was made,
// after which the request may have reached the origin. timeout_seconds
// covers the connection and, once the last body byte is written, the wait
// for the answer's headers; the time a client takes to send its body does
// not count (siteBody has its own idle limit).
func (p *Proxy) siteTry(ctx context.Context, ep apiv1.OriginEndpoint, method, objPath, query string, hdr http.Header, body *siteBody, size int64) (resp *http.Response, sent bool, err error) {
	timeout := secs(ep.TimeoutSeconds)
	tctx, cancel := context.WithCancel(ctx)
	var (
		mu       sync.Mutex
		conn     bool
		timedOut bool
		// answered: the headers are in. An origin may answer before the
		// body is all written; the timer must not end that answer later.
		answered bool
	)
	timer := time.AfterFunc(timeout, func() {
		mu.Lock()
		late := !answered
		timedOut = timedOut || late
		mu.Unlock()
		if late {
			cancel()
		}
	})
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			mu.Lock()
			conn = true
			mu.Unlock()
			if body != nil {
				timer.Stop()
			}
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			mu.Lock()
			defer mu.Unlock()
			if body != nil && !answered {
				timer.Reset(timeout)
			}
		},
	}
	req, err := p.originRequest(httptrace.WithClientTrace(tctx, trace), ep, method, objPath, query, hdr)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, false, withoutURL(err)
	}
	if body != nil {
		req.Body, req.ContentLength = body, size
		if size < 0 {
			req.ContentLength = -1
		}
	}
	resp, err = p.client.Load().Do(req)
	mu.Lock()
	answered = true
	sent, late := conn, timedOut
	mu.Unlock()
	timer.Stop()
	if late && ctx.Err() == nil {
		if resp != nil {
			resp.Body.Close()
		}
		cancel()
		return nil, sent, errTimeout
	}
	if err != nil {
		cancel()
		return nil, sent, withoutURL(err)
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, sent, nil
}

// copyFlushed relays a site's answer as it arrives: Server-Sent Events,
// long polling and chunked downloads are never held back in a buffer.
func copyFlushed(w http.ResponseWriter, src io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

// ---- preview (section 3.3, 7) ----

// previewSite notes what site mode does with other settings.
func previewSite(in *previewInput) ([]apiv1.ValidationProblem, error) {
	sv := in.next
	if !sv.Delivery.Site() {
		return nil, nil
	}
	var out []apiv1.ValidationProblem
	if sv.SignedURLs != nil {
		out = append(out, problemf(apiv1.SeverityWarning, "signed_urls", "site_signed",
			"every request of this site needs a signed link, also the scripts, images and API calls its pages make"))
	}
	if sv.Headers != nil && sv.Headers.OriginSecurity == apiv1.OriginSecurityDrop {
		out = append(out, problemf(apiv1.SeverityWarning, "headers.origin_security", "site_origin_security",
			"in site mode the origin's security headers are always sent; use headers.remove to drop one"))
	}
	return out, nil
}
