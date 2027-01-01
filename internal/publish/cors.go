package publish

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// CORS (package B, contract section 7.3; lookups: internal/routing/cors.go).

const corsBuilt = true

// maxRequestedHeaders bounds the Access-Control-Request-Headers looked at.
const maxRequestedHeaders = 4 << 10

// corsPlan is cors as compiled for one service.
type corsPlan struct {
	origins               []string // nil: any
	allow                 []string
	allowed, expose, keep string // header values; "" = none
	methods               string // Access-Control-Allow-Methods; "": GET, HEAD
}

func compileCORS(sv *apiv1.NodeService) (*corsPlan, error) {
	if err := sv.CORS.Validate(); err != nil || sv.CORS == nil {
		return nil, err
	}
	p := newCORSPlan(sv.CORS)
	if isSite(sv) {
		p.methods = siteCORSMethods
	}
	return p, nil
}

func newCORSPlan(c *apiv1.CORS) *corsPlan {
	p := &corsPlan{allow: c.AllowHeaders, allowed: strings.Join(c.AllowHeaders, ", "), expose: strings.Join(c.ExposeHeaders, ", ")}
	if !slices.Equal(c.Origins, []string{"*"}) {
		p.origins = c.Origins
	}
	age := apiv1.DefaultCORSMaxAge
	if c.MaxAgeSeconds != nil {
		age = *c.MaxAgeSeconds
	}
	p.keep = strconv.Itoa(age)
	return p
}

// SetCORS gives the answer to r with headers h the CORS headers of c, and
// no others; also those of a preflight's answer. Lookups use it, too.
func SetCORS(h http.Header, r *http.Request, c *apiv1.CORS) { newCORSPlan(c).apply(h, r) }

func (p *corsPlan) apply(h http.Header, r *http.Request) {
	for k := range h {
		if strings.HasPrefix(k, "Access-Control-") {
			delete(h, k)
		}
	}
	origin := "*"
	if p.origins != nil {
		// Also when the origin is not listed: a cache must not give this
		// answer to a listed one.
		addVary(h, "Origin")
		if origin = p.listed(r); origin == "" {
			return
		}
	}
	h.Set("Access-Control-Allow-Origin", origin)
	if !IsPreflight(r) {
		if p.expose != "" {
			h.Set("Access-Control-Expose-Headers", p.expose)
		}
		return
	}
	if p.methods != "" {
		h.Set("Access-Control-Allow-Methods", p.methods)
	} else {
		h.Set("Access-Control-Allow-Methods", "GET, HEAD")
	}
	if p.allowed != "" && p.allowsHeaders(r) {
		h.Set("Access-Control-Allow-Headers", p.allowed)
	}
	h.Set("Access-Control-Max-Age", p.keep)
}

// listed is r's origin when it is in the list, else "". "null" never is:
// any page can make a browser send it.
func (p *corsPlan) listed(r *http.Request) string {
	vs := r.Header.Values("Origin")
	if len(vs) != 1 || vs[0] == "null" || !slices.Contains(p.origins, vs[0]) {
		return ""
	}
	return vs[0]
}

// allowsHeaders reports whether every header a preflight asks for is listed.
func (p *corsPlan) allowsHeaders(r *http.Request) bool {
	n := 0
	for _, v := range r.Header.Values("Access-Control-Request-Headers") {
		if n += len(v); n > maxRequestedHeaders {
			return false
		}
		for _, name := range strings.Split(v, ",") {
			name = strings.TrimSpace(name)
			if name != "" && !slices.ContainsFunc(p.allow, func(a string) bool { return strings.EqualFold(a, name) }) {
				return false
			}
		}
	}
	return true
}

// addVary adds name to h's Vary unless it is covered already.
func addVary(h http.Header, name string) {
	for _, v := range h.Values("Vary") {
		for _, x := range strings.Split(v, ",") {
			if x = strings.TrimSpace(x); x == "*" || strings.EqualFold(x, name) {
				return
			}
		}
	}
	h.Add("Vary", name)
}

// IsPreflight reports whether r asks for permission before a cross-origin
// request.
func IsPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Origin") != "" && r.Header.Get("Access-Control-Request-Method") != ""
}

func isPreflight(r *http.Request) bool { return IsPreflight(r) }

// preflight is step 13. An OPTIONS request that gets here is a preflight of
// a service with cors; it must be answered and never reach the content. Its
// headers come from corsPlan.apply when the status is written. A site's
// other OPTIONS requests go to the origin.
func (e *Edge) preflight(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	if r.Method != http.MethodOptions || isSite(&st.rt.svc) && (st.rt.rules.cors == nil || !isPreflight(r)) {
		return false
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

// varyIgnored reports request headers in an origin's Vary that do not split
// the cache, because the edge never forwards them (Origin only as a key
// header, which then splits it). freshness and fillShareable use it.
func varyIgnored(name string) bool {
	return name == "" || name == "Accept-Encoding" || name == "Origin"
}

// previewCORS warns about origin lists behind zones: a browser that a
// lookup sent on to an edge says "Origin: null" there.
func previewCORS(in *previewInput) ([]apiv1.ValidationProblem, error) {
	c := in.next.CORS
	if c == nil || slices.Contains(c.Origins, "*") {
		return nil, nil
	}
	var out []apiv1.ValidationProblem
	err := listAll(in.r, apiv1.ResourceZone, func(res store.Resource) (bool, error) {
		var z apiv1.ZoneRoute
		if err := json.Unmarshal(res.Data, &z); err != nil {
			return false, apiv1.Wrap(apiv1.CodeInternal, err, "decode zone route")
		}
		if z.ServiceID == in.next.ID {
			p := problemf(apiv1.SeverityWarning, "cors.origins", "cors_zone",
				"scripts of other sites that reach this service through zone %s send Origin: null after the redirect, which no list matches; use *, or point the domain at the edges", z.Hostname)
			p.Details["zone_id"] = z.ID
			out = append(out, p)
		}
		return true, nil
	})
	return out, err
}
