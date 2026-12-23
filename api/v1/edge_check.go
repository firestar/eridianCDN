package v1

import (
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// Edge check (contract v47, docs/edge-features-contract.md section 11.4):
// what an edge would do with one request, worked out on the controller from
// the stored settings or a draft.

const (
	SchemaEdgeCheckRequest = "eridian.edge_check_request/v1"
	SchemaEdgeCheck        = "eridian.edge_check/v1"
)

const (
	maxEdgeCheckURL    = 8192
	maxEdgeCheckHeader = 512
)

// EdgeCheckRequest is the body of POST /api/v1/services/{id}/edge-check
// (eridian.edge_check_request/v1).
type EdgeCheckRequest struct {
	Schema string `json:"schema"`
	// DraftID checks the settings of this draft of the service instead of
	// the published ones.
	DraftID string `json:"draft_id,omitempty"`
	// URL is the complete URL, percent-encoded; its scheme selects the
	// listener.
	URL    string `json:"url"`
	Method string `json:"method,omitempty"` // empty means GET
	// ClientIP is the address the request comes from; without it access
	// rules are not checked.
	ClientIP string `json:"client_ip,omitempty"`
	// Origin and AcceptEncoding are the request headers of that name. With
	// method OPTIONS and an origin the request is a CORS preflight for GET.
	Origin         string `json:"origin,omitempty"`
	AcceptEncoding string `json:"accept_encoding,omitempty"`
}

// Validate checks EdgeCheckRequest. No message repeats the URL: it may
// carry a signature.
func (r *EdgeCheckRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaEdgeCheckRequest); err != nil {
		return err
	}
	if r.DraftID != "" {
		if err := ValidateID(r.DraftID, PrefixDraft); err != nil {
			return err.(*Error).WithField("draft_id")
		}
	}
	u, err := url.Parse(r.URL)
	if err != nil || len(r.URL) > maxEdgeCheckURL || !printableASCII(r.URL) || strings.ContainsAny(r.URL, " \\#") ||
		(u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return featureErr("url", "url must be a complete http or https URL of at most %d characters, percent-encoded, without user name or fragment", maxEdgeCheckURL)
	}
	switch r.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return featureErr("method", "method must be GET, HEAD, OPTIONS, POST, PUT, PATCH or DELETE")
	}
	if r.ClientIP != "" {
		if a, err := netip.ParseAddr(r.ClientIP); err != nil || a.Zone() != "" {
			return featureErr("client_ip", "client_ip must be an IPv4 or IPv6 address")
		}
	}
	for _, h := range [][2]string{{"origin", r.Origin}, {"accept_encoding", r.AcceptEncoding}} {
		if len(h[1]) > maxEdgeCheckHeader || !printableASCII(h[1]) {
			return featureErr(h[0], "%s must be at most %d printable ASCII characters", h[0], maxEdgeCheckHeader)
		}
	}
	return nil
}

// EdgeCheckResult is the outcome of one step.
type EdgeCheckResult string

const (
	EdgeCheckPass EdgeCheckResult = "pass"
	// EdgeCheckStop: the edge answers here; later steps do not run and are
	// not listed.
	EdgeCheckStop EdgeCheckResult = "stop"
	// EdgeCheckNotUsed: the service does not use this step, or the request
	// does not.
	EdgeCheckNotUsed EdgeCheckResult = "not_used"
	// EdgeCheckNotChecked: an edge runs this step, but the controller could
	// not; it may refuse the request.
	EdgeCheckNotChecked EdgeCheckResult = "not_checked"
)

// Steps of an edge check, in the order edges run them.
const (
	EdgeStepRoute          = "route"
	EdgeStepProtectedPath  = "protected_path"
	EdgeStepMethod         = "method"
	EdgeStepSuspended      = "suspended"
	EdgeStepAccess         = "access"
	EdgeStepRateLimit      = "rate_limit"
	EdgeStepHTTPSRedirect  = "https_redirect"
	EdgeStepCORS           = "cors"
	EdgeStepPrefixRedirect = "prefix_redirect"
	EdgeStepEncodedSlash   = "encoded_slash"
	EdgeStepSignature      = "signature"
	EdgeStepRule           = "rule"
	EdgeStepContent        = "content"
)

// EdgeCheckStep is one step of the edge's request pipeline.
type EdgeCheckStep struct {
	Step   string          `json:"step"`
	Result EdgeCheckResult `json:"result"`
	// Reason is a stable code, for refusals the one the edge answers with.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// EdgeCheckRule is the path rule that matched.
type EdgeCheckRule struct {
	Index int    `json:"index"` // in the service's rules
	Name  string `json:"name"`
}

// EdgeCheckCacheMode says how the edge gets the content.
type EdgeCheckCacheMode string

const (
	EdgeCheckShare    EdgeCheckCacheMode = "share"    // a file of its share folder
	EdgeCheckUncached EdgeCheckCacheMode = "uncached" // the service has no cache policy
	EdgeCheckBypass   EdgeCheckCacheMode = "bypass"   // a path rule keeps it out of the cache
	EdgeCheckCached   EdgeCheckCacheMode = "cache"
)

// EdgeCheckCache is the cache decision.
type EdgeCheckCache struct {
	Mode EdgeCheckCacheMode `json:"mode"`
	// TTLSeconds is how long a complete answer stays fresh and TTLFrom who
	// says so: "rule", "service" (cache.override_origin) or "origin", where
	// TTLSeconds applies when the origin names no time. The origin's
	// no-store and private always win.
	TTLSeconds int    `json:"ttl_seconds,omitempty"`
	TTLFrom    string `json:"ttl_from,omitempty"`
	// Seconds that "not found" answers and permanent redirects are kept.
	NotFoundTTLSeconds int `json:"not_found_ttl_seconds,omitempty"`
	RedirectTTLSeconds int `json:"redirect_ttl_seconds,omitempty"`
}

// EdgeCheck is the answer (eridian.edge_check/v1).
type EdgeCheck struct {
	Schema    string `json:"schema"`
	ServiceID string `json:"service_id"`
	DraftID   string `json:"draft_id,omitempty"`
	Revision  uint64 `json:"revision"` // of the service checked; a draft's next revision
	// Status is the expected status; 200 stands for the content, if it
	// exists. 0: this service does not answer the URL.
	Status int `json:"status"`
	// Complete is false when a step was not checked: the edge may refuse
	// the request there.
	Complete bool            `json:"complete"`
	Location string          `json:"location,omitempty"`
	Steps    []EdgeCheckStep `json:"steps"`
	Rule     *EdgeCheckRule  `json:"rule,omitempty"`
	Cache    *EdgeCheckCache `json:"cache,omitempty"` // when content is reached
	// Headers are the response headers the edge itself decides.
	Headers []HeaderValue `json:"headers"`
	Notes   []string      `json:"notes"`
}
