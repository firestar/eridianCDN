package routing

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

// Route traces (card 17). The controller signs a short-lived token with
// the cluster CA key naming one host and request URI; a lookup that
// verifies it against its pinned CA answers that request as usual but
// returns its decision (eridian.route_trace/v1) as the body. Without a
// valid token nothing changes, so clients cannot learn edge state.

const (
	traceTokenPrefix = "mrt1"
	traceDomain      = "eridian-trace/v1\n"
	// TraceTokenTTL is how long a token is accepted.
	TraceTokenTTL = time.Minute
)

type traceClaims struct {
	Host string `json:"h"`
	URI  string `json:"u"`
	Exp  int64  `json:"e"`
	// Sim is a failure simulation (card 29) applied to this request only.
	Sim *simClaims `json:"s,omitempty"`
	// List asks for the route's entries below the request path instead
	// of a decision (eridian.route_files/v1).
	List bool `json:"l,omitempty"`
	// Preview is the hex SHA-256 of a POSTed eridian.route_preview_request/v1
	// body: the lookup replays that burst dry (card PG1, preview.go).
	Preview string `json:"pv,omitempty"`
	// Client is the network the traced request's client is treated as
	// (card PD3 gap: "public" or "internal"; empty: by address).
	Client apiv1.ClientNetwork `json:"cn,omitempty"`
	// Geo stands in for the client of a global zone (contract v44): an
	// address to locate or coordinates. Its IP also classifies the
	// client's network unless Client is set.
	Geo *geoClaims `json:"g,omitempty"`
}

// simClaims fail edges for one traced request: Offline edges answer no
// probes, Stale edges' indexes expired, SiteDown fails the route's own
// site. Version 2 (card PG2, apiv1.RouteSimVersion) adds Sites: every
// edge of these sites is offline. A lookup echoes the version it applied
// in RouteTrace.sim_version; one that predates V ignores Sites and echoes
// nothing, so the controller refuses combined simulations it would not
// honor.
type simClaims struct {
	V        int      `json:"v,omitempty"`
	Offline  []string `json:"o,omitempty"`
	Stale    []string `json:"x,omitempty"`
	SiteDown bool     `json:"d,omitempty"`
	Sites    []string `json:"ds,omitempty"`
}

func (s *simClaims) offline(node, site, routeSite string) bool {
	return s != nil && (slices.Contains(s.Offline, node) || (s.SiteDown && site == routeSite) || slices.Contains(s.Sites, site))
}

func (s *simClaims) stale(node string) bool { return s != nil && slices.Contains(s.Stale, node) }

// version is the claim version this lookup applies for s (0: none or a
// card-29 claim without a version).
func (s *simClaims) version() int {
	if s == nil || s.V <= 0 {
		return 0
	}
	return min(s.V, apiv1.RouteSimVersion)
}

func traceDigest(payload []byte) []byte {
	sum := sha256.Sum256(append([]byte(traceDomain), payload...))
	return sum[:]
}

// TraceToken signs a trace token for host and requestURI (path and query
// as sent, url.URL.RequestURI) with the cluster CA key.
func TraceToken(ca crypto.Signer, host, requestURI string, now time.Time) (string, error) {
	return signClaims(ca, traceClaims{Host: host, URI: requestURI}, now)
}

// signClaims signs c (host normalized, expiry set) with the cluster CA key.
func signClaims(ca crypto.Signer, c traceClaims, now time.Time) (string, error) {
	c.Host, c.Exp = apiv1.NormalizeDomain(c.Host), now.Add(TraceTokenTTL).Unix()
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sig, err := ca.Sign(rand.Reader, traceDigest(payload), crypto.SHA256)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	return traceTokenPrefix + "." + enc.EncodeToString(payload) + "." + enc.EncodeToString(sig), nil
}

// verifyTraceToken reports whether tok is a current token from ca for
// host and requestURI.
func verifyTraceToken(ca *x509.Certificate, tok, host, requestURI string, now time.Time) bool {
	_, ok := parseTraceToken(ca, tok, host, requestURI, now)
	return ok
}

// parseTraceToken verifies tok like verifyTraceToken and returns its
// claims.
func parseTraceToken(ca *x509.Certificate, tok, host, requestURI string, now time.Time) (traceClaims, bool) {
	var c traceClaims
	if ca == nil || len(tok) > 4096 {
		return c, false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != traceTokenPrefix {
		return c, false
	}
	enc := base64.RawURLEncoding
	payload, err1 := enc.DecodeString(parts[1])
	sig, err2 := enc.DecodeString(parts[2])
	pub, ok := ca.PublicKey.(*ecdsa.PublicKey)
	if err1 != nil || err2 != nil || !ok || !ecdsa.VerifyASN1(pub, traceDigest(payload), sig) {
		return c, false
	}
	if json.Unmarshal(payload, &c) != nil {
		return c, false
	}
	exp := time.Unix(c.Exp, 0)
	return c, c.Host == host && c.URI == requestURI && now.Before(exp) && exp.Sub(now) <= apiv1.MaxTraceTokenTTL
}

// traceRec collects a lookup's decision for one traced request.
type traceRec struct {
	t   apiv1.RouteTrace
	sim *simClaims
	pv  *previewRun // route preview (card PG1): drains and a private pick
	// client overrides the client's network (card PD3 gap; empty: by
	// the request's address).
	client apiv1.ClientNetwork
	// geo stands in for the client's address or location (contract v44).
	geo *geoClaims
}

// publicClient reports whether r's client is treated as on a public
// network (card PD3): by address, unless a traced request names its
// network; a trace records the network applied.
func (tr *traceRec) publicClient(r *http.Request) bool {
	var want apiv1.ClientNetwork
	if tr != nil && tr.client.Valid() {
		want = tr.client
	}
	cn := apiv1.ClientNetworkOf(want, tr.clientAddr(r))
	if tr != nil {
		tr.t.ClientNetwork = cn
	}
	return cn == apiv1.ClientNetworkPublic
}

// simulation is the request's failure simulation (nil: none or untraced).
func (tr *traceRec) simulation() *simClaims {
	if tr == nil {
		return nil
	}
	return tr.sim
}

func (tr *traceRec) route(rt *lroute) {
	if tr == nil {
		return
	}
	tr.t.RouteID, tr.t.RouteRevision, tr.t.ServiceID = rt.r.RouteID, rt.r.Revision, rt.r.ServiceID
	tr.t.ShareID, tr.t.Strategy = rt.r.ShareID, rt.r.Strategy
}

// selected marks node as the choice and lists the edges of the zones not
// consulted (the fallback site after a local choice).
func (tr *traceRec) selected(node string, fallback bool, rt *lroute, unused []string) {
	tr.t.SelectedNodeID, tr.t.Fallback = node, fallback
	for i := range tr.t.Candidates {
		if c := &tr.t.Candidates[i]; c.NodeID == node && c.Eligible {
			c.Selected = true
		}
	}
	for _, zone := range unused {
		for _, e := range rt.r.Edges {
			if e.SiteID == zone {
				tr.t.Candidates = append(tr.t.Candidates, apiv1.RouteCandidate{NodeID: e.NodeID, SiteID: e.SiteID, Host: e.Host,
					Fallback: true, State: e.State, IndexAgeMS: -1, HealthAgeMS: -1, Reason: apiv1.RejectFallbackNotNeeded})
			}
		}
	}
}

// traceWriter captures the normal answer (status, headers, error message)
// so the trace can replace its body.
type traceWriter struct {
	w      http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (t *traceWriter) Header() http.Header { return t.w.Header() }

func (t *traceWriter) WriteHeader(code int) {
	if t.status == 0 {
		t.status = code
	}
}

func (t *traceWriter) Write(b []byte) (int, error) {
	if t.status == 0 {
		t.status = http.StatusOK
	}
	if t.body.Len() < 64<<10 {
		t.body.Write(b)
	}
	return len(b), nil
}

// finish writes the trace with the captured status and headers.
func (t *traceWriter) finish(tr *traceRec) {
	if t.status == 0 {
		t.status = http.StatusOK
	}
	tr.t.Status = t.status
	tr.t.Location = t.w.Header().Get("Location")
	var env apiv1.ErrorEnvelope
	if json.Unmarshal(t.body.Bytes(), &env) == nil && env.Error != nil {
		tr.t.Message = env.Error.Message
		if r := env.Error.Details["reason"]; r != "" {
			tr.t.Message += " (" + r + ")"
		}
	}
	if tr.t.Candidates == nil {
		tr.t.Candidates = []apiv1.RouteCandidate{}
	}
	h := t.w.Header()
	h.Del("Content-Length")
	h.Set("Cache-Control", "no-store")
	httpapi.WriteJSON(t.w, t.status, tr.t)
}
func stateReason(s apiv1.TargetState) apiv1.RejectReason {
	switch s {
	case apiv1.TargetDraining:
		return apiv1.RejectDraining
	case apiv1.TargetMaintenance:
		return apiv1.RejectMaintenance
	}
	return apiv1.RejectHeld
}

func servingDetail(st apiv1.EdgeStatus, svc string) string {
	for _, s := range st.Services {
		if s.ServiceID == svc {
			return s.Reason
		}
	}
	return "the edge does not list this service yet"
}
