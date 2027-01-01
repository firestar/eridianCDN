package publish

import (
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/urlsign"
)

// The request pipeline of an edge (docs/edge-features-contract.md section 3).
// Edge.serve runs the steps in order; each feature implements its step in
// its own file and compiles its settings once per snapshot (compileEdge).
// A step for a service without the feature must cost next to nothing: no
// allocation, no copy, the writer unchanged.

// reqState is what the steps know about one request.
type reqState struct {
	edge *Edge
	kind apiv1.ListenerKind
	host string // request host without port, lowercase
	rt   *route // rt.svc, rt.rules (compiled settings)
	// query is the raw query for the cache key, rules and the origin:
	// checkSignature takes the signature parameters out. rawQuery is as
	// received, for redirects within the same service only.
	query, rawQuery string
	expires         time.Time     // zero: the request is not signed
	rule            *compiledRule // nil: none matched
	reason          string        // why the request was refused, for the log
	rec             *logRecord    // nil: logging off
	// relayed: the answer comes from the origin, also when it is an error,
	// and not from the edge. Set before its status is written.
	relayed bool

	client netip.Addr // see clientAddr
}

// clientAddr is the address the request came from, IPv4 also when it
// arrived as IPv4-in-IPv6; invalid when unknown. X-Forwarded-For is never
// looked at.
func (st *reqState) clientAddr(r *http.Request) netip.Addr {
	if !st.client.IsValid() {
		if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
			st.client = ap.Addr().Unmap().WithZone("")
		}
	}
	return st.client
}

// edgeRules are a service's edge settings, compiled when the snapshot
// arrives. A feature that is not used has its zero value.
type edgeRules struct {
	guards      []string // guarded prefixes, folded (foldPath)
	signing     *signingRules
	access      *accessSet
	rate        *rateRule
	headers     *headerPlan
	cors        *corsPlan
	compression *compressionPlan
	rules       []compiledRule
	log         *logPlan
}

// compileEdge compiles sv's edge settings. An error in a protecting setting
// makes the edge refuse the service (503); in another one the feature is
// off and the error is only logged by the caller (warn).
func compileEdge(sv *apiv1.NodeService, warn func(error)) (*edgeRules, error) {
	er := &edgeRules{}
	for _, p := range sv.GuardedPrefixes {
		er.guards = append(er.guards, foldPath(p))
	}
	// A protection that is named but not there was lost on the way.
	for _, f := range sv.Requires {
		if f == apiv1.FeatureSignedURLs && sv.SignedURLs == nil || f == apiv1.FeatureAccessRules && !sv.Access.IPs() ||
			f == apiv1.FeatureCountryRules && !sv.Access.Countries() || f == apiv1.FeatureGuardedPrefixes && len(sv.GuardedPrefixes) == 0 {
			return nil, errors.New("requires " + string(f) + " without its settings")
		}
	}
	var err error
	if err = compileSite(sv); err != nil {
		return nil, err
	}
	if er.signing, err = compileSigning(sv); err != nil {
		return nil, err
	}
	if er.access, err = compileAccess(sv); err != nil {
		return nil, err
	}
	optional := func(err error) {
		if err != nil {
			warn(err)
		}
	}
	er.rate, err = compileRate(sv)
	optional(err)
	er.headers, err = compileHeaders(sv)
	optional(err)
	er.cors, err = compileCORS(sv)
	optional(err)
	er.compression, err = compileCompression(sv)
	optional(err)
	er.rules, err = compileRules(sv)
	optional(err)
	er.log, err = compileLog(sv)
	optional(err)
	return er, nil
}

// has reports whether this edge has feature f.
func (e *Edge) has(f apiv1.EdgeFeature) bool {
	built := e.Features
	if built == nil {
		built = builtFeatures
	}
	for _, x := range built {
		if x == f {
			return true
		}
	}
	return false
}

// protectable says why this edge cannot protect sv ("" = it can): a
// protecting feature it does not have or know, settings it cannot read, keys
// or a country database it does not hold yet.
func (e *Edge) protectable(rt *route) string {
	for _, f := range rt.needs {
		if !e.has(f) {
			return "this edge does not support " + string(f)
		}
	}
	if rt.broken != "" {
		return rt.broken
	}
	if rt.svc.SignedURLs != nil {
		if reason := e.signingReady(rt); reason != "" {
			return reason
		}
	}
	if rt.svc.Access != nil {
		return e.accessReady(rt)
	}
	return ""
}

// Report is the edge object of heartbeats (contract v47).
func (e *Edge) Report() *apiv1.EdgeReport {
	rep := &apiv1.EdgeReport{Features: e.Features, LogDropped: e.logDropped()}
	if rep.Features == nil {
		rep.Features = BuiltFeatures()
	}
	if e.Countries != nil {
		rep.GeoIPSHA256 = e.Countries.SHA256()
	}
	return rep
}

// refuse answers 403 with a stable reason. The path or content is never
// named.
func (e *Edge) refuse(w http.ResponseWriter, st *reqState, reason, msg string) {
	st.reason = reason
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusForbidden, apiv1.ErrorEnvelope{Schema: apiv1.SchemaError, Error: &apiv1.Error{
		Code: apiv1.CodePermissionDenied, Message: msg, Details: map[string]string{"reason": reason}}})
}

// Refusal reasons of the pipeline itself.
const (
	reasonPathProtected = "path_protected"
	reasonEncodedSlash  = "encoded_slash"
	reasonDotSegment    = "dot_segment"
)

// checkMethod answers methods edges do not serve (steps 6 and, for a
// site, 6a).
func checkMethod(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	if isSite(&st.rt.svc) {
		return checkSiteMethod(w, r, st)
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead || (st.rt.rules.cors != nil && isPreflight(r)) {
		return false
	}
	st.reason = "method"
	w.Header().Set("Allow", "GET, HEAD")
	writeStatus(w, http.StatusMethodNotAllowed, apiv1.CodeInvalidArgument, "only GET and HEAD are allowed")
	return true
}

// checkEncodedSlash refuses, on a service with signed URLs, a path that a
// link does not cover for certain. "/a%2Fb" and "/a/b" are two objects of an
// upstream origin but one decoded path, which is what a link signs: one
// signature would open both. "/a/..;/b" is below the folder "/a/" here, but
// some servers read it as "/b".
func (e *Edge) checkEncodedSlash(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	switch {
	case st.rt.svc.SignedURLs == nil:
		return false
	case encodedSlash(r.URL):
		e.refuse(w, st, reasonEncodedSlash, "this service does not accept paths with an encoded slash")
		return true
	case urlsign.HasDotSegment(r.URL.Path):
		e.refuse(w, st, reasonDotSegment, "this service does not accept paths with a segment that servers may read as . or ..")
		return true
	}
	return false
}

// encodedSlash reports whether u's path has a slash as %2F.
func encodedSlash(u *url.URL) bool {
	esc := u.EscapedPath()
	return strings.Contains(esc, "%2F") || strings.Contains(esc, "%2f")
}

// ---- writers ----

// hookWriter calls before once, with the status, right before the header is
// written. It keeps the ReadFrom of the writer below, so files still go out
// with sendfile. Features that change or read the final headers use it.
type hookWriter struct {
	http.ResponseWriter
	before func(h http.Header, status int)
	done   bool
}

func (w *hookWriter) fire(status int) {
	if !w.done {
		w.done = true
		w.before(w.Header(), status)
	}
}

func (w *hookWriter) WriteHeader(status int) {
	if status >= 200 {
		w.fire(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *hookWriter) Write(p []byte) (int, error) {
	w.fire(http.StatusOK)
	return w.ResponseWriter.Write(p)
}

func (w *hookWriter) ReadFrom(r io.Reader) (int64, error) {
	w.fire(http.StatusOK)
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(struct{ io.Writer }{w.ResponseWriter}, r)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *hookWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ---- content ----

// entity is a complete body on disk about to be sent: a share file or a
// cache entry. Its headers are already in the response.
type entity struct {
	file *os.File
	// name gives the content type when the headers have none ("" for cache
	// entries, which always have one).
	name string
	mod  time.Time // Last-Modified; zero: none
	size int64
	// path is the share file's path; body the cache entry's body file,
	// which has a new name for every stored body. One of them is set.
	path, body string
}

// identity is a string that changes with every new body, for variants made
// from it.
func (ent *entity) identity() string {
	if ent.body != "" {
		return "cache\x00" + ent.body
	}
	return "share\x00" + ent.path + "\x00" + strconv.FormatInt(ent.size, 16) + "\x00" + strconv.FormatInt(ent.mod.UnixNano(), 16)
}

// writeEntity sends ent: a variant of it or the body decoded when the
// client needs one (compress.go), otherwise the body as it is, with ranges
// and conditional requests.
func (e *Edge) writeEntity(w http.ResponseWriter, r *http.Request, st *reqState, ent *entity) {
	if e.writeVariant(w, r, st, ent) {
		return
	}
	http.ServeContent(w, r, ent.name, ent.mod, ent.file)
}

var errEdgeSettings = errors.New("this edge cannot read the service's settings")
