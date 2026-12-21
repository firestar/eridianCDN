package routing

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Route tests (card 17): the controller asks one lookup of a zone for a
// URL with a trace token and follows the redirect to the selected edge's
// own listener. Only these diagnostic requests pass the controller; edge
// bodies are read at most apiv1.MaxRouteTestBody bytes.

// DefaultTestTimeout bounds each hop of a route test.
const DefaultTestTimeout = 10 * time.Second

// probeHeaders are the response headers a route test reports (X-Cache
// and Age: the edge cache state of proxy services, card PG4).
var probeHeaders = []string{"Location", "Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag",
	"Last-Modified", "Cache-Control", "Retry-After", "Server", "X-Cache", "Age"}

func (s *Service) testClient() *http.Client {
	tr := s.opts.Transport
	if tr == nil {
		tr = &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: DefaultTestTimeout, DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	}
	return &http.Client{Transport: tr, Timeout: DefaultTestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// TestRoute runs a route test of zone id (POST /api/v1/zones/{id}/test).
// A simulation (card 29) fails edges for this request only, inside the
// lookup's signed trace, or skips lookups on the controller side; traced
// requests never change the lookup's balancing state.
func (s *Service) TestRoute(ctx context.Context, id string, req apiv1.RouteTestRequest) (apiv1.RouteTest, error) {
	z, nodes, signer, err := s.testSetup(ctx, id)
	if err != nil {
		return apiv1.RouteTest{}, err
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	u, err := url.Parse("http://" + z.Hostname + req.Path)
	if err != nil || u.Host != z.Hostname {
		return apiv1.RouteTest{}, apiv1.NewError(apiv1.CodeInvalidArgument, "path is not a valid URL path").WithField("path")
	}
	out := apiv1.RouteTest{Schema: apiv1.SchemaRouteTest, ZoneID: z.ID, ServiceID: z.ServiceID, Method: method,
		URL: u.String(), TestedAt: s.now().UTC(), Lookup: apiv1.RouteTestHop{URL: u.String()}}

	if req.LookupNodeID != "" && !contains(z.LookupNodeIDs, req.LookupNodeID) {
		return apiv1.RouteTest{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "node %s is not a lookup of this zone", req.LookupNodeID).WithField("lookup_node_id")
	}
	lookupID := pickLookup(z, nodes, req.LookupNodeID, nil)
	sim := req.Simulate
	// Global zones (contract v44): a stand-in client address or location.
	geo := geoClaimsOf(req)
	var claims *simClaims
	hc := s.testClient()
	if sim != nil {
		res := cloneSim(sim)
		out.Simulation = res
		switch sim.Scenario {
		case apiv1.SimCombined:
			var done bool
			if lookupID, claims, done, err = combinedSim(z, nodes, lookupID, res, &out); err != nil {
				return apiv1.RouteTest{}, err
			} else if done {
				return out, nil
			}
		case apiv1.SimLookupOffline:
			for _, n := range res.NodeIDs {
				if !contains(z.LookupNodeIDs, n) {
					return apiv1.RouteTest{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "node %s is not a lookup of this zone", n).WithField("simulate.node_ids")
				}
			}
			if len(res.NodeIDs) == 0 {
				res.NodeIDs = []string{lookupID}
			}
			out.BaselineNodeID, out.SkippedLookups = lookupID, res.NodeIDs
			lookupID = pickLookup(z, nodes, "", res.NodeIDs)
			if lookupID == "" {
				out.Lookup.Error = "no other lookup host of this zone is left: clients resolving the zone hostname get no answer"
				out.Outcome = apiv1.RouteTestLookupUnreachable
				return out, nil
			}
		default:
			// The edge the lookup chooses without the simulation (baseline)
			// is the default edge to fail.
			if base, _, _ := s.askLookup(ctx, hc, signer, nodes[lookupID], z, u, nil, req.ClientNetwork, geo); base != nil {
				out.BaselineNodeID = base.SelectedNodeID
			}
			if len(res.NodeIDs) == 0 && sim.Scenario != apiv1.SimSiteUnavailable {
				if out.BaselineNodeID == "" {
					return apiv1.RouteTest{}, apiv1.NewError(apiv1.CodeFailedPrecondition,
						"the lookup selects no edge for this URL, so there is no edge to fail; choose edges or test the URL without a simulation").WithField("simulate.node_ids")
				}
				res.NodeIDs = []string{out.BaselineNodeID}
			}
			claims = &simClaims{SiteDown: sim.Scenario == apiv1.SimSiteUnavailable}
			if sim.Scenario == apiv1.SimEdgeOffline {
				claims.Offline = res.NodeIDs
			} else {
				claims.Stale = res.NodeIDs
			}
		}
	}

	ln := nodes[lookupID]
	out.Lookup.NodeID, out.Lookup.Name = lookupID, ln.Name
	out.Lookup.Address = s.listener(ln, apiv1.NodeListenerLookupHTTP)
	if out.Lookup.Address == "" {
		out.Lookup.Error = "the lookup has not reported a lookup listener address (is it running and connected?)"
		out.Outcome = apiv1.RouteTestLookupUnreachable
		return out, nil
	}
	trace, res, err := s.askLookup(ctx, hc, signer, ln, z, u, claims, req.ClientNetwork, geo)
	out.Lookup.ElapsedMS = res.elapsed
	if err != nil {
		if ae, ok := err.(*apiv1.Error); ok {
			return apiv1.RouteTest{}, ae
		}
		out.Lookup.Error = err.Error()
		out.Outcome = apiv1.RouteTestLookupUnreachable
		return out, nil
	}
	out.Lookup.Status, out.Lookup.Headers = res.status, res.headers
	if trace != nil {
		out.Trace = trace
		// These describe the trace body, not what a client gets.
		delete(out.Lookup.Headers, "Content-Type")
		delete(out.Lookup.Headers, "Content-Length")
	} else {
		out.Lookup.Preview = res.preview
	}
	if !simHonored(claims, trace) {
		// Never present a real decision as a simulated one.
		return apiv1.RouteTest{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"lookup %s does not support %s; upgrade it or test without a simulation", ln.Name, simKind(claims)).WithField("simulate")
	}
	out.ClientNetwork = req.ClientNetwork
	if trace != nil {
		if req.ClientNetwork != "" && trace.ClientNetwork != req.ClientNetwork {
			// Card PD3 gap: never present an address-based decision as the
			// asked network's.
			return apiv1.RouteTest{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"lookup %s does not support a client network; upgrade it or test without one", ln.Name).WithField("client_network")
		}
		out.ClientNetwork = trace.ClientNetwork
		if geo != nil && z.Global() && trace.Geo == nil {
			return apiv1.RouteTest{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"lookup %s does not route global zones by location; upgrade it or test without client_ip/client_location", ln.Name).WithField("client_ip")
		}
	}
	if res.status != http.StatusTemporaryRedirect {
		out.Outcome = apiv1.RouteTestRejected
		return out, nil
	}
	if req.TraceOnly {
		out.Outcome = apiv1.RouteTestServed
		return out, nil
	}

	// The edge: the redirect target, reached at the edge node's own
	// listener (edge host names need not resolve from the controller).
	loc, err := u.Parse(res.location)
	edge := &apiv1.RouteTestHop{}
	out.Edge, out.Outcome = edge, apiv1.RouteTestEdgeFailed
	if err != nil || (loc.Scheme != "http" && loc.Scheme != "https") {
		edge.Error = "the lookup sent an invalid Location"
		return out, nil
	}
	edge.URL = loc.String()
	selected := ""
	if trace != nil {
		selected = trace.SelectedNodeID
	}
	en, ok := edgeNode(nodes, z.EdgeDomain, loc.Hostname(), selected)
	if !ok {
		edge.Error = "no edge node answers " + loc.Hostname()
		return out, nil
	}
	kind := apiv1.NodeListenerEdgeHTTP
	if loc.Scheme == "https" {
		kind = apiv1.NodeListenerEdgeHTTPS
	}
	edge.NodeID, edge.Name, edge.Address = en.ID, en.Name, s.listener(en, kind)
	if edge.Address == "" {
		edge.Error = "the edge has not reported an " + string(kind) + " listener address"
		return out, nil
	}
	r2, body, elapsed, err := s.hop(ctx, hc, method, edge.Address, loc, nil, apiv1.MaxRouteTestBody)
	edge.ElapsedMS = elapsed
	if err != nil {
		edge.Error = err.Error()
		return out, nil
	}
	edge.Status, edge.Headers = r2.StatusCode, pickHeaders(r2.Header)
	edge.BodyBytes, edge.Truncated = int64(len(body)), len(body) >= apiv1.MaxRouteTestBody && r2.ContentLength != int64(len(body))
	if len(body) > 0 {
		sum := sha256.Sum256(body)
		edge.SHA256 = "sha256:" + hex.EncodeToString(sum[:])
		edge.Preview = preview(r2.Header, body)
	}
	if r2.StatusCode < 400 {
		out.Outcome = apiv1.RouteTestServed
	}
	return out, nil
}

// testSetup loads zone id, every node and the trace signer.
func (s *Service) testSetup(ctx context.Context, id string) (apiv1.ZoneRoute, map[string]apiv1.NodeIdentity, crypto.Signer, error) {
	var (
		z     apiv1.ZoneRoute
		nodes = map[string]apiv1.NodeIdentity{}
	)
	if err := validID(id, apiv1.PrefixZone, "id"); err != nil {
		return z, nil, nil, err
	}
	if s.opts.TraceSigner == nil {
		return z, nil, nil, apiv1.NewError(apiv1.CodeUnavailable, "route tests are not available on this controller")
	}
	signer, err := s.opts.TraceSigner()
	if err != nil {
		return z, nil, nil, err
	}
	st, err := s.store()
	if err != nil {
		return z, nil, nil, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		if z, err = loadRoute(r, id); err != nil {
			return err
		}
		return listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
			var n apiv1.NodeIdentity
			if err := json.Unmarshal(res.Data, &n); err != nil {
				return apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
			}
			nodes[n.ID] = n
			return nil
		})
	})
	return z, nodes, signer, err
}

// pickLookup returns want, or the first lookup of z outside skip that
// reported its listener (then the first outside skip; "" when none).
func pickLookup(z apiv1.ZoneRoute, nodes map[string]apiv1.NodeIdentity, want string, skip []string) string {
	if want != "" {
		return want
	}
	first := ""
	for _, l := range z.LookupNodeIDs {
		if contains(skip, l) {
			continue
		}
		if apiv1.ListenerAddress(nodes[l].Listeners, apiv1.NodeListenerLookupHTTP) != "" {
			return l
		}
		if first == "" {
			first = l
		}
	}
	return first
}

// lookupAnswer is the client-visible part of a lookup's answer.
type lookupAnswer struct {
	status   int
	headers  map[string]string
	location string
	preview  string
	elapsed  int64
}

// askLookup sends one traced GET for u to lookup ln (claims: an optional
// simulation; cn: the client's network, empty: by the controller's
// address). The lookup is always asked with GET: its answer does not
// depend on the method, and a HEAD answer could not carry the trace.
func (s *Service) askLookup(ctx context.Context, hc *http.Client, signer crypto.Signer, ln apiv1.NodeIdentity, z apiv1.ZoneRoute, u *url.URL, claims *simClaims, cn apiv1.ClientNetwork, geo *geoClaims) (*apiv1.RouteTrace, lookupAnswer, error) {
	var a lookupAnswer
	addr := s.listener(ln, apiv1.NodeListenerLookupHTTP)
	if addr == "" {
		return nil, a, errors.New("the lookup has not reported a lookup listener address")
	}
	tok, err := signClaims(signer, traceClaims{Host: z.Hostname, URI: u.RequestURI(), Sim: claims, Client: cn, Geo: geo}, s.now())
	if err != nil {
		return nil, a, apiv1.Wrap(apiv1.CodeInternal, err, "sign trace token")
	}
	res, body, elapsed, err := s.hop(ctx, hc, http.MethodGet, addr, u, map[string]string{apiv1.TraceHeader: tok}, 256<<10)
	a.elapsed = elapsed
	if err != nil {
		return nil, a, err
	}
	a.status, a.headers, a.location = res.StatusCode, pickHeaders(res.Header), res.Header.Get("Location")
	var trace apiv1.RouteTrace
	if apiv1.Decode(body, apiv1.SchemaRouteTrace, &trace) == nil {
		return &trace, a, nil
	}
	a.preview = preview(res.Header, body)
	return nil, a, nil
}

// geoClaimsOf is a route test's stand-in client for global zones
// (contract v44; nil: none).
func geoClaimsOf(req apiv1.RouteTestRequest) *geoClaims {
	switch {
	case req.ClientLocation != nil:
		lat, lon := req.ClientLocation.Latitude, req.ClientLocation.Longitude
		return &geoClaims{Lat: &lat, Lon: &lon}
	case req.ClientIP != "":
		return &geoClaims{IP: req.ClientIP}
	}
	return nil
}

// ListFiles lists the entries directly below dir (a request path ending in
// /) of zone id as one lookup's replica index has them
// (GET /api/v1/zones/{id}/files). The controller holds no file lists.
func (s *Service) ListFiles(ctx context.Context, id, dir, lookupID string) (apiv1.RouteFiles, error) {
	z, nodes, signer, err := s.testSetup(ctx, id)
	if err != nil {
		return apiv1.RouteFiles{}, err
	}
	if dir == "" {
		dir = "/"
	}
	if !strings.HasPrefix(dir, "/") || !strings.HasSuffix(dir, "/") || len(dir) > apiv1.MaxRouteTestPath || strings.ContainsAny(dir, "?#\\") {
		return apiv1.RouteFiles{}, apiv1.NewError(apiv1.CodeInvalidArgument, "dir must be a request path starting and ending with /").WithField("dir")
	}
	if lookupID != "" && !contains(z.LookupNodeIDs, lookupID) {
		return apiv1.RouteFiles{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "node %s is not a lookup of this zone", lookupID).WithField("lookup_node_id")
	}
	ln := nodes[pickLookup(z, nodes, lookupID, nil)]
	addr := s.listener(ln, apiv1.NodeListenerLookupHTTP)
	if addr == "" {
		return apiv1.RouteFiles{}, apiv1.NewError(apiv1.CodeUnavailable, "no lookup of this zone has reported its listener address")
	}
	u := &url.URL{Scheme: "http", Host: z.Hostname, Path: dir}
	tok, err := signClaims(signer, traceClaims{Host: z.Hostname, URI: u.RequestURI(), List: true}, s.now())
	if err != nil {
		return apiv1.RouteFiles{}, apiv1.Wrap(apiv1.CodeInternal, err, "sign listing token")
	}
	res, body, _, err := s.hop(ctx, s.testClient(), http.MethodGet, addr, u, map[string]string{apiv1.TraceHeader: tok}, 1<<20)
	if err != nil {
		return apiv1.RouteFiles{}, apiv1.Errorf(apiv1.CodeUnavailable, "lookup %s: %v", ln.Name, err)
	}
	var out apiv1.RouteFiles
	if res.StatusCode == http.StatusOK && apiv1.Decode(body, apiv1.SchemaRouteFiles, &out) == nil {
		return out, nil
	}
	var env apiv1.ErrorEnvelope
	if json.Unmarshal(body, &env) == nil && env.Error != nil {
		if res.StatusCode == http.StatusNotFound {
			return apiv1.RouteFiles{}, apiv1.Errorf(apiv1.CodeNotFound, "lookup %s: %s", ln.Name, env.Error.Message).WithField("dir")
		}
		return apiv1.RouteFiles{}, apiv1.Errorf(apiv1.CodeUnavailable, "lookup %s: %s", ln.Name, env.Error.Message)
	}
	// A lookup without listing support answers the directory normally.
	return apiv1.RouteFiles{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "lookup %s does not support file listings; upgrade it or type a path", ln.Name)
}

// hop sends one method request for u to addr (Host stays u.Host) with hdr
// and reads at most max body bytes.
func (s *Service) hop(ctx context.Context, hc *http.Client, method, addr string, u *url.URL, hdr map[string]string, max int) (*http.Response, []byte, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultTestTimeout)
	defer cancel()
	target := *u
	target.Host = addr
	req, err := http.NewRequestWithContext(ctx, method, target.String(), nil)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Host = u.Host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", "eridian-route-test")
	if u.Scheme == "https" {
		// Verify the edge certificate for the edge host name, not the
		// address dialed.
		t, ok := hc.Transport.(*http.Transport)
		if ok {
			t = t.Clone()
			if t.TLSClientConfig == nil {
				t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			}
			t.TLSClientConfig.ServerName = u.Hostname()
			c := *hc
			c.Transport = t
			hc = &c
		}
	}
	start := time.Now()
	res, err := hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, nil, time.Since(start).Milliseconds(), err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, int64(max)))
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		return nil, nil, elapsed, err
	}
	return res, body, elapsed, nil
}

// edgeNode finds the edge node addressed as host under domain, preferring
// the lookup's selection.
func edgeNode(nodes map[string]apiv1.NodeIdentity, domain, host, selected string) (apiv1.NodeIdentity, bool) {
	host = apiv1.NormalizeDomain(host)
	if n, ok := nodes[selected]; ok && apiv1.EdgeHost(n, domain) == host {
		return n, true
	}
	for _, n := range nodes {
		if n.Membership == apiv1.MembershipApproved && contains(n.Roles, apiv1.RoleEdge) && apiv1.EdgeHost(n, domain) == host {
			return n, true
		}
	}
	return apiv1.NodeIdentity{}, false
}

func contains[T comparable](s []T, v T) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func pickHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for _, k := range probeHeaders {
		if v := h.Get(k); v != "" {
			if len(v) > 512 {
				v = v[:512]
			}
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// preview returns the start of a textual body.
func preview(h http.Header, body []byte) string {
	mt, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	textual := strings.HasPrefix(mt, "text/") || mt == "application/json" || mt == "application/javascript" ||
		strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml") || mt == "application/xml"
	if !textual || len(body) == 0 {
		return ""
	}
	b := body[:min(len(body), apiv1.MaxRouteTestPrev)]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r >= 0x20 && r != 0x7f {
			return r
		}
		return -1
	}, string(b))
}
