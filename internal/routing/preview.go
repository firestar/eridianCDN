package routing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// Route previews (card PG1, apiv1.RoutePreview). The controller POSTs an
// eridian.route_preview_request/v1 body to one lookup of the zone with a
// trace token whose Preview claim is the body's SHA-256. The lookup
// replays every path through answer/choose exactly as for a traced
// request, once per strategy, but picks with a previewRun: a private copy
// of the route's smooth weighted round robin counters plus the redirects
// this burst issued, so a burst spreads like real traffic would while the
// lookup's own wrrState and edge sent counters never change.

// previewRun is one strategy's replay of a burst.
type previewRun struct {
	strategy apiv1.RoutingStrategy
	base     *wrrState       // the lookup's state: read once per route, never written
	wrr      wrrState        // private counters, seeded from base
	seeded   map[string]bool // routes copied from base
	extra    map[string]int64
	drain    map[string]bool
	metrics  map[string]*apiv1.RoutePreviewMetrics // of the current step
}

func newPreviewRun(s apiv1.RoutingStrategy, base *wrrState, drained []string) *previewRun {
	p := &previewRun{strategy: s, base: base, seeded: map[string]bool{}, extra: map[string]int64{}, drain: map[string]bool{}}
	for _, id := range drained {
		p.drain[id] = true
	}
	return p
}

// drained reports whether a preview drains node (false outside previews).
func (tr *traceRec) drained(node string) bool {
	return tr != nil && tr.pv != nil && tr.pv.drain[node]
}

// pickTraced picks for choose: a preview's private pick, else pickEdge
// (dry for traced requests).
func (l *Lookup) pickTraced(rt *lroute, cands []candidate, key string, tr *traceRec) candidate {
	if tr != nil && tr.pv != nil {
		return tr.pv.pick(rt.r.RouteID, cands, key)
	}
	return l.pickEdge(rt, cands, key, tr != nil)
}

// snapshot copies route's counters from w.
func (w *wrrState) snapshot(route string) map[string]int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.cur[route])
}

// hashScore is rendezvous(key, node) as 16 hex digits.
func hashScore(key, node string) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], rendezvous(key, node))
	return hex.EncodeToString(b[:])
}

// pick records every candidate's strategy inputs, then chooses with the
// run's strategy on its private state and counts the redirect.
func (p *previewRun) pick(route string, cands []candidate, key string) candidate {
	if !p.seeded[route] {
		p.seeded[route] = true
		cur := p.base.snapshot(route)
		p.wrr.mu.Lock()
		if p.wrr.cur == nil {
			p.wrr.cur = map[string]map[string]int64{}
		}
		if cur != nil {
			p.wrr.cur[route] = cur
		}
		p.wrr.mu.Unlock()
	}
	cs := slices.Clone(cands)
	p.wrr.mu.Lock()
	cur := p.wrr.cur[route]
	p.wrr.mu.Unlock()
	for i := range cs {
		c := &cs[i]
		c.Conns += p.extra[c.NodeID]
		p.metrics[c.NodeID] = &apiv1.RoutePreviewMetrics{InFlight: c.Conns, Utilization: c.Util, Weight: c.Weight,
			WRRCurrent: cur[c.NodeID] + max(c.Weight, 1), HashScore: hashScore(key, c.NodeID)}
	}
	c := p.wrr.choose(p.strategy, cs, route, key, false)
	p.extra[c.NodeID]++
	return c
}

// discardWriter is the response writer of one replayed request.
type discardWriter struct{ h http.Header }

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardWriter) WriteHeader(int)             {}

// preview answers a preview token: digest is the claimed body SHA-256.
func (l *Lookup) preview(w http.ResponseWriter, r *http.Request, self, digest string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeStatus(w, http.StatusMethodNotAllowed, apiv1.CodeInvalidArgument, "route previews are POSTed")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, apiv1.MaxPreviewBody+1))
	sum := sha256.Sum256(body)
	if err != nil || len(body) > apiv1.MaxPreviewBody || hex.EncodeToString(sum[:]) != digest {
		writeStatus(w, http.StatusBadRequest, apiv1.CodeInvalidArgument, "preview body does not match its token")
		return
	}
	var req apiv1.RoutePreviewRequest
	if err := apiv1.Decode(body, apiv1.SchemaRoutePreviewRequest, &req); err != nil {
		httpapi.WriteError(w, err)
		return
	}
	select {
	case <-l.ready:
	default:
		unavailable(w, "lookup is starting")
		return
	}
	out := l.replay(r.Context(), requestHost(r.Host), self, r.RemoteAddr, req)
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, out)
}

// replay runs req's burst for host under each strategy; the client is
// on req's network, else on remote's (the controller's address).
func (l *Lookup) replay(ctx context.Context, host, self, remote string, req apiv1.RoutePreviewRequest) apiv1.RoutePreview {
	out := apiv1.RoutePreview{Schema: apiv1.SchemaRoutePreview, LookupNodeID: self, GeneratedAt: l.now().UTC(),
		DrainedNodeIDs: req.DrainedNodeIDs, Runs: []apiv1.RoutePreviewRun{}, ClientNetwork: apiv1.ClientNetworkOf(req.ClientNetwork, remote)}
	if snap, ok := l.Snapshots.Snapshot(); ok {
		out.SnapshotRevision = snap.Revision
	}
	rows := 0
	for _, s := range req.RunStrategies("") {
		pv := newPreviewRun(s, &l.wrr, req.DrainedNodeIDs)
		run := apiv1.RoutePreviewRun{Strategy: s, Steps: []apiv1.RoutePreviewStep{}, Totals: []apiv1.RoutePreviewTotal{}}
		counts := map[string]*apiv1.RoutePreviewTotal{}
		for _, p := range req.Paths {
			st := l.replayOne(ctx, host, p, pv, &out)
			if n := len(st.Candidates); rows+n > apiv1.MaxPreviewCandidates {
				st.Candidates, out.CandidatesTruncated = []apiv1.RoutePreviewCandidate{}, true
			} else {
				rows += n
			}
			if st.SelectedNodeID == "" {
				run.Unrouted++
			} else {
				t := counts[st.SelectedNodeID]
				if t == nil {
					t = &apiv1.RoutePreviewTotal{NodeID: st.SelectedNodeID}
					counts[st.SelectedNodeID] = t
				}
				t.Requests++
				if t.Host == "" {
					for _, c := range st.Candidates {
						if c.NodeID == st.SelectedNodeID {
							t.SiteID, t.Host = c.SiteID, c.Host
						}
					}
				}
			}
			run.Steps = append(run.Steps, st)
		}
		for _, t := range counts {
			t.Share = float64(t.Requests) / float64(len(req.Paths))
			run.Totals = append(run.Totals, *t)
		}
		slices.SortFunc(run.Totals, func(a, b apiv1.RoutePreviewTotal) int {
			if a.Requests != b.Requests {
				return b.Requests - a.Requests
			}
			return strings.Compare(a.NodeID, b.NodeID)
		})
		out.Runs = append(out.Runs, run)
	}
	return out
}

// replayOne answers one path as a traced request picking with pv.
func (l *Lookup) replayOne(ctx context.Context, host, p string, pv *previewRun, out *apiv1.RoutePreview) apiv1.RoutePreviewStep {
	st := apiv1.RoutePreviewStep{Path: p, Candidates: []apiv1.RoutePreviewCandidate{}}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+p, nil)
	if err != nil {
		st.Status, st.Message = http.StatusBadRequest, "invalid path"
		return st
	}
	r.Host = host
	pv.metrics = map[string]*apiv1.RoutePreviewMetrics{}
	tr := &traceRec{t: apiv1.RouteTrace{Schema: apiv1.SchemaRouteTrace}, pv: pv, client: out.ClientNetwork}
	tw := &traceWriter{w: &discardWriter{h: http.Header{}}}
	l.answer(tw, r, tr)
	if out.ZoneID == "" && tr.t.RouteID != "" {
		out.ZoneID, out.ServiceID = tr.t.RouteID, tr.t.ServiceID
	}
	st.Status, st.Key = tw.status, tr.t.Key
	if st.Status == 0 {
		st.Status = http.StatusOK
	}
	var env apiv1.ErrorEnvelope
	if json.Unmarshal(tw.body.Bytes(), &env) == nil && env.Error != nil {
		st.Message = env.Error.Message
	}
	st.SelectedNodeID, st.Fallback = tr.t.SelectedNodeID, tr.t.Fallback
	for _, c := range tr.t.Candidates {
		pc := apiv1.RoutePreviewCandidate{NodeID: c.NodeID, SiteID: c.SiteID, Host: c.Host, Fallback: c.Fallback, State: c.State,
			HoldsFile: c.HoldsFile, Eligible: c.Eligible, Selected: c.Selected, Reason: c.Reason, Detail: c.Detail,
			Drained: c.Simulated && c.Reason == apiv1.RejectDraining}
		if m := pv.metrics[c.NodeID]; m != nil && c.Eligible {
			m.BytesPerSecond, m.CapacityBytesPerSecond = c.BytesPerSecond, c.CapacityBytesPerSecond
			pc.Metrics = m
		}
		st.Candidates = append(st.Candidates, pc)
	}
	return st
}

// ---- controller side ----

// PreviewRoute replays a burst through one lookup of zone id
// (POST /api/v1/zones/{id}/route-preview). Nothing changes anywhere: the
// lookup computes on a private copy of its balancing state and no
// request reaches an edge.
func (s *Service) PreviewRoute(ctx context.Context, id string, req apiv1.RoutePreviewRequest) (apiv1.RoutePreview, error) {
	z, nodes, signer, err := s.testSetup(ctx, id)
	if err != nil {
		return apiv1.RoutePreview{}, err
	}
	if req.LookupNodeID != "" && !contains(z.LookupNodeIDs, req.LookupNodeID) {
		return apiv1.RoutePreview{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "node %s is not a lookup of this zone", req.LookupNodeID).WithField("lookup_node_id")
	}
	for i, n := range req.DrainedNodeIDs {
		if nd, ok := nodes[n]; !ok || !contains(nd.Roles, apiv1.RoleEdge) {
			return apiv1.RoutePreview{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "node %s is not an edge", n).WithField("drained_node_ids[" + strconv.Itoa(i) + "]")
		}
	}
	wire := apiv1.RoutePreviewRequest{Schema: apiv1.SchemaRoutePreviewRequest, Strategies: req.RunStrategies(z.Strategy),
		Paths: req.Paths, DrainedNodeIDs: req.DrainedNodeIDs, ClientNetwork: req.ClientNetwork}
	body, err := json.Marshal(wire)
	if err != nil {
		return apiv1.RoutePreview{}, apiv1.Wrap(apiv1.CodeInternal, err, "encode preview")
	}
	ln := nodes[pickLookup(z, nodes, req.LookupNodeID, nil)]
	addr := s.listener(ln, apiv1.NodeListenerLookupHTTP)
	if addr == "" {
		return apiv1.RoutePreview{}, apiv1.NewError(apiv1.CodeUnavailable, "no lookup of this zone has reported its listener address")
	}
	sum := sha256.Sum256(body)
	tok, err := signClaims(signer, traceClaims{Host: z.Hostname, URI: "/", Preview: hex.EncodeToString(sum[:])}, s.now())
	if err != nil {
		return apiv1.RoutePreview{}, apiv1.Wrap(apiv1.CodeInternal, err, "sign preview token")
	}
	hctx, cancel := context.WithTimeout(ctx, 2*DefaultTestTimeout)
	defer cancel()
	hr, err := http.NewRequestWithContext(hctx, http.MethodPost, (&url.URL{Scheme: "http", Host: addr, Path: "/"}).String(), bytes.NewReader(body))
	if err != nil {
		return apiv1.RoutePreview{}, apiv1.Wrap(apiv1.CodeInternal, err, "preview request")
	}
	hr.Host = z.Hostname
	hr.Header.Set(apiv1.TraceHeader, tok)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("User-Agent", "eridian-route-preview")
	res, err := s.testClient().Do(hr)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return apiv1.RoutePreview{}, apiv1.Errorf(apiv1.CodeUnavailable, "lookup %s: %v", ln.Name, err)
	}
	defer res.Body.Close()
	rb, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return apiv1.RoutePreview{}, apiv1.Errorf(apiv1.CodeUnavailable, "lookup %s: %v", ln.Name, err)
	}
	var out apiv1.RoutePreview
	if res.StatusCode == http.StatusOK && apiv1.Decode(rb, apiv1.SchemaRoutePreview, &out) == nil {
		if req.ClientNetwork != "" && out.ClientNetwork != req.ClientNetwork {
			// Never present an address-based decision as the asked network's.
			return apiv1.RoutePreview{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"lookup %s does not support a client network; upgrade it or preview without one", ln.Name).WithField("client_network")
		}
		out.ZoneID, out.ServiceID, out.RouteStrategy, out.LookupName = z.ID, z.ServiceID, z.Strategy, ln.Name
		return out, nil
	}
	var env apiv1.ErrorEnvelope
	if res.StatusCode != http.StatusMethodNotAllowed && json.Unmarshal(rb, &env) == nil && env.Error != nil && env.Schema == apiv1.SchemaError {
		return apiv1.RoutePreview{}, apiv1.Errorf(apiv1.CodeUnavailable, "lookup %s: %s", ln.Name, env.Error.Message)
	}
	// A lookup without preview support answers a POST like any request
	// (405, possibly as a route trace).
	return apiv1.RoutePreview{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "lookup %s does not support route previews; upgrade it", ln.Name)
}

// previewHandler serves POST /api/v1/zones/{id}/route-preview (cluster.read;
// customer-scoped callers only for zones of services their customers own).
func (s *Service) previewHandler(a *auth.Service) func(w http.ResponseWriter, r *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if !auth.ScopeFrom(r.Context()).All() {
			if err := s.checkZoneCustomer(r, a, id); err != nil {
				return err
			}
		}
		ct := r.Header.Get("Content-Type")
		if mt, _, _ := strings.Cut(ct, ";"); strings.TrimSpace(mt) != "application/json" {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, apiv1.MaxPreviewBody))
		if err != nil {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
		}
		var req apiv1.RoutePreviewRequest
		if err := apiv1.Decode(body, apiv1.SchemaRoutePreviewRequest, &req); err != nil {
			return err
		}
		res, err := s.PreviewRoute(r.Context(), id, req)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, res)
		return nil
	}
}

// checkZoneCustomer: the zone's service must be owned by a customer in
// the caller's scope (not_found otherwise).
func (s *Service) checkZoneCustomer(r *http.Request, a *auth.Service, id string) error {
	if err := validID(id, apiv1.PrefixZone, "id"); err != nil {
		return err
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	var sv apiv1.Service
	err = st.View(r.Context(), func(tx *store.ReadTx) error {
		z, err := loadRoute(tx, id)
		if err != nil {
			return err
		}
		sv, err = loadService(tx, z.ServiceID, "service_id")
		return err
	})
	if err != nil {
		if apiv1.CodeOf(err) == apiv1.CodeNotFound || apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition {
			return apiv1.Errorf(apiv1.CodeNotFound, "zone %s not found", id)
		}
		return err
	}
	return a.CheckCustomer(r, auth.PermClusterRead, sv.CustomerID, apiv1.ResourceZone, id)
}
