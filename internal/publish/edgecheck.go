package publish

import (
	"context"
	"crypto/tls"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
	"eridian/internal/urlsign"
)

// The edge check (contract v47, section 11.4) explains what an edge would do
// with a request. It compiles the settings and runs the steps of the edge's
// own pipeline (Edge.serve) against a writer that only records, so its
// answers cannot drift from what edges do. It contacts no edge and no
// origin, and writes nothing.

// checkKeys and checkCountries give the check what edges hold in memory:
// signing keys and the country database. nil: the step is reported as not
// checked.
func (s *Service) checkCountries() CountryDB {
	if db := s.opts.Countries; db != nil && db.SHA256() != "" {
		return db
	}
	return nil // not loaded: not checked, never passed
}

// heldKeys are signing keys read for one check.
type heldKeys map[string][]byte

func (k heldKeys) URLKey(id string) ([]byte, bool) { b, ok := k[id]; return b, ok }

func (s *Service) checkKeys(r *store.ReadTx, svc *apiv1.NodeService) URLKeys {
	if svc.SignedURLs == nil || s.urlKeys == nil {
		return nil
	}
	out := heldKeys{}
	for _, id := range svc.SignedURLs.KeyIDs {
		// A key that cannot be read is missing here as it is on an edge.
		if b, err := s.urlKeys.ReadTx(r, id, apiv1.CredentialKindURLSigning); err == nil {
			if key, err := openURLKey(b); err == nil {
				out[id] = key
			}
		}
	}
	return out
}

const edgeCheckNote = "worked out by the controller from the stored settings; no server was asked. " +
	"Not checked: whether the file exists, rate limits, and whether servers are up and have these settings."

// recorder is a response writer that keeps status and headers.
type recorder struct {
	h      http.Header
	status int
}

func (w *recorder) Header() http.Header { return w.h }
func (w *recorder) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *recorder) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return len(p), nil
}

// EdgeCheck checks req against service id, or its draft req.DraftID. The
// caller has checked the customer scope of both.
func (s *Service) EdgeCheck(ctx context.Context, id string, req apiv1.EdgeCheckRequest) (apiv1.EdgeCheck, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.EdgeCheck{}, err
	}
	var out apiv1.EdgeCheck
	err = st.View(ctx, func(r *store.ReadTx) error {
		cur, err := loadServiceOpt(r, id)
		if err != nil {
			return err
		}
		var sv apiv1.Service
		if req.DraftID != "" {
			d, err := loadDraft(r, req.DraftID)
			if err != nil {
				return err
			}
			rev := uint64(1)
			if cur != nil {
				rev = cur.Revision + 1
			}
			sv = d.Spec.Service(id, rev)
			if err := sv.Validate(); err != nil {
				return err
			}
		} else if cur == nil {
			return apiv1.Errorf(apiv1.CodeNotFound, "%s %s not found", apiv1.ResourceService, id)
		} else {
			sv = *cur
		}
		pol, svcs, err := s.edgePolicy(r, &sv)
		if err != nil {
			return err
		}
		ns := pol.deliver(sv)
		if s.opts.Tenancy != nil {
			if ns.Suspended, err = s.opts.Tenancy.Suspension(r, sv.CustomerID); err != nil {
				return err
			}
		}
		out, err = s.edgeCheck(ctx, &ns, svcs, s.checkKeys(r, &ns), req)
		if err != nil {
			return err
		}
		out.DraftID = req.DraftID
		if req.DraftID == "" {
			ro, err := ReadRollouts(r)
			if err != nil {
				return err
			}
			ro.Previous(sv, func(*apiv1.Service) {
				out.Notes = append(out.Notes, "a rollout is in progress: servers of later stages still use the previous version of this service")
			})
		}
		return nil
	})
	return out, err
}

// edgeCheck runs the steps in the order of Edge.serve. others are the
// stored services, for the route; keys the signing keys, nil: none.
func (s *Service) edgeCheck(ctx context.Context, svc *apiv1.NodeService, others []apiv1.Service, keys URLKeys, req apiv1.EdgeCheckRequest) (apiv1.EdgeCheck, error) {
	u, err := url.Parse(req.URL)
	if err != nil { // Validate has parsed it; the error would repeat the URL
		return apiv1.EdgeCheck{}, apiv1.NewError(apiv1.CodeInvalidArgument, "invalid url").WithField("url")
	}
	if u.Path == "" {
		u.Path = "/"
	}
	out := apiv1.EdgeCheck{Schema: apiv1.SchemaEdgeCheck, ServiceID: svc.ServiceID, Revision: svc.Revision, Complete: true,
		Steps: []apiv1.EdgeCheckStep{}, Headers: []apiv1.HeaderValue{}, Notes: []string{edgeCheckNote}}
	step := func(name string, res apiv1.EdgeCheckResult, reason, msg string) {
		out.Steps = append(out.Steps, apiv1.EdgeCheckStep{Step: name, Result: res, Reason: reason, Message: msg})
		if res == apiv1.EdgeCheckNotChecked {
			out.Complete = false
		}
	}

	kind := apiv1.ListenerKind(u.Scheme)
	host := requestHost(u.Host)
	if reason, msg := checkRoute(mayReadService(ctx), svc, others, kind, host, u.Path); reason != "" {
		step(apiv1.EdgeStepRoute, apiv1.EdgeCheckStop, reason, msg)
		return out, nil
	}
	step(apiv1.EdgeStepRoute, apiv1.EdgeCheckPass, "", "")

	r := (&http.Request{Method: req.Method, URL: u, Host: u.Host, Header: http.Header{}, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		RequestURI: u.RequestURI(), Body: http.NoBody}).WithContext(ctx)
	if r.Method == "" {
		r.Method = http.MethodGet
	}
	if kind == apiv1.ListenerHTTPS {
		r.TLS = &tls.ConnectionState{ServerName: host}
	}
	if req.ClientIP != "" {
		r.RemoteAddr = net.JoinHostPort(req.ClientIP, "0")
	}
	if req.AcceptEncoding != "" {
		r.Header.Set("Accept-Encoding", req.AcceptEncoding)
	}
	if req.Origin != "" {
		r.Header.Set("Origin", req.Origin)
		if r.Method == http.MethodOptions {
			r.Header.Set("Access-Control-Request-Method", http.MethodGet)
		}
	}

	e := &Edge{Keys: keys, Countries: s.checkCountries(), Now: s.opts.Now, Features: s.opts.BuiltFeatures, Log: slog.New(slog.DiscardHandler)}
	rt := &route{svc: *svc, needs: svc.Needs()}
	if rt.rules, err = compileEdge(&rt.svc, func(error) {}); err != nil {
		return out, err
	}
	st := &reqState{edge: e, kind: kind, host: host, rt: rt, query: u.RawQuery, rawQuery: u.RawQuery}
	var (
		rec *recorder
		w   http.ResponseWriter
	)
	fresh := func() {
		rec = &recorder{h: http.Header{}}
		w, st.reason = e.wrapHeaders(rec, r, st), ""
	}
	fresh()
	finish := func() (apiv1.EdgeCheck, error) {
		out.Status, out.Location = rec.status, rec.h.Get("Location")
		for _, k := range slices.Sorted(maps.Keys(rec.h)) {
			for _, v := range rec.h[k] {
				out.Headers = append(out.Headers, apiv1.HeaderValue{Name: k, Value: v})
			}
		}
		return out, nil
	}
	// run runs one step of the pipeline and reports whether it answered.
	run := func(name string, used bool, f func() bool) bool {
		switch {
		case !used:
			step(name, apiv1.EdgeCheckNotUsed, "", "")
		case f():
			step(name, apiv1.EdgeCheckStop, st.reason, "")
			return true
		default:
			step(name, apiv1.EdgeCheckPass, "", "")
		}
		return false
	}
	redirect := func(target string) { http.Redirect(w, r, target, http.StatusPermanentRedirect) }

	if run(apiv1.EdgeStepProtectedPath, len(rt.rules.guards) > 0, func() bool {
		if !guards(rt.rules.guards, u.Path) {
			return false
		}
		rec = &recorder{h: http.Header{}} // edges refuse here before the headers step
		e.refuse(rec, st, reasonPathProtected, "")
		return true
	}) || run(apiv1.EdgeStepMethod, true, func() bool { return checkMethod(w, r, st) }) ||
		run(apiv1.EdgeStepSuspended, svc.Suspended != "", func() bool {
			e.refuse(w, st, string(svc.Suspended), "")
			return true
		}) {
		return finish()
	}

	// Access rules (E): Edge.checkAccess.
	switch {
	case svc.Access != nil && !(s.built(apiv1.FeatureAccessRules) && s.built(apiv1.FeatureCountryRules)):
		step(apiv1.EdgeStepAccess, apiv1.EdgeCheckNotChecked, "feature_not_built", "this version cannot check access rules")
	case svc.Access != nil && req.ClientIP == "":
		step(apiv1.EdgeStepAccess, apiv1.EdgeCheckNotChecked, "client_ip_missing", "give client_ip to check the access rules")
	case svc.Access.Countries() && e.Countries == nil:
		step(apiv1.EdgeStepAccess, apiv1.EdgeCheckNotChecked, "country_database_missing", "the controller has no country database to check with")
	default:
		if run(apiv1.EdgeStepAccess, svc.Access != nil, func() bool { return e.checkAccess(w, r, st) }) {
			if rec.status != http.StatusServiceUnavailable {
				return finish()
			}
			out.Steps = out.Steps[:len(out.Steps)-1]
			step(apiv1.EdgeStepAccess, apiv1.EdgeCheckNotChecked, "country_database_missing", "the controller has no country database to check with")
			fresh()
		}
	}
	if svc.RateLimit != nil {
		step(apiv1.EdgeStepRateLimit, apiv1.EdgeCheckNotChecked, "counted_on_servers", "each server counts requests itself")
	} else {
		step(apiv1.EdgeStepRateLimit, apiv1.EdgeCheckNotUsed, "", "")
	}

	if run(apiv1.EdgeStepHTTPSRedirect, svc.TLS != nil && svc.TLS.RedirectHTTP && kind == apiv1.ListenerHTTP, func() bool {
		w.Header().Set("Cache-Control", "no-store")
		redirect("https://" + host + u.RequestURI())
		return true
	}) {
		out.Notes = append(out.Notes, "a server with another public HTTPS port adds it to the location")
		return finish()
	}

	// CORS (B): Edge.preflight; the headers of other answers come from
	// Edge.wrapHeaders.
	if svc.CORS != nil && !s.built(apiv1.FeatureCORS) {
		step(apiv1.EdgeStepCORS, apiv1.EdgeCheckNotChecked, "feature_not_built", "this version cannot check CORS")
	} else if run(apiv1.EdgeStepCORS, svc.CORS != nil && req.Origin != "", func() bool { return e.preflight(w, r, st) }) {
		return finish()
	}

	if run(apiv1.EdgeStepPrefixRedirect, u.Path+"/" == svc.PathPrefix, func() bool {
		target := svc.PathPrefix
		if st.rawQuery != "" {
			target += "?" + st.rawQuery
		}
		redirect(target)
		return true
	}) || run(apiv1.EdgeStepEncodedSlash, svc.SignedURLs != nil, func() bool { return e.checkEncodedSlash(w, r, st) }) {
		return finish()
	}

	// Signature (D): Edge.checkSignature.
	switch {
	case svc.SignedURLs != nil && !s.built(apiv1.FeatureSignedURLs):
		step(apiv1.EdgeStepSignature, apiv1.EdgeCheckNotChecked, "feature_not_built", "this version cannot check signatures")
	case svc.SignedURLs != nil && e.Keys == nil:
		step(apiv1.EdgeStepSignature, apiv1.EdgeCheckNotChecked, "signing_keys_missing", "the signing keys are not available for this check")
	default:
		if !run(apiv1.EdgeStepSignature, svc.SignedURLs != nil, func() bool { return e.checkSignature(w, r, st) }) {
			break
		}
		unchecked := func(reason, msg string) {
			out.Steps = out.Steps[:len(out.Steps)-1]
			step(apiv1.EdgeStepSignature, apiv1.EdgeCheckNotChecked, reason, msg)
			fresh()
		}
		if rec.status == http.StatusServiceUnavailable {
			unchecked("signing_keys_missing", "the signing keys are not available for this check")
			break
		}
		// The address is looked at last: the link is good otherwise. Go on as
		// the client it was made for, if there can be one.
		if bound := urlsign.BoundTo(st.rawQuery); req.ClientIP == "" && st.reason == string(urlsign.WrongAddress) && bound.IsValid() {
			unchecked("client_ip_missing", "this link is bound to an address; give client_ip to check it")
			st.client = bound
			if e.checkSignature(w, r, st) {
				return finish()
			}
			st.client = netip.Addr{}
			break
		}
		return finish()
	}

	stopped := run(apiv1.EdgeStepRule, len(rt.rules.rules) > 0, func() bool { return e.applyRule(w, r, st) })
	if last := &out.Steps[len(out.Steps)-1]; st.rule != nil {
		out.Rule = &apiv1.EdgeCheckRule{Index: st.rule.index, Name: st.rule.name}
		if stopped && rec.status == http.StatusNotFound {
			last.Reason, last.Message = "invalid_path", "the rest of this path cannot be carried into a redirect"
		} else if stopped {
			last.Reason = "redirect"
		}
	} else if last.Result == apiv1.EdgeCheckPass {
		last.Reason, last.Message = "no_match", "no rule matches this path"
	}
	if stopped {
		return finish()
	}

	step(apiv1.EdgeStepContent, apiv1.EdgeCheckPass, "", "")
	out.Cache = checkCache(svc, st, s.now())
	w.WriteHeader(http.StatusOK)
	return finish()
}

// checkRoute says why svc does not answer a request ("": it does).
func checkRoute(may func(string) bool, svc *apiv1.NodeService, others []apiv1.Service, kind apiv1.ListenerKind, host, path string) (reason, msg string) {
	covers := func(prefix string) bool { return strings.HasPrefix(path, prefix) || path+"/" == prefix }
	switch {
	case !slices.Contains(svc.Domains, host):
		return "domain", "the host is not a domain of this service"
	case !svc.Binds(kind):
		return "listener", "this service does not answer " + string(kind) + " requests"
	case !covers(svc.PathPrefix):
		return "path_prefix", "the path is not below the path prefix of this service, " + svc.PathPrefix
	}
	for i := range others {
		o := &others[i]
		if o.ID != svc.ServiceID && len(o.PathPrefix) > len(svc.PathPrefix) && slices.Contains(o.Domains, host) &&
			slices.Contains(o.Listeners, kind) && covers(o.PathPrefix) {
			return "other_service", describe(may, o) + " has a longer path prefix and answers this path on the servers that have it"
		}
	}
	return "", ""
}

// checkCache is what Proxy.serve decides about the cache before it asks for
// the object.
func checkCache(svc *apiv1.NodeService, st *reqState, now time.Time) *apiv1.EdgeCheckCache {
	switch {
	case svc.OriginKind != apiv1.OriginProxy:
		return &apiv1.EdgeCheckCache{Mode: apiv1.EdgeCheckShare}
	case st.bypassCache():
		return &apiv1.EdgeCheckCache{Mode: apiv1.EdgeCheckBypass}
	case svc.Cache == nil:
		return &apiv1.EdgeCheckCache{Mode: apiv1.EdgeCheckUncached}
	}
	out := &apiv1.EdgeCheckCache{Mode: apiv1.EdgeCheckCached, TTLFrom: "origin"}
	if st.rule != nil && st.rule.ttl > 0 {
		out.TTLFrom = "rule"
	} else if svc.Cache.OverrideOrigin {
		out.TTLFrom = "service"
	}
	// An answer that says nothing about caching.
	ttl, _ := ruleFreshness(st.rule, svc.Cache, http.Header{}, now)
	out.TTLSeconds = int(ttl / time.Second)
	if n := svc.Cache.Negative; n != nil {
		out.NotFoundTTLSeconds, out.RedirectTTLSeconds = n.NotFoundTTLSeconds, n.RedirectTTLSeconds
	}
	return out
}

// edgeCheckRoutes registers the check, scoped like the service and, with
// draft_id, like the draft: out of scope = not_found.
func (s *Service) edgeCheckRoutes(mux *http.ServeMux, a *auth.Service) {
	mux.Handle("POST /api/v1/services/{id}/edge-check", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		var req apiv1.EdgeCheckRequest
		if err := readJSON(w, r, apiv1.SchemaEdgeCheckRequest, &req); err != nil {
			return err
		}
		sv, err := s.GetService(r.Context(), id)
		switch {
		case err == nil:
			if err := a.CheckCustomer(r, auth.PermServiceRead, sv.CustomerID, apiv1.ResourceService, id); err != nil {
				return err
			}
		case req.DraftID == "" || apiv1.CodeOf(err) != apiv1.CodeNotFound: // a draft may be of a new service
			return err
		}
		if req.DraftID != "" {
			d, err := s.GetDraft(r.Context(), req.DraftID)
			if err != nil {
				return err
			}
			if err := a.CheckCustomer(r, auth.PermServiceRead, d.Spec.CustomerID, apiv1.ResourceServiceDraft, d.ID); err != nil {
				return err
			}
			if d.ServiceID != id {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "the draft belongs to another service").WithField("draft_id")
			}
		}
		out, err := s.EdgeCheck(r.Context(), id, req)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	})))
}
