package routing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/inventory"
	"eridian/internal/transfer"
)

// Defaults for Lookup.
const (
	DefaultProbeEvery = 5 * time.Second
	DefaultHealthTTL  = 15 * time.Second
	DefaultSyncEvery  = 10 * time.Second
	DefaultIndexTTL   = 2 * time.Minute
	// RetryAfter is sent with 503 answers (seconds).
	RetryAfter = "5"
	// minWorkers and maxWorkers bound the probe and index sync pool.
	minWorkers = 8
	maxWorkers = 256
)

// probeWorkers sizes the probe and index sync pool for items tracked
// edges plus indexes (card 40): one worker per four items keeps every
// edge probed each ProbeEvery and every index synced each SyncEvery on
// links up to about 1 s round trip, so health never expires for lack of
// workers. A fixed pool of 8 let health expire across a lookup covering
// 500 edges at 200 ms (docs/fleet-scale.md).
func probeWorkers(items int) int { return min(max(items/4, minWorkers), maxWorkers) }

// Lookup is the lookup role (service "lookup.routing"): it keeps a local
// replica index and health view of the edges of its zone routes, pulled
// from the edges directly over the peer listener, and answers zone
// requests with a 307 redirect to a ready edge holding the file. It never
// proxies content, and keeps answering from its last snapshot while the
// controller is unreachable, up to each service's policy TTL.
//
// Answers: 307 to an edge; 404 when no route matches or no fresh index of
// a candidate edge lists the file (and every live edge's index is fresh);
// 503 when an edge holds it but none is ready, when no index is fresh
// yet, when a live edge's index is not current, or when the policy is
// stale; 403 for suspended customers; 405 for methods other than GET and
// HEAD; 421 when an HTTPS request's Host differs from its SNI name.
type Lookup struct {
	Snapshots Snapshots
	// LastContact is the last controller response, kept across restarts
	// (control.Agent.Status); zero (unknown) falls back to the snapshot's
	// generated_at, which is not trusted when it is in the future.
	LastContact func() time.Time
	Creds       transfer.Credentials
	// Reverse carries reversed links (card PD3): edges that dial this
	// node's peer listener because it cannot dial them. nil: none (such
	// edges have no path).
	Reverse *transfer.Reverse
	// IndexPath is the replica index database (<data_dir>/node/routing.db).
	IndexPath string
	// ProbeEvery is how often each edge's status is fetched; a status
	// older than HealthTTL makes the edge ineligible (health expiry).
	ProbeEvery time.Duration
	HealthTTL  time.Duration
	// SyncEvery is how often each edge's replica index is refreshed; an
	// index not confirmed for IndexTTL no longer counts (neither for
	// routing nor as proof that a file is absent).
	SyncEvery time.Duration
	IndexTTL  time.Duration
	Now       func() time.Time
	Log       *slog.Logger
	// Geo locates the clients of global zones (contract v44, geo.go); nil:
	// every global zone client is routed from the lookup's own site.
	Geo GeoLocator

	ready chan struct{}
	once  sync.Once
	ix    *replicaIndex

	mu     sync.Mutex
	edges  map[string]*edgeHealth // by node ID
	pairs  map[string]*pairState  // by pairKey(node, share)
	tbl    *lookupTable
	wrr    wrrState
	trMu   sync.Mutex
	trs    map[string]*peerTransport
	worker chan struct{}
	// geoCount counts global zone redirects by site (GeoDecisions).
	geoCount map[string]uint64
}

type edgeHealth struct {
	address   string
	status    apiv1.EdgeStatus
	probedAt  time.Time // last successful probe
	sent      int64     // redirects issued since probedAt
	next      time.Time
	fails     int
	lastError string
	// mode is how the lookup reads the edge (card PD3); noPath why it
	// cannot (mode none).
	mode   apiv1.LinkMode
	noPath string
	busy   bool
}

type pairState struct {
	node, share, address string
	synced               time.Time // last time the index was confirmed current
	next                 time.Time
	fails                int
	busy                 bool
}

type peerTransport struct {
	key string
	tr  *http.Transport
}

// Name implements lifecycle.Service.
func (l *Lookup) Name() string { return "lookup.routing" }

func (l *Lookup) init() {
	l.once.Do(func() {
		l.ready = make(chan struct{})
		l.edges = map[string]*edgeHealth{}
		l.pairs = map[string]*pairState{}
		l.trs = map[string]*peerTransport{}
		l.worker = make(chan struct{}, minWorkers)
		if l.ProbeEvery <= 0 {
			l.ProbeEvery = DefaultProbeEvery
		}
		if l.HealthTTL <= l.ProbeEvery {
			l.HealthTTL = max(DefaultHealthTTL, 3*l.ProbeEvery)
		}
		if l.SyncEvery <= 0 {
			l.SyncEvery = DefaultSyncEvery
		}
		if l.IndexTTL <= l.SyncEvery {
			l.IndexTTL = max(DefaultIndexTTL, 6*l.SyncEvery)
		}
		if l.Log == nil {
			l.Log = slog.New(slog.DiscardHandler)
		}
	})
}

func (l *Lookup) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Ready is closed once the replica index is open.
func (l *Lookup) Ready() <-chan struct{} {
	l.init()
	return l.ready
}

// Run opens the replica index and keeps the edges' health and indexes
// current until ctx ends.
func (l *Lookup) Run(ctx context.Context) error {
	l.init()
	if err := os.MkdirAll(filepath.Dir(l.IndexPath), 0o700); err != nil {
		return err
	}
	ix, err := openIndex(l.IndexPath)
	if err != nil {
		return fmt.Errorf("routing: open replica index: %w", err)
	}
	defer ix.close()
	known, err := ix.synced(ctx)
	if err != nil {
		return fmt.Errorf("routing: read replica index: %w", err)
	}
	l.mu.Lock()
	l.ix = ix
	// Persisted indexes stay usable after a restart until they expire.
	for k, st := range known {
		l.pairs[k] = &pairState{node: st.node, share: st.share, synced: st.synced}
	}
	l.mu.Unlock()
	close(l.ready)
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		l.closeTransports()
	}()
	tick := time.NewTicker(min(time.Second, l.ProbeEvery, l.SyncEvery))
	defer tick.Stop()
	for {
		l.step(ctx, &wg)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// want lists the edges (node -> address) and (edge, share) indexes the
// current routes need.
func want(routes []apiv1.NodeRoute) (map[string]string, map[string][2]string) {
	edges, pairs := map[string]string{}, map[string][2]string{}
	for _, r := range routes {
		for _, e := range r.Edges {
			edges[e.NodeID] = e.Address
			if !r.Proxy { // proxy routes have no replica index (card PG4)
				pairs[pairKey(e.NodeID, r.ShareID)] = [2]string{e.NodeID, r.ShareID}
			}
		}
	}
	return edges, pairs
}

// step starts due probes and index syncs, and forgets edges and indexes
// no route needs any more.
func (l *Lookup) step(ctx context.Context, wg *sync.WaitGroup) {
	snap, ok := l.Snapshots.Snapshot()
	if !ok {
		return
	}
	edges, pairs := want(snap.Routes)
	now := l.now()
	var drop [][2]string
	l.mu.Lock()
	for id := range l.edges {
		if _, ok := edges[id]; !ok && !l.edges[id].busy {
			delete(l.edges, id)
		}
	}
	for k, p := range l.pairs {
		if _, ok := pairs[k]; !ok && !p.busy {
			delete(l.pairs, k)
			drop = append(drop, [2]string{p.node, p.share})
		}
	}
	keep := map[string]bool{}
	for _, r := range snap.Routes {
		keep[r.RouteID] = true
	}
	l.wrr.forget(keep)
	if n := probeWorkers(len(edges) + len(pairs)); cap(l.worker) != n {
		l.worker = make(chan struct{}, n)
	}
	var probes, syncs []string
	// Peer links (card PD3): edges this lookup cannot reach either way are
	// neither probed nor synced; reversed ones are read over the
	// connections they opened; re-addressed ones at their address.
	links := map[string]apiv1.PeerLink{}
	for _, pl := range snap.PeerLinks {
		links[pl.PeerID] = pl
	}
	for id, addr := range edges {
		h := l.edges[id]
		if h == nil {
			h = &edgeHealth{}
			l.edges[id] = h
		}
		mode, why := l.linkMode(links[id])
		if a := links[id].Address; a != "" && mode == apiv1.LinkDirect {
			addr, edges[id] = a, a
		}
		if h.address != addr || h.mode != mode {
			h.address, h.mode, h.next = addr, mode, time.Time{}
		}
		h.noPath = why
		if mode == apiv1.LinkNone {
			continue
		}
		if !h.busy && !now.Before(h.next) {
			h.busy = true
			probes = append(probes, id)
		}
	}
	for k, np := range pairs {
		p := l.pairs[k]
		if p == nil {
			p = &pairState{node: np[0], share: np[1]}
			l.pairs[k] = p
		}
		if a := edges[np[0]]; p.address != a {
			p.address, p.next = a, time.Time{}
		}
		if h := l.edges[np[0]]; h != nil && h.mode == apiv1.LinkNone {
			continue
		}
		if !p.busy && !now.Before(p.next) {
			p.busy = true
			syncs = append(syncs, k)
		}
	}
	l.mu.Unlock()
	for _, d := range drop {
		if err := l.ix.drop(ctx, d[0], d[1]); err != nil && ctx.Err() == nil {
			l.Log.Warn("cannot drop replica index", "edge", d[0], "share", d[1], "err", err)
		}
	}
	for _, id := range probes {
		l.spawn(ctx, wg, func() { l.probe(ctx, id) })
	}
	for _, k := range syncs {
		l.spawn(ctx, wg, func() { l.sync(ctx, k) })
	}
}

func (l *Lookup) spawn(ctx context.Context, wg *sync.WaitGroup, f func()) {
	l.mu.Lock()
	sem := l.worker // a resized pool takes effect for new work
	l.mu.Unlock()
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			f() // releases busy flags (requests fail at once)
			return
		}
		defer func() { <-sem }()
		f()
	}()
}

// jitter spreads d by ±10%.
func jitter(d time.Duration) time.Duration {
	return d - d/10 + time.Duration(rand.Int64N(int64(d)/5+1))
}

func (l *Lookup) probe(ctx context.Context, id string) {
	l.mu.Lock()
	addr := l.edges[id].address
	l.mu.Unlock()
	st, err := l.fetchStatus(ctx, id, addr)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.edges[id]
	if h == nil {
		return
	}
	h.busy = false
	if err != nil {
		h.fails++
		// Re-probe sooner after a failure (1s, 2s, 4s, ... up to
		// ProbeEvery) so a recovered edge is eligible again quickly; the
		// failed edge itself is passed over at once (see choose).
		h.next = now.Add(jitter(retryDelay(h.fails, l.ProbeEvery)))
		h.lastError = err.Error()
		if ctx.Err() == nil {
			l.Log.Debug("edge status probe failed", "edge", id, "err", err)
		}
		return
	}
	h.status, h.probedAt, h.sent, h.fails, h.lastError = st, now, 0, 0, ""
	h.next = now.Add(jitter(l.ProbeEvery))
}

// retryDelay is the wait before the next probe after fails consecutive
// failures: one second doubling per failure, capped at every.
func retryDelay(fails int, every time.Duration) time.Duration {
	d := time.Second << min(max(fails-1, 0), 10)
	return min(d, every)
}

func (l *Lookup) sync(ctx context.Context, k string) {
	l.mu.Lock()
	p := l.pairs[k]
	node, share, addr := p.node, p.share, p.address
	l.mu.Unlock()
	err := l.pull(ctx, node, share, addr)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	p = l.pairs[k]
	if p == nil {
		return
	}
	p.busy = false
	if err != nil {
		p.fails++
		d := min(l.SyncEvery<<min(p.fails, 4), 2*time.Minute)
		p.next = now.Add(jitter(d))
		if ctx.Err() == nil {
			l.Log.Debug("edge replica index sync failed", "edge", node, "share", share, "err", err)
		}
		return
	}
	p.synced, p.fails = now, 0
	p.next = now.Add(jitter(l.SyncEvery))
}

// transport returns the mutual-TLS transport for edge id at addr.
func (l *Lookup) transport(id, addr string) (*http.Transport, error) {
	cert, _, _, ok := l.Creds.PeerCredentials()
	if !ok {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "node has no certificate yet")
	}
	key := addr
	if cert.Leaf != nil {
		key += "|" + cert.Leaf.SerialNumber.String()
	}
	l.trMu.Lock()
	defer l.trMu.Unlock()
	if pt := l.trs[id]; pt != nil {
		if pt.key == key {
			return pt.tr, nil
		}
		pt.tr.CloseIdleConnections()
	}
	tr := &http.Transport{TLSClientConfig: transfer.ClientTLS(l.Creds, id, l.now), ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 90 * time.Second,
		MaxIdleConnsPerHost: 2}
	l.trs[id] = &peerTransport{key: key, tr: tr}
	return tr, nil
}

func (l *Lookup) closeTransports() {
	l.trMu.Lock()
	defer l.trMu.Unlock()
	for id, pt := range l.trs {
		pt.tr.CloseIdleConnections()
		delete(l.trs, id)
	}
}

// linkMode is how this lookup reads an edge given its delivered link
// (card PD3): a reversed link needs Reverse, else there is no path.
func (l *Lookup) linkMode(pl apiv1.PeerLink) (apiv1.LinkMode, string) {
	switch pl.PullMode() {
	case apiv1.LinkNone:
		return apiv1.LinkNone, pl.Reason
	case apiv1.LinkReverse:
		if l.Reverse == nil {
			return apiv1.LinkNone, "the edge must dial this lookup, which has no peer listener"
		}
		return apiv1.LinkReverse, ""
	}
	return apiv1.LinkDirect, ""
}

func (l *Lookup) get(ctx context.Context, id, addr, p string, q url.Values) (*http.Response, error) {
	l.mu.Lock()
	mode, why := apiv1.LinkDirect, ""
	if h := l.edges[id]; h != nil {
		mode, why = h.mode, h.noPath
	}
	l.mu.Unlock()
	var (
		tr   *http.Transport
		err  error
		host = addr
	)
	switch mode {
	case apiv1.LinkNone:
		return nil, apiv1.Errorf(apiv1.CodeUnavailable, "no network path to edge %s: %s", id, why)
	case apiv1.LinkReverse:
		tr, host = l.Reverse.Transport(id, apiv1.DefaultTransportSettings()), transfer.ReverseHost(id)
	default:
		if addr == "" {
			return nil, apiv1.Errorf(apiv1.CodeUnavailable, "edge %s has no peer listener address", id)
		}
		if tr, err = l.transport(id, addr); err != nil {
			return nil, err
		}
	}
	u := url.URL{Scheme: "https", Host: host, Path: p, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	res, err := (&http.Client{Transport: tr, Timeout: time.Minute}).Do(req)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, fmt.Sprintf("edge %s unreachable", id))
	}
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNotModified {
		return res, nil
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var env apiv1.ErrorEnvelope
	if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code.Known() {
		return nil, env.Error
	}
	return nil, apiv1.Errorf(apiv1.CodeUnavailable, "edge %s answered HTTP %d", id, res.StatusCode)
}

func (l *Lookup) fetchStatus(ctx context.Context, id, addr string) (apiv1.EdgeStatus, error) {
	var st apiv1.EdgeStatus
	cctx, cancel := context.WithTimeout(ctx, max(l.ProbeEvery, 2*time.Second))
	defer cancel()
	res, err := l.get(cctx, id, addr, "/peer/v1/routing/status", nil)
	if err != nil {
		return st, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return st, apiv1.Wrap(apiv1.CodeUnavailable, err, "read edge status")
	}
	if err := apiv1.Decode(data, apiv1.SchemaEdgeStatus, &st); err != nil {
		return st, err
	}
	if st.NodeID != id {
		return st, apiv1.Errorf(apiv1.CodeUnavailable, "edge %s answered for %s", id, st.NodeID)
	}
	return st, nil
}

// pull refreshes the edge's index of share: a delta from the generation
// held, a full document when the edge no longer has that base.
func (l *Lookup) pull(ctx context.Context, node, share, addr string) error {
	for attempt := 0; attempt < 2; attempt++ {
		gen, err := l.ix.generation(ctx, node, share)
		if err != nil {
			return err
		}
		q := url.Values{}
		if gen > 0 {
			q.Set("base", fmt.Sprint(gen))
		}
		res, err := l.get(ctx, node, addr, "/peer/v1/routing/shares/"+share+"/inventory", q)
		if err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition && gen > 0 {
				if err := l.ix.drop(ctx, node, share); err != nil {
					return err
				}
				continue
			}
			return err
		}
		if res.StatusCode == http.StatusNotModified {
			res.Body.Close()
			return l.ix.touch(ctx, node, share, l.now())
		}
		g, n, err := l.ix.apply(ctx, res.Body, node, share, gen, l.now())
		res.Body.Close()
		if err != nil {
			return err
		}
		l.Log.Debug("edge replica index updated", "edge", node, "share", share, "generation", g, "entries", n)
		return nil
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "edge %s keeps refusing index deltas", node)
}

// ---- request handling ----

type lroute struct {
	r    apiv1.NodeRoute
	excl *apiv1.ExclusionSet
}

type lookupTable struct {
	revision  uint64
	generated time.Time
	hosts     map[string][]*lroute // longest path prefix first
}

func (l *Lookup) tableFor(snap *apiv1.ClusterSnapshot) *lookupTable {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t := l.tbl; t != nil && t.revision == snap.Revision && t.generated.Equal(snap.GeneratedAt) {
		return t
	}
	t := &lookupTable{revision: snap.Revision, generated: snap.GeneratedAt, hosts: map[string][]*lroute{}}
	for _, r := range snap.Routes {
		ex, err := apiv1.CompileExclusions(r.Exclusions)
		if err != nil {
			l.Log.Warn("not routing: share exclusions invalid", "route", r.RouteID)
			continue // fail closed
		}
		t.hosts[r.Hostname] = append(t.hosts[r.Hostname], &lroute{r: r, excl: ex})
	}
	for _, rs := range t.hosts {
		slices.SortStableFunc(rs, func(a, b *lroute) int { return len(b.r.PathPrefix) - len(a.r.PathPrefix) })
	}
	l.tbl = t
	return t
}

// TLSNames reports whether the lookup's HTTPS listener accepts SNI name
// (card 13b): only zone hostnames of routes whose service binds https,
// so no handshake succeeds for another name and clients reaching a zone
// over TLS are always sent on to https edges. certIDs are the routes'
// certificates (NodeRoute.certificate_id), preferred for the name.
// Without a snapshot every name is refused.
func (l *Lookup) TLSNames(name string) (certIDs []string, ok bool) {
	snap, has := l.Snapshots.Snapshot()
	if !has {
		return nil, false
	}
	for _, r := range snap.Routes {
		if r.Hostname != name || !slices.Contains(r.Listeners, apiv1.ListenerHTTPS) {
			continue
		}
		ok = true
		if r.CertificateID != "" && !slices.Contains(certIDs, r.CertificateID) {
			certIDs = append(certIDs, r.CertificateID)
		}
	}
	return certIDs, ok
}

// Handler answers zone requests.
func (l *Lookup) Handler() http.Handler {
	l.init()
	return http.HandlerFunc(l.serve)
}

func writeStatus(w http.ResponseWriter, status int, code apiv1.Code, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, status, apiv1.ErrorEnvelope{Schema: apiv1.SchemaError, Error: &apiv1.Error{Code: code, Message: msg}})
}

func notFound(w http.ResponseWriter, msg string) {
	writeStatus(w, http.StatusNotFound, apiv1.CodeNotFound, msg)
}

func unavailable(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", RetryAfter)
	writeStatus(w, http.StatusServiceUnavailable, apiv1.CodeUnavailable, msg)
}

func requestHost(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return apiv1.NormalizeDomain(h)
}

// hidden reports names edges never serve (in-progress transfers,
// Eridian's own files).
func hidden(seg string) bool { return inventory.IsInternalName(seg) }

// serve answers a zone request; a request with a valid trace token
// (card 17) gets the same status and headers with the lookup's decision as
// the body. A token may carry a failure simulation or ask for a listing
// (card 29); traced requests never change balancing state.
func (l *Lookup) serve(w http.ResponseWriter, r *http.Request) {
	// HTTPS (card 13b): the Host must be the name the handshake was for,
	// so one zone's certificate never fronts another hostname.
	if r.TLS != nil && r.TLS.ServerName != "" && apiv1.NormalizeDomain(r.TLS.ServerName) != requestHost(r.Host) {
		writeStatus(w, http.StatusMisdirectedRequest, apiv1.CodeInvalidArgument, "Host does not match the TLS server name")
		return
	}
	if tok := r.Header.Get(apiv1.TraceHeader); tok != "" && l.Creds != nil {
		if _, ca, self, ok := l.Creds.PeerCredentials(); ok {
			if c, ok := parseTraceToken(ca, tok, requestHost(r.Host), r.URL.RequestURI(), l.now()); ok {
				if c.Preview != "" {
					l.preview(w, r, self, c.Preview) // card PG1, preview.go
					return
				}
				if c.List {
					l.list(w, r, self)
					return
				}
				tr := &traceRec{t: apiv1.RouteTrace{Schema: apiv1.SchemaRouteTrace, LookupNodeID: self, Time: l.now().UTC(),
					Host: requestHost(r.Host), Path: r.URL.RequestURI(), Simulated: c.Sim != nil, SimVersion: c.Sim.version()}, sim: c.Sim, client: c.Client, geo: c.Geo}
				tr.publicClient(r) // records the client network (card PD3 gap)
				if snap, ok := l.Snapshots.Snapshot(); ok {
					tr.t.SnapshotRevision = snap.Revision
				}
				tw := &traceWriter{w: w}
				l.answer(tw, r, tr)
				tw.finish(tr)
				return
			}
		}
	}
	l.answer(w, r, nil)
}

func (l *Lookup) answer(w http.ResponseWriter, r *http.Request, tr *traceRec) {
	select {
	case <-l.ready:
	default:
		unavailable(w, "lookup is starting")
		return
	}
	snap, ok := l.Snapshots.Snapshot()
	if !ok {
		unavailable(w, "lookup has no cluster snapshot yet")
		return
	}
	host := requestHost(r.Host)
	t := l.tableFor(&snap)
	var (
		rt     *lroute
		prefix bool // the path is the prefix without its trailing slash
	)
	for _, x := range t.hosts[host] {
		if strings.HasPrefix(r.URL.Path, x.r.PathPrefix) {
			rt = x
			break
		}
		if r.URL.Path+"/" == x.r.PathPrefix {
			rt, prefix = x, true
			break
		}
	}
	if rt == nil {
		notFound(w, "no zone route for this host and path")
		return
	}
	tr.route(rt)
	corsHeaders(w, r, &rt.r) // contract v47, cors.go
	if corsPreflight(w, r, &rt.r) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeStatus(w, http.StatusMethodNotAllowed, apiv1.CodeInvalidArgument, "only GET and HEAD are allowed")
		return
	}
	if rt.r.Suspended != "" {
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusForbidden, apiv1.ErrorEnvelope{Schema: apiv1.SchemaError, Error: &apiv1.Error{
			Code: apiv1.CodePermissionDenied, Message: "this service is suspended",
			Details: map[string]string{"reason": string(rt.r.Suspended)}}})
		return
	}
	now, fresh := l.now(), time.Time{}
	if l.LastContact != nil {
		fresh = l.LastContact()
	}
	future := false
	if fresh.IsZero() {
		fresh = snap.GeneratedAt
		future = fresh.After(now)
	}
	if future || now.Sub(fresh) > time.Duration(rt.r.PolicyTTLSeconds)*time.Second {
		unavailable(w, "routing policy is stale: no controller contact within the policy lifetime")
		return
	}
	// Proxy routes (card PG4) have no share to resolve against: the key is
	// the request path and every serving edge can answer it.
	key, dirOK, ok := r.URL.Path, true, true
	if !rt.r.Proxy {
		key, dirOK, ok = l.resolve(rt, r.URL.Path, prefix)
	}
	if !ok && !rt.r.EdgeDecides {
		notFound(w, "not found")
		return
	}
	if !ok {
		key = r.URL.Path // the edge answers (contract v47)
	}
	if tr != nil {
		tr.t.Key = key
	}
	var holders map[string]bool
	if !rt.r.Proxy && ok {
		var err error
		if holders, err = l.ix.holders(r.Context(), rt.r.ShareID, key); err != nil {
			l.Log.Warn("replica index read failed", "err", err)
			unavailable(w, "replica index is unavailable")
			return
		}
	}
	// Global zones (contract v44, geo.go): the sites by distance from the
	// client, nearest first.
	var (
		order []string
		geo   *apiv1.GeoTrace
	)
	if rt.r.Scope == apiv1.ZoneScopeGlobal {
		order, geo = l.siteOrder(rt, snap.Site, r, tr)
		if tr != nil {
			tr.t.Geo = geo
		}
	}
	target, status, msg := l.chooseFor(t, rt, host, key, holders, dirOK, now, tr, tr.publicClient(r), order)
	if status == http.StatusNotFound && rt.r.EdgeDecides && !rt.r.Proxy {
		// Contract v47: the lookup must not tell which files exist, and a
		// redirect rule needs no file. Any serving edge answers, as for a
		// proxy route.
		anyEdge := *rt
		anyEdge.r.Proxy = true
		if tr != nil {
			tr.t.Candidates = nil
		}
		if e, s, m := l.chooseFor(t, &anyEdge, host, key, nil, dirOK, now, tr, tr.publicClient(r), order); s == http.StatusTemporaryRedirect {
			target, status, msg = e, s, m
		}
	}
	switch status {
	case http.StatusNotFound:
		notFound(w, msg)
		return
	case http.StatusServiceUnavailable:
		unavailable(w, msg)
		return
	}
	if geo != nil {
		geo.SelectedSiteID = target.SiteID
		for i := range geo.Sites {
			geo.Sites[i].Selected = geo.Sites[i].SiteID == target.SiteID
		}
		if name := siteName(rt, target.SiteID); name != "" && !strings.ContainsAny(name, "\r\n") {
			w.Header().Set(apiv1.SiteHeader, name)
		}
		if tr == nil {
			l.noteGeo(target.SiteID)
		}
	}
	scheme := "http"
	if slices.Contains(rt.r.Listeners, apiv1.ListenerHTTPS) {
		scheme = "https"
	}
	loc := scheme + "://" + target.Host + r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		loc += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", loc)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusTemporaryRedirect)
}

// resolve maps the request path to the share-relative path an edge must
// hold: the file itself, or a directory's index document. dirOK: a
// directory entry also qualifies (path without trailing slash; the edge
// redirects to the slash form). ok false: 404 (invalid, hidden or
// excluded path, directory without index document).
func (l *Lookup) resolve(rt *lroute, urlPath string, prefix bool) (key string, dirOK, ok bool) {
	rel := ""
	if !prefix {
		rel = urlPath[len(rt.r.PathPrefix):]
	}
	wantDir := rel == "" || strings.HasSuffix(rel, "/")
	rel = strings.TrimSuffix(rel, "/")
	if rel != "" {
		if apiv1.ValidatePath(rel) != nil {
			return "", false, false
		}
		for _, seg := range strings.Split(rel, "/") {
			if hidden(seg) {
				return "", false, false
			}
		}
	}
	shareRel := path.Join(rt.r.OriginPath, rel)
	if shareRel == "." {
		shareRel = ""
	}
	if shareRel != "" && rt.excl.Excluded(shareRel, wantDir) {
		return "", false, false
	}
	if !wantDir {
		return shareRel, true, true
	}
	if rt.r.IndexDocument == "" {
		return "", false, false
	}
	key = path.Join(shareRel, rt.r.IndexDocument)
	if rt.excl.Excluded(key, false) {
		return "", false, false
	}
	return key, false, true
}

// choose picks the edge to redirect to. Local edges come first; the
// fallback site is used only when no local edge is ready, and never
// chains further. An edge whose latest status probe failed (but whose last
// good status has not expired yet) is a last resort: it is used only when
// no other edge of either site is eligible, so a dead edge stops getting
// redirects at its first failed probe instead of at health expiry.
func (l *Lookup) choose(t *lookupTable, rt *lroute, reqHost, key string, holders map[string]bool, dirOK bool, now time.Time, tr *traceRec) (apiv1.RouteEdge, int, string) {
	return l.chooseFor(t, rt, reqHost, key, holders, dirOK, now, tr, false, nil)
}

// chooseFor is choose for a client on a public network (public) or a
// private one (card PD3: internal edges serve private clients only).
// order are a global route's sites, nearest first (contract v44, geo.go):
// each is tried in turn like a site route's own and fallback site.
func (l *Lookup) chooseFor(t *lookupTable, rt *lroute, reqHost, key string, holders map[string]bool, dirOK bool, now time.Time, tr *traceRec, public bool, order []string) (apiv1.RouteEdge, int, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// pending: a serving, healthy edge whose index is not current (never
	// synced, expired) might hold the file, so other indexes lacking it
	// prove nothing yet (card 13b): 503, not 404. An unreachable edge does
	// not count — it could not be sent the client either way.
	known, held, pending := false, false, false
	// considered: an edge passed the audience and path checks (card PD3);
	// a public client with only internal or unreachable edges gets 404.
	considered, skipped := false, false
	sim := tr.simulation()
	zones := []string{rt.r.SiteID}
	if rt.r.FallbackSiteID != "" {
		zones = append(zones, rt.r.FallbackSiteID)
	}
	if rt.r.Scope == apiv1.ZoneScopeGlobal {
		zones = order
	}
	// home is the site a site_unavailable simulation fails: the route's
	// own, or a global route's nearest.
	home := ""
	if len(zones) > 0 {
		home = zones[0]
	}
	// Last resort: the suspect edges (failed latest probe) of the first
	// site that had any, with their trace entries.
	var (
		lastCands []candidate
		lastEdges map[string]apiv1.RouteEdge
		lastZone  int
		lastTrace []int
	)
	for zi, zone := range zones {
		var (
			cands, suspects []candidate
			suspectTrace    []int
			edges           = map[string]apiv1.RouteEdge{}
		)
		for _, e := range rt.r.Edges {
			if e.SiteID != zone {
				continue
			}
			// tc records this edge's evaluation when tracing (card 17).
			var tc *apiv1.RouteCandidate
			if tr != nil {
				tr.t.Candidates = append(tr.t.Candidates, apiv1.RouteCandidate{NodeID: e.NodeID, SiteID: e.SiteID, Host: e.Host,
					Fallback: zi > 0, State: e.State, IndexAgeMS: -1, HealthAgeMS: -1})
				tc = &tr.t.Candidates[len(tr.t.Candidates)-1]
			}
			reject := func(r apiv1.RejectReason, detail string) {
				if tc != nil {
					tc.Reason, tc.Detail = r, detail[:min(len(detail), 200)]
				}
			}
			// Card PD3: a public client is never sent to an internal edge,
			// and an edge this lookup has no path to is not a candidate (nor
			// a failure); neither counts as holding the file.
			if public && e.Internal {
				reject(apiv1.RejectInternalOnly, "the client is on a public network")
				skipped = true
				continue
			}
			if h := l.edges[e.NodeID]; h != nil && h.mode == apiv1.LinkNone {
				reject(apiv1.RejectNoPath, h.noPath)
				skipped = true
				continue
			}
			considered = true
			dir, has := holders[e.NodeID]
			has = rt.r.Proxy || (has && (!dir || dirOK))
			if has {
				// Even an expired index shows the edge had the file: the
				// answer is 503 (try again), never 404.
				held = true
			}
			p := l.pairs[pairKey(e.NodeID, rt.r.ShareID)]
			h := l.edges[e.NodeID]
			if tc != nil {
				tc.HoldsFile = has
				if p != nil && !p.synced.IsZero() {
					tc.IndexAgeMS = now.Sub(p.synced).Milliseconds()
				}
				if h != nil && !h.probedAt.IsZero() {
					tc.HealthAgeMS = now.Sub(h.probedAt).Milliseconds()
					tc.InFlight, tc.BytesPerSecond, tc.CapacityBytesPerSecond = h.status.InFlight+h.sent, h.status.BytesPerSecond, h.status.CapacityBytesPerSecond
				}
			}
			live := e.State == apiv1.TargetServing && h != nil && !h.probedAt.IsZero() &&
				now.Sub(h.probedAt) <= l.HealthTTL && serving(h.status, rt.r.ServiceID)
			// Proxy routes (card PG4) have no replica index: no index checks.
			if !rt.r.Proxy && (p == nil || p.synced.IsZero()) {
				reject(apiv1.RejectIndexUnknown, "")
				pending = pending || live
				continue // unknown index: no route, no proof of absence
			}
			if !rt.r.Proxy && now.Sub(p.synced) > l.IndexTTL {
				reject(apiv1.RejectIndexExpired, "")
				pending = pending || live
				continue // expired index: no route, no proof of absence
			}
			if !rt.r.Proxy && sim.stale(e.NodeID) {
				reject(apiv1.RejectIndexExpired, "simulated: the replica index of this edge expired")
				tc.Simulated = true
				pending = pending || live
				continue
			}
			known = true
			if !has {
				reject(apiv1.RejectFileNotHeld, "")
				continue
			}
			if e.State != apiv1.TargetServing {
				reject(stateReason(e.State), "")
				continue
			}
			if tr.drained(e.NodeID) {
				reject(apiv1.RejectDraining, "preview: drained for this preview only")
				tc.Simulated = true
				continue
			}
			if h == nil || h.probedAt.IsZero() {
				detail := ""
				if h != nil {
					detail = h.lastError
				}
				reject(apiv1.RejectHealthUnknown, detail)
				continue
			}
			if now.Sub(h.probedAt) > l.HealthTTL {
				reject(apiv1.RejectHealthExpired, h.lastError)
				continue
			}
			if sim.offline(e.NodeID, e.SiteID, home) {
				reject(apiv1.RejectHealthExpired, "simulated: the edge answers no status probes")
				tc.Simulated = true
				continue
			}
			if !serving(h.status, rt.r.ServiceID) {
				reject(apiv1.RejectNotServing, servingDetail(h.status, rt.r.ServiceID))
				continue
			}
			// No loops: never send a client back to a zone hostname.
			if e.Host == reqHost || (t != nil && len(t.hosts[e.Host]) > 0) {
				reject(apiv1.RejectLoop, "")
				continue
			}
			c := candidate{NodeID: e.NodeID, Conns: h.status.InFlight + h.sent,
				Util:   float64(h.status.BytesPerSecond) / float64(max(h.status.CapacityBytesPerSecond, 1)),
				Weight: max(h.status.CapacityBytesPerSecond>>20, 1)}
			edges[e.NodeID] = e
			if h.fails > 0 {
				// Fail fast: passed over while any other edge is eligible.
				reject(apiv1.RejectProbeFailed, h.lastError)
				suspects = append(suspects, c)
				if tr != nil {
					suspectTrace = append(suspectTrace, len(tr.t.Candidates)-1)
				}
				continue
			}
			if tc != nil {
				tc.Eligible = true
			}
			cands = append(cands, c)
		}
		if len(cands) == 0 {
			if len(suspects) > 0 && lastCands == nil {
				lastCands, lastEdges, lastZone, lastTrace = suspects, edges, zi, suspectTrace
			}
			continue
		}
		c := l.pickTraced(rt, cands, key, tr)
		if tr != nil {
			tr.selected(c.NodeID, zi > 0, rt, zones[zi+1:])
		}
		return edges[c.NodeID], http.StatusTemporaryRedirect, ""
	}
	if len(lastCands) > 0 {
		// No healthy alternative: keep health-expiry semantics and use the
		// edges whose last good status is still fresh.
		if tr != nil {
			for _, i := range lastTrace {
				tc := &tr.t.Candidates[i]
				tc.Eligible, tc.Reason = true, ""
			}
		}
		c := l.pickTraced(rt, lastCands, key, tr)
		if tr != nil {
			tr.selected(c.NodeID, lastZone > 0, rt, nil)
		}
		return lastEdges[c.NodeID], http.StatusTemporaryRedirect, ""
	}
	switch {
	case rt.r.Proxy:
		return apiv1.RouteEdge{}, http.StatusServiceUnavailable, "no edge serving this proxy service is available"
	case held:
		return apiv1.RouteEdge{}, http.StatusServiceUnavailable, "no edge holding this file is available"
	case !considered && skipped:
		return apiv1.RouteEdge{}, http.StatusNotFound, "no edge of this route can serve this client"
	case !known:
		return apiv1.RouteEdge{}, http.StatusServiceUnavailable, "replica index is not available yet"
	case pending:
		return apiv1.RouteEdge{}, http.StatusServiceUnavailable, "replica index of an available edge is not current yet"
	}
	return apiv1.RouteEdge{}, http.StatusNotFound, "not found"
}

// pickEdge applies the route's strategy. A traced request (dry) gets the
// choice the next client would get without advancing round robin or
// counting a redirect (card 29: tests never alter production traffic).
func (l *Lookup) pickEdge(rt *lroute, cands []candidate, key string, dry bool) candidate {
	if dry {
		return l.wrr.peek(rt.r.Strategy, cands, rt.r.RouteID, key)
	}
	c := l.wrr.pick(rt.r.Strategy, cands, rt.r.RouteID, key)
	l.edges[c.NodeID].sent++
	return c
}

// list answers a listing token (card 29): the entries directly below the
// request path that an edge's replica index lists, as client request
// paths (eridian.route_files/v1). Hidden and excluded entries are left
// out, like the lookup's own answers.
func (l *Lookup) list(w http.ResponseWriter, r *http.Request, self string) {
	select {
	case <-l.ready:
	default:
		unavailable(w, "lookup is starting")
		return
	}
	snap, ok := l.Snapshots.Snapshot()
	if !ok {
		unavailable(w, "lookup has no cluster snapshot yet")
		return
	}
	t := l.tableFor(&snap)
	dir := r.URL.Path
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	var rt *lroute
	for _, x := range t.hosts[requestHost(r.Host)] {
		if strings.HasPrefix(dir, x.r.PathPrefix) {
			rt = x
			break
		}
	}
	if rt == nil {
		notFound(w, "no zone route for this host and path")
		return
	}
	rel := strings.TrimSuffix(dir[len(rt.r.PathPrefix):], "/")
	if rel != "" {
		if apiv1.ValidatePath(rel) != nil {
			notFound(w, "not found")
			return
		}
		for _, seg := range strings.Split(rel, "/") {
			if hidden(seg) {
				notFound(w, "not found")
				return
			}
		}
	}
	shareDir := path.Join(rt.r.OriginPath, rel)
	if shareDir == "." {
		shareDir = ""
	}
	if shareDir != "" && rt.excl.Excluded(shareDir, true) {
		notFound(w, "not found")
		return
	}
	ents, more, err := l.ix.children(r.Context(), rt.r.ShareID, shareDir, apiv1.MaxRouteFiles)
	if err != nil {
		l.Log.Warn("replica index read failed", "err", err)
		unavailable(w, "replica index is unavailable")
		return
	}
	out := apiv1.RouteFiles{Schema: apiv1.SchemaRouteFiles, ZoneID: rt.r.RouteID, LookupNodeID: self, Dir: dir,
		Entries: []apiv1.RouteFile{}, Truncated: more}
	for _, e := range ents {
		name := path.Base(e.path)
		if hidden(name) || rt.excl.Excluded(e.path, e.dir) {
			continue
		}
		p := dir + name
		if e.dir {
			p += "/"
		}
		out.Entries = append(out.Entries, apiv1.RouteFile{Path: p, Dir: e.dir, Edges: e.edges})
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, out)
}

func serving(st apiv1.EdgeStatus, svc string) bool {
	for _, s := range st.Services {
		if s.ServiceID == svc {
			return s.Serving
		}
	}
	return false
}
