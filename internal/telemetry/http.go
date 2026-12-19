package telemetry

import (
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

// Routes registers the telemetry API on the controller's /api/ mux
// (behind auth.Service.Protect; cluster.read):
//
//	GET /api/v1/telemetry?range=15m|1h|6h|24h               eridian.fleet_telemetry/v1 (15m: 60 s buckets)
//	GET /api/v1/nodes/{id}/telemetry?range=                 eridian.node_telemetry/v1
//	GET /api/v1/telemetry/links?node=&site=&from_site=&to_site=&state=&share=&after=&limit=       eridian.link_health_page/v1
//	    share (card 42c): only links between two members of the share
//	GET /api/v1/telemetry/links/{from}/{to}?range=          eridian.link_telemetry/v1
//	GET /api/v1/telemetry/site-links?site=&from_site=&to_site=&state=&after=&limit=        eridian.link_health_page/v1
//	GET /api/v1/telemetry/site-links/{from}/{to}?range=     eridian.link_telemetry/v1 (site "none": no site)
//	GET /api/v1/telemetry/services                          eridian.service_rates/v1 (v25 console)
//	GET /api/v1/telemetry/shares                            eridian.share_rates/v1
//	GET /api/v1/telemetry/events?after=&limit=              eridian.cdn_event_page/v1 (latency incidents, newest first)
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	get := func(pattern string, f func(r *http.Request) (any, error)) {
		mux.Handle("GET "+pattern, a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			doc, err := f(r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			httpapi.WriteJSON(w, http.StatusOK, doc)
		})))
	}
	rng := func(r *http.Request) apiv1.TelemetryRange { return apiv1.TelemetryRange(r.URL.Query().Get("range")) }
	get("/api/v1/telemetry", func(r *http.Request) (any, error) { return s.Fleet(rng(r)) })
	get("/api/v1/nodes/{id}/telemetry", func(r *http.Request) (any, error) { return s.Node(r.PathValue("id"), rng(r)) })
	get("/api/v1/telemetry/links", func(r *http.Request) (any, error) {
		q, after, limit, err := listParams(r)
		if err != nil {
			return nil, err
		}
		if q.Share = r.URL.Query().Get("share"); q.Share != "" {
			if err := q.validate(); err != nil {
				return nil, err
			}
			if s.opts.ShareMembers == nil {
				return nil, apiv1.NewError(apiv1.CodeUnavailable, "share filter unavailable").WithField("share")
			}
			if q.Members, err = s.opts.ShareMembers(r.Context(), q.Share); err != nil {
				return nil, err
			}
		}
		return s.Links(q, after, limit)
	})
	get("/api/v1/telemetry/links/{from}/{to}", func(r *http.Request) (any, error) {
		return s.Link(r.PathValue("from"), r.PathValue("to"), rng(r))
	})
	get("/api/v1/telemetry/site-links", func(r *http.Request) (any, error) {
		q, after, limit, err := listParams(r)
		if err != nil {
			return nil, err
		}
		return s.SiteLinks(q, after, limit)
	})
	get("/api/v1/telemetry/site-links/{from}/{to}", func(r *http.Request) (any, error) {
		return s.SiteLink(r.PathValue("from"), r.PathValue("to"), rng(r))
	})
	get("/api/v1/telemetry/services", func(r *http.Request) (any, error) { return s.ServiceRates(), nil })
	get("/api/v1/telemetry/shares", func(r *http.Request) (any, error) { return s.ShareRates(), nil })
	get("/api/v1/telemetry/events", func(r *http.Request) (any, error) {
		_, after, limit, err := listParams(r)
		if err != nil {
			return nil, err
		}
		s.Drain()
		return s.Events(after, limit)
	})
}

func listParams(r *http.Request) (LinkQuery, string, int, error) {
	v := r.URL.Query()
	q := LinkQuery{Node: v.Get("node"), Site: v.Get("site"), FromSite: v.Get("from_site"), ToSite: v.Get("to_site"),
		State: apiv1.LinkState(v.Get("state"))}
	limit := 0
	if l := v.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 {
			return q, "", 0, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
		}
		limit = n
	}
	return q, v.Get("after"), limit, nil
}
