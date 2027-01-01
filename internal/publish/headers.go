package publish

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// Response headers (package B, contract section 7).

const headersBuilt = true

const hstsHeader = "Strict-Transport-Security"

// securityHeaders are an origin's security headers: stored with every new
// cache entry, sent only with origin_security pass. Strict-Transport-Security
// is stored as received and reduced when it is sent.
var securityHeaders = []string{"Content-Security-Policy", "Content-Security-Policy-Report-Only", "X-Frame-Options",
	"Referrer-Policy", "Permissions-Policy", "Cross-Origin-Embedder-Policy", "Cross-Origin-Opener-Policy",
	"Cross-Origin-Resource-Policy", hstsHeader}

const (
	// maxSecurityBytes bounds the security headers stored with an entry.
	maxSecurityBytes = 8 << 10
	// maxStoredBytes is what cache sync and share metadata accept of all
	// stored headers (api/v1 maxAnnounceHeaderBytes). Security headers must
	// not push an entry over it that was shared without them.
	maxStoredBytes = 16 << 10
)

// headerPlan are the header settings as compiled for one service.
type headerPlan struct {
	pass  bool
	hsts  []string // the header's value; nil: not set
	edits headerEdits
}

// headerEdits is a set of apiv1.HeaderEdits ready to apply. The value
// slices are shared by requests and never changed.
type headerEdits struct {
	remove []string
	set    []headerSet
}

type headerSet struct {
	name  string
	value []string
}

func compileEdits(e *apiv1.HeaderEdits) headerEdits {
	out := headerEdits{remove: slices.Clone(e.Remove)}
	for _, x := range e.Set {
		out.set = append(out.set, headerSet{x.Name, []string{x.Value}})
	}
	return out
}

// apply removes, then sets; Validate made the names canonical. keepCache
// leaves Cache-Control as it is.
func (e *headerEdits) apply(h http.Header, keepCache bool) {
	if e == nil {
		return
	}
	for _, name := range e.remove {
		if !keepCache || name != "Cache-Control" {
			delete(h, name)
		}
	}
	for _, x := range e.set {
		if !keepCache || x.name != "Cache-Control" {
			h[x.name] = x.value
		}
	}
}

func compileHeaders(sv *apiv1.NodeService) (*headerPlan, error) {
	if err := sv.Headers.Validate(sv.Listeners, sv.OriginKind == apiv1.OriginProxy); err != nil {
		return nil, err
	}
	if sv.Headers == nil {
		// Path rules change headers at the same point.
		if slices.ContainsFunc(sv.Rules, func(r apiv1.PathRule) bool { return r.Headers != nil }) {
			return &headerPlan{}, nil
		}
		return nil, nil
	}
	p := &headerPlan{pass: sv.Headers.OriginSecurity == apiv1.OriginSecurityPass, edits: compileEdits(&sv.Headers.HeaderEdits)}
	if s := sv.Headers.HSTS; s != nil {
		v := "max-age=" + strconv.Itoa(*s.MaxAgeSeconds)
		if s.IncludeSubdomains {
			v += "; includeSubDomains"
		}
		p.hsts = []string{v}
	}
	return p, nil
}

// ruleEdits are the header changes of the matched path rule (nil: none).
func ruleEdits(rule *compiledRule) *headerEdits {
	if rule == nil {
		return nil
	}
	return rule.headers
}

// wrapHeaders is step 19: it returns w, or a hookWriter that changes the
// headers when the status is written. It sits below every other writer
// except the access log's, so it sees refusals, redirects and content.
func (e *Edge) wrapHeaders(w http.ResponseWriter, r *http.Request, st *reqState) http.ResponseWriter {
	if st.rt.rules.headers == nil && st.rt.rules.cors == nil && st.rt.svc.SignedURLs == nil {
		return w
	}
	return &hookWriter{ResponseWriter: w, before: func(h http.Header, status int) { e.finishHeaders(h, status, r, st) }}
}

// finishHeaders applies the settings in the order of contract section 7.1.
// The origin's or file's headers are in h already.
func (e *Edge) finishHeaders(h http.Header, status int, r *http.Request, st *reqState) {
	plan := st.rt.rules.headers
	// The origin's own error pages are content; errors the edge writes are
	// not. A site's OPTIONS answered by the origin is content, too.
	content := (status < 400 || st.relayed) && (r.Method != http.MethodOptions || st.relayed)
	if plan != nil && content {
		// A redirect made here keeps the Cache-Control it was given: it
		// must stay possible to take the redirect back.
		keep := !st.relayed && status >= 300 && status != http.StatusNotModified && h.Get("Cache-Control") != ""
		plan.edits.apply(h, keep)
		ruleEdits(st.rule).apply(h, keep)
	}
	if c := st.rt.rules.cors; c != nil {
		c.apply(h, r)
	}
	if plan != nil && plan.hsts != nil && st.kind == apiv1.ListenerHTTPS {
		h[hstsHeader] = plan.hsts
	}
	if content && !st.expires.IsZero() {
		signedCacheControl(h, st.expires.Sub(e.now()))
	}
}

// signedCacheControl keeps shared caches from serving an answer to a signed
// link after the link's end, left from now (contract section 9.3). Applying
// it twice changes nothing.
func signedCacheControl(h http.Header, left time.Duration) {
	delete(h, "Age")
	// These outrank Cache-Control in other CDNs and may carry a vendor prefix.
	for k := range h {
		if k == "Surrogate-Control" || strings.HasSuffix(k, "Cdn-Cache-Control") {
			delete(h, k)
		}
	}
	cc := parseCacheControl(h.Values("Cache-Control"))
	if _, ok := cc["no-store"]; ok {
		return
	}
	if v, ok := cc["no-cache"]; ok && v == "" {
		return
	}
	age := 300
	if n, ok := cc.seconds("max-age"); ok {
		age = n
	}
	delete(h, "Expires")
	h.Set("Cache-Control", "private, max-age="+strconv.Itoa(min(age, max(int(left/time.Second), 0))))
}

// originHeaders picks what is sent of an origin's (or a cache entry's)
// headers. storedHeaders and relayedHeaders say what is kept; a site
// relays every end-to-end header, security headers too (contract v51 3.3).
func (e *Edge) originHeaders(st *reqState, h http.Header, names []string) http.Header {
	if isSite(&st.rt.svc) {
		return siteAnswerHeaders(h)
	}
	out := pick(h, names)
	plan := st.rt.rules.headers
	if plan == nil || !plan.pass {
		return out
	}
	for k, vs := range pick(h, securityHeaders) {
		out[k] = vs
	}
	delete(out, hstsHeader)
	if plan.hsts == nil && st.kind == apiv1.ListenerHTTPS {
		if v := reducedHSTS(h.Get(hstsHeader)); v != "" {
			out.Set(hstsHeader, v)
		}
	}
	return out
}

// reducedHSTS is an origin's Strict-Transport-Security with its max-age
// only: includeSubDomains and preload could lock hosts the origin does not
// own. "" when the header is not valid (RFC 6797 section 6.1).
func reducedHSTS(v string) string {
	age := ""
	for _, d := range strings.Split(v, ";") {
		k, val, _ := strings.Cut(d, "=")
		if !strings.EqualFold(strings.TrimSpace(k), "max-age") {
			continue
		}
		n, err := strconv.ParseUint(strings.Trim(strings.TrimSpace(val), `"`), 10, 63)
		if err != nil || age != "" {
			return ""
		}
		age = "max-age=" + strconv.FormatUint(n, 10)
	}
	return age
}

// keptHeaders are the headers stored with a cached body.
func keptHeaders(h http.Header) http.Header {
	out := pick(h, storedHeaders)
	mergeSecurity(out, h)
	return out
}

// mergeSecurity copies the security headers present in from (an answer, or
// a 304 that renews an entry) to the stored headers kept. When they are too
// large none is stored, never only some of them.
func mergeSecurity(kept, from http.Header) {
	for k, vs := range pick(from, securityHeaders) {
		kept[k] = vs
	}
	sec := headerBytes(pick(kept, securityHeaders))
	if sec > maxSecurityBytes || sec > 0 && headerBytes(kept) > maxStoredBytes {
		for _, k := range securityHeaders {
			delete(kept, k)
		}
	}
}

func headerBytes(h http.Header) int {
	n := 0
	for k, vs := range h {
		n += len(k)
		for _, v := range vs {
			n += len(v)
		}
	}
	return n
}

// ---- preview ----

const hstsLong = 86400

func previewHeaders(in *previewInput) ([]apiv1.ValidationProblem, error) {
	h := in.next.Headers
	if h == nil {
		return nil, nil
	}
	var (
		out []apiv1.ValidationProblem
		was *apiv1.HeaderRules
	)
	warn := func(field, reason, msg string) {
		out = append(out, problemf(apiv1.SeverityWarning, field, reason, "%s", msg))
	}
	if in.cur != nil {
		was = in.cur.Headers
	}
	if h.OriginSecurity == apiv1.OriginSecurityPass && in.cur != nil && in.cur.Cache != nil && (was == nil || was.OriginSecurity != apiv1.OriginSecurityPass) {
		warn("headers.origin_security", "cached_without_headers",
			"pages cached before the servers were upgraded do not have the origin's security headers until they are fetched again; purge the service to apply this to cached pages now")
	}
	if h.HSTS == nil || h.HSTS.MaxAgeSeconds == nil || *h.HSTS.MaxAgeSeconds == 0 {
		return out, nil
	}
	before := 0
	if was != nil && was.HSTS != nil && was.HSTS.MaxAgeSeconds != nil {
		before = *was.HSTS.MaxAgeSeconds
	}
	if *h.HSTS.MaxAgeSeconds > hstsLong && before <= hstsLong {
		warn("headers.hsts.max_age_seconds", "hsts_long",
			"browsers will refuse plain HTTP and invalid certificates for these domains for more than a day, also after a rollback; try one day first. To undo it, publish max_age_seconds 0")
	}
	if h.HSTS.IncludeSubdomains {
		warn("headers.hsts.include_subdomains", "hsts_subdomains",
			"every subdomain of these domains must work over HTTPS, also those that Eridian does not serve")
	}
	if slices.Contains(in.next.Listeners, apiv1.ListenerHTTP) && (in.next.TLS == nil || !in.next.TLS.RedirectHTTP) {
		warn("headers.hsts", "hsts_without_redirect",
			"browsers learn HSTS only over HTTPS, and this service also answers on HTTP without a redirect; turn on tls.redirect_http")
	}
	return out, nil
}
