package publish

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/inventory"
)

// Snapshots is the node's applied cluster state (control.Agent).
type Snapshots interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
}

// LocalShares is the node's view of its share folders (shares.Node): the
// membership as applied, with the folder it accepted, and its state.
type LocalShares interface {
	Share(id string) (apiv1.NodeShare, apiv1.MemberState, bool)
}

// RetryAfter is sent with 503 answers (seconds).
const RetryAfter = "30"

// Edge serves the published services in the node's snapshot. Content
// comes only from the node's accepted share folders, confined to each
// service's origin folder (os.Root: no "..", no symlink escapes). Nothing
// is served unless the node is approved, its delivery is active and not
// in maintenance (a drain or maintenance takes effect for new requests
// after a short grace, see Grace), and its last controller contact is
// younger than the service's policy TTL.
type Edge struct {
	Snapshots Snapshots
	// Shares resolves share folders; nil serves nothing (an edge without
	// the agent role has no replicas).
	Shares LocalShares
	// LastContact is the last controller response, kept across restarts
	// (control.Agent.Status); zero (unknown) falls back to the snapshot's
	// generated_at, which is not trusted when it is in the future.
	LastContact func() time.Time
	// Grace reports that a drain or maintenance has only just arrived
	// (control.Agent.InDrainGrace): new requests are still served, because
	// lookups may have sent clients here before they knew, while
	// ServiceStatus already says not serving. nil: refuse at once.
	Grace func() bool
	// Proxy serves proxy-origin services (card 26); nil: they answer 503.
	Proxy *Proxy
	// HTTPSPort is the port redirect_http sends clients to (card 27); 0 or
	// 443 leaves it out of the URL.
	HTTPSPort int
	// AltSvc, when set, is the Alt-Svc value advertising the edge's HTTP/3
	// listener on HTTPS responses of http3 services (card 27).
	AltSvc string
	// Features replaces the edge features of this build (tests); nil:
	// BuiltFeatures().
	Features []apiv1.EdgeFeature
	// Keys holds the signing keys of services with signed URLs and Countries
	// the country database for country rules (contract v47); nil: none, and
	// such services answer 503.
	Keys URLKeys
	// Logs writes the access logs of services that have them on (contract
	// v47); nil: none are written.
	Logs      *AccessLogs
	Countries CountryDB
	Now       func() time.Time
	Log       *slog.Logger

	limits   rateLimiter // ratelimit.go
	inFlight atomic.Int64
	// livePort overrides HTTPSPort/AltSvc's port when set (card ST3
	// edge.public_https_port, applied live).
	livePort atomic.Int64
	mu       sync.Mutex
	tbl      *table

	umu   sync.Mutex
	usage map[string]*usageCounter // by service ID, since process start

	// errors and latencyMicros meter served requests (card 35).
	errors, latencyMicros atomic.Uint64
	// latencyHist counts finished requests per apiv1.LatencyBoundsMs slot
	// plus overflow (v25 console p95).
	latencyHist [latencySlots]atomic.Uint64
}

// InFlight counts published-content requests being served (reported in
// heartbeats so draining completes).
func (e *Edge) InFlight() int64 { return e.inFlight.Load() }

type route struct {
	svc   apiv1.NodeService // never changed: requests share it
	excl  *apiv1.ExclusionSet
	needs []apiv1.EdgeFeature // protecting features svc needs
	rules *edgeRules          // compiled edge settings
	// broken says that a protecting setting cannot be enforced; the service
	// then answers 503 instead of leaving its paths to another one.
	broken string
}

type table struct {
	revision  uint64
	generated time.Time
	hosts     map[string][]*route // longest path prefix first
	byID      map[string]*route
}

func (e *Edge) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Edge) log() *slog.Logger {
	if e.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return e.Log
}

// tableFor returns the routing table for snap, rebuilt when its revision
// or generation time changes (a restored controller may reuse a revision).
func (e *Edge) tableFor(snap *apiv1.ClusterSnapshot) *table {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.tbl != nil && e.tbl.revision == snap.Revision && e.tbl.generated.Equal(snap.GeneratedAt) {
		return e.tbl
	}
	t := &table{revision: snap.Revision, generated: snap.GeneratedAt, hosts: map[string][]*route{}, byID: map[string]*route{}}
	for _, sv := range snap.Services {
		rt := &route{svc: sv, needs: sv.Needs()}
		for _, sh := range snap.Shares {
			if sh.ShareID == sv.ShareID {
				ex, err := apiv1.CompileExclusions(sh.Policy.Exclusions)
				if err != nil {
					// Fail closed: a share whose exclusions cannot be
					// enforced is not served.
					rt = nil
				} else {
					rt.excl = ex
				}
			}
		}
		if rt == nil {
			e.log().Warn("not serving service: share exclusions invalid", "service", sv.ServiceID)
			continue
		}
		rules, err := compileEdge(&rt.svc, func(err error) {
			e.log().Warn("edge setting ignored", "service", sv.ServiceID, "err", err)
		})
		if err != nil {
			e.log().Warn("not serving service: a protecting setting is invalid", "service", sv.ServiceID, "err", err)
			rules, rt.broken = &edgeRules{}, errEdgeSettings.Error()
			for _, p := range sv.GuardedPrefixes {
				rules.guards = append(rules.guards, foldPath(p))
			}
		}
		rt.rules = rules
		t.byID[sv.ServiceID] = rt
		for _, d := range sv.Domains {
			t.hosts[d] = append(t.hosts[d], rt)
		}
		// The edge's own host names under zone routes (card 13): only
		// the hosts the controller listed for this node are accepted, so a
		// lookup can only send clients to edges authorized for the service.
		for _, h := range sv.EdgeHosts {
			if !slices.Contains(sv.Domains, h) {
				t.hosts[h] = append(t.hosts[h], rt)
			}
		}
	}
	for _, rs := range t.hosts {
		slices.SortStableFunc(rs, func(a, b *route) int { return len(b.svc.PathPrefix) - len(a.svc.PathPrefix) })
	}
	e.tbl = t
	return t
}

// requestHost is the Host header without port, lowercased, no trailing dot.
func requestHost(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return apiv1.NormalizeDomain(h)
}

func writeStatus(w http.ResponseWriter, status int, code apiv1.Code, msg string) {
	httpapi.WriteJSON(w, status, apiv1.ErrorEnvelope{Schema: apiv1.SchemaError, Error: &apiv1.Error{Code: code, Message: msg}})
}

func notFound(w http.ResponseWriter) {
	writeStatus(w, http.StatusNotFound, apiv1.CodeNotFound, "not found")
}

func unavailable(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", RetryAfter)
	writeStatus(w, http.StatusServiceUnavailable, apiv1.CodeUnavailable, msg)
}

// gate applies the delivery gates to sv on this node: approved, not in
// maintenance, delivery active, controller contact within the policy TTL,
// every protection the service needs at hand, share folder active or
// paused. It returns the folder, or why rt's service is not served ("" =
// served). Suspension is checked by callers first. grace lets a drain or
// maintenance that has only just arrived pass (Edge.Grace); hold, approval,
// the policy TTL and protection never wait.
func (e *Edge) gate(snap *apiv1.ClusterSnapshot, rt *route, grace bool) (apiv1.NodeShare, string) {
	n, sv := &snap.Node, &rt.svc
	switch {
	case n.Membership != apiv1.MembershipApproved:
		return apiv1.NodeShare{}, "this node is not approved"
	case grace && !n.Serving() && n.Delivery != apiv1.DeliveryHeld && e.Grace != nil && e.Grace():
	case n.Maintenance:
		return apiv1.NodeShare{}, "this node is in maintenance"
	case n.Delivery == apiv1.DeliveryHeld:
		return apiv1.NodeShare{}, "delivery is held on this node"
	case n.Delivery != apiv1.DeliveryActive:
		return apiv1.NodeShare{}, "this node is draining"
	}
	now, fresh := e.now(), time.Time{}
	if e.LastContact != nil {
		fresh = e.LastContact()
	}
	future := false
	if fresh.IsZero() {
		fresh = snap.GeneratedAt
		future = fresh.After(now)
	}
	if future || now.Sub(fresh) > time.Duration(sv.PolicyTTLSeconds)*time.Second {
		return apiv1.NodeShare{}, "publication policy is stale: no controller contact within the policy lifetime"
	}
	if len(rt.needs) > 0 || rt.broken != "" {
		if reason := e.protectable(rt); reason != "" {
			return apiv1.NodeShare{}, reason
		}
	}
	if sv.OriginKind == apiv1.OriginProxy {
		// Proxy origins need no local share folder (card 26).
		if e.Proxy == nil {
			return apiv1.NodeShare{}, "proxy origins are not enabled on this edge"
		}
		return apiv1.NodeShare{}, ""
	}
	if e.Shares == nil {
		return apiv1.NodeShare{}, "content is not available on this node"
	}
	sh, state, ok := e.Shares.Share(sv.ShareID)
	if !ok || (state != apiv1.MemberActive && state != apiv1.MemberPaused) {
		return apiv1.NodeShare{}, "content is not available on this node"
	}
	return sh, ""
}

// ServiceStatus reports whether this edge serves service id right now and
// otherwise why (card 13: lookups route only to serving edges). A
// suspended service is reported as not served.
func (e *Edge) ServiceStatus(id string) (bool, string) {
	snap, ok := e.Snapshots.Snapshot()
	if !ok {
		return false, "no cluster snapshot yet"
	}
	for i := range snap.Services {
		sv := &snap.Services[i]
		if sv.ServiceID != id {
			continue
		}
		if sv.Suspended != "" {
			return false, "this service is suspended"
		}
		rt := e.tableFor(&snap).byID[id]
		if rt == nil {
			return false, "the share's exclusions are invalid"
		}
		_, reason := e.gate(&snap, rt, false)
		return reason == "", reason
	}
	return false, "service is not delivered to this node"
}

// BytesServed is the total response body bytes served since start.
func (e *Edge) BytesServed() uint64 {
	e.umu.Lock()
	defer e.umu.Unlock()
	var n uint64
	for _, c := range e.usage {
		n += c.bytes.Load()
	}
	return n
}

// Handler serves published content arriving on listener kind.
func (e *Edge) Handler(kind apiv1.ListenerKind) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.serve(kind, w, r) })
}

func (e *Edge) serve(kind apiv1.ListenerKind, w http.ResponseWriter, r *http.Request) {
	snap, ok := e.Snapshots.Snapshot()
	if !ok {
		writeStatus(w, http.StatusNotFound, apiv1.CodeNotFound, "no published service for this host")
		return
	}
	host := requestHost(r.Host)
	if r.TLS != nil && r.TLS.ServerName != "" && apiv1.NormalizeDomain(r.TLS.ServerName) != host {
		writeStatus(w, http.StatusMisdirectedRequest, apiv1.CodeInvalidArgument, "Host does not match the TLS server name")
		return
	}
	if kind == apiv1.ListenerHTTP && strings.HasPrefix(r.URL.Path, apiv1.ACMEChallengePath) {
		// ACME HTTP-01 (card 27): pending challenges of the domains this
		// edge serves are answered before any routing or redirect; other
		// paths fall through (e.g. an external ACME client's webroot).
		token := r.URL.Path[len(apiv1.ACMEChallengePath):]
		for _, c := range snap.Challenges {
			if c.Domain == host && c.Token == token && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Cache-Control", "no-store")
				io.WriteString(w, c.KeyAuthorization)
				return
			}
		}
	}
	var (
		rt       *route
		redirect bool
	)
	for _, x := range e.tableFor(&snap).hosts[host] {
		if !x.svc.Binds(kind) {
			continue
		}
		if strings.HasPrefix(r.URL.Path, x.svc.PathPrefix) {
			rt = x
			break
		}
		if r.URL.Path+"/" == x.svc.PathPrefix {
			rt, redirect = x, true
			break
		}
	}
	if rt == nil {
		writeStatus(w, http.StatusNotFound, apiv1.CodeNotFound, "no published service for this host")
		return
	}
	// The steps of the edge features, in order; see pipeline.go.
	st := &reqState{edge: e, kind: kind, host: host, rt: rt, query: r.URL.RawQuery, rawQuery: r.URL.RawQuery}
	if guards(rt.rules.guards, r.URL.Path) {
		// The path belongs to a protected service that this edge does not
		// have, or not on this listener. The one that would answer instead
		// must not.
		e.refuse(w, st, reasonPathProtected, "this path belongs to a protected service that is not available here")
		return
	}
	w, logged := e.startLog(w, r, st)
	if logged != nil {
		defer logged()
	}
	w = e.wrapHeaders(w, r, st)
	if checkMethod(w, r, st) {
		return
	}
	if rt.svc.Suspended != "" {
		st.reason = string(rt.svc.Suspended)
		// The customer is suspended (operator or quota): refuse with a
		// stable reason, never fall through to another service.
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusForbidden, apiv1.ErrorEnvelope{Schema: apiv1.SchemaError, Error: &apiv1.Error{
			Code: apiv1.CodePermissionDenied, Message: "this service is suspended",
			Details: map[string]string{"reason": string(rt.svc.Suspended)}}})
		return
	}
	sh, reason := e.gate(&snap, rt, true)
	if reason != "" {
		st.reason = "not_serving"
		unavailable(w, reason)
		return
	}
	if e.checkAccess(w, r, st) || e.checkRate(w, r, st) {
		return
	}
	e.inFlight.Add(1)
	defer e.inFlight.Add(-1)
	start := time.Now() // monotonic
	// Refused requests are neither usage of the customer nor telemetry:
	// count is called once nothing can refuse this one any more.
	var cw *countingWriter
	count := func() {
		if cw != nil {
			return // a site's OPTIONS counted before the preflight step
		}
		uc := e.counter(rt.svc.ServiceID)
		uc.requests.Add(1)
		cw = &countingWriter{ResponseWriter: w, n: &uc.bytes}
		w = cw
	}
	defer func() {
		if cw != nil {
			e.served(cw, start)
		}
	}()
	if tl := rt.svc.TLS; tl != nil {
		httpsPort, altSvc := e.publicPorts()
		if kind == apiv1.ListenerHTTP && tl.RedirectHTTP {
			count()
			// HTTPS redirect (card 27): same host, path and query.
			target := "https://" + host
			if httpsPort != 0 && httpsPort != 443 {
				target += ":" + strconv.Itoa(httpsPort)
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, target+r.URL.RequestURI(), http.StatusPermanentRedirect)
			return
		}
		if kind == apiv1.ListenerHTTPS && tl.HTTP3 && altSvc != "" {
			w.Header().Set("Alt-Svc", altSvc)
		}
	}
	if r.Method == http.MethodOptions {
		count()
	}
	if e.preflight(w, r, st) {
		return
	}
	if redirect {
		count()
		target := rt.svc.PathPrefix
		if st.rawQuery != "" {
			target += "?" + st.rawQuery
		}
		http.Redirect(w, r, target, http.StatusPermanentRedirect)
		return
	}
	if e.checkEncodedSlash(w, r, st) || e.checkSignature(w, r, st) {
		return
	}
	count()
	if e.applyRule(w, r, st) {
		return
	}
	if rt.svc.OriginKind == apiv1.OriginProxy {
		e.Proxy.serve(w, r, st, r.URL.Path[len(rt.svc.PathPrefix):])
		return
	}
	e.serveFile(w, r, st, sh.Path, r.URL.Path[len(rt.svc.PathPrefix):])
}

// hidden reports names that are never served: in-progress transfers and
// Eridian's own files (case-insensitive, for Windows).
func hidden(seg string) bool { return inventory.IsInternalName(seg) }

// excluded checks share exclusions; on Windows also the lowercase form,
// since the file system matches names case-insensitively.
func excluded(ex *apiv1.ExclusionSet, rel string, dir bool) bool {
	if ex.Excluded(rel, dir) {
		return true
	}
	return runtime.GOOS == "windows" && ex.Excluded(strings.ToLower(rel), dir)
}

// plainPath reports whether every component of rel exists inside root and
// none is a symbolic link. Links are refused (fail closed) so a link can
// never expose an excluded, hidden or out-of-origin file; os.Root already
// keeps everything inside the origin folder.
func plainPath(root *os.Root, rel string) bool {
	segs := strings.Split(rel, "/")
	for k := 1; k <= len(segs); k++ {
		fi, err := root.Lstat(filepath.FromSlash(strings.Join(segs[:k], "/")))
		if err != nil || fi.Mode()&fs.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// serveFile serves rel (URL-decoded, relative to the service prefix) from
// the origin folder inside folder.
func (e *Edge) serveFile(w http.ResponseWriter, r *http.Request, st *reqState, folder, rel string) {
	rt := st.rt
	wantDir := rel == "" || strings.HasSuffix(rel, "/")
	rel = strings.TrimSuffix(rel, "/")
	if rel != "" {
		if apiv1.ValidatePath(rel) != nil {
			notFound(w)
			return
		}
		for _, seg := range strings.Split(rel, "/") {
			if hidden(seg) {
				notFound(w)
				return
			}
		}
	}
	base, origin := folder, rt.svc.OriginPath
	if rt.svc.OriginPath != "" {
		base = filepath.Join(folder, filepath.FromSlash(rt.svc.OriginPath))
	}
	// The origin subfolder itself must not be a link either.
	if rt.svc.OriginPath != "" {
		fr, err := os.OpenRoot(folder)
		if err != nil {
			e.log().Warn("cannot open share folder", "service", rt.svc.ServiceID, "err", err)
			unavailable(w, "content is not available on this node")
			return
		}
		var ok bool
		origin, ok = realNames(fr, rt.svc.OriginPath)
		fr.Close()
		if !ok {
			notFound(w)
			return
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && rt.svc.OriginPath != "" {
			notFound(w)
			return
		}
		e.log().Warn("cannot open published folder", "service", rt.svc.ServiceID, "err", err)
		unavailable(w, "content is not available on this node")
		return
	}
	defer root.Close()
	name := "."
	if rel != "" {
		// From here on rel has the names of the files themselves (Windows),
		// for the exclusions.
		var ok bool
		if rel, ok = realNames(root, rel); !ok {
			notFound(w)
			return
		}
		name = filepath.FromSlash(rel)
	}
	shareRel := path.Join(origin, rel)
	f, err := root.Open(name)
	if err != nil {
		notFound(w)
		return
	}
	defer func() { f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		notFound(w)
		return
	}
	if fi.IsDir() {
		if shareRel != "" && excluded(rt.excl, shareRel, true) {
			notFound(w)
			return
		}
		if !wantDir {
			target := r.URL.Path + "/"
			if st.rawQuery != "" {
				target += "?" + st.rawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		if rt.svc.IndexDocument == "" {
			notFound(w)
			return
		}
		f.Close()
		idx, ok := realNames(root, path.Join(rel, rt.svc.IndexDocument))
		if !ok {
			notFound(w)
			return
		}
		shareRel = path.Join(origin, idx)
		if f, err = root.Open(filepath.FromSlash(idx)); err != nil {
			notFound(w)
			return
		}
		if fi, err = f.Stat(); err != nil {
			notFound(w)
			return
		}
	} else if wantDir {
		notFound(w)
		return
	}
	if !fi.Mode().IsRegular() || excluded(rt.excl, shareRel, false) {
		notFound(w)
		return
	}
	h := w.Header()
	h.Set("ETag", `"`+strconv.FormatInt(fi.Size(), 16)+"-"+strconv.FormatInt(fi.ModTime().UnixNano(), 16)+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	e.writeEntity(w, r, st, &entity{file: f, name: fi.Name(), mod: fi.ModTime(), size: fi.Size(), path: f.Name()})
}
