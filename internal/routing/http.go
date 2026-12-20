package routing

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const maxBody = 64 << 10

func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, want, v)
}

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func handler(f func(w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := f(w, r); err != nil {
			httpapi.WriteError(w, err)
		}
	}
}

func writeDoc(w http.ResponseWriter, status int, rev uint64, v any) {
	if rev > 0 {
		w.Header().Set("ETag", apiv1.ETag(rev))
	}
	httpapi.WriteJSON(w, status, v)
}

// Routes registers the zone route API on the controller's /api/ mux
// (behind auth.Service.Protect; session + CSRF; cluster.read / cluster.edit):
//
//	GET    /api/v1/zones            Page[eridian.zone_route/v1] (after, limit, service_id)
//	POST   /api/v1/zones            eridian.zone_route_request/v1 -> 201 eridian.zone_route/v1
//	GET    /api/v1/zones/{id}       eridian.zone_route/v1 + ETag
//	PUT    /api/v1/zones/{id}       If-Match + eridian.zone_route_request/v1 -> eridian.zone_route/v1
//	DELETE /api/v1/zones/{id}       If-Match -> 204
//	POST   /api/v1/zones/{id}/test  eridian.route_test_request/v1 -> eridian.route_test/v1 (card 17)
//	POST   /api/v1/zones/{id}/route-preview  eridian.route_preview_request/v1 -> eridian.route_preview/v1 (card PG1)
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	read := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterRead, handler(f))
	}
	edit := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterEdit, handler(f))
	}
	mux.Handle("GET /api/v1/zones", read(func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
			}
			limit = n
		}
		svc := q.Get("service_id")
		if svc != "" {
			if err := validID(svc, apiv1.PrefixService, "service_id"); err != nil {
				return err
			}
		}
		items, err := s.ListRoutes(r.Context(), q.Get("after"), limit, svc)
		if err != nil {
			return err
		}
		p := apiv1.Page[apiv1.ZoneRoute]{Items: items}
		if p.Items == nil {
			p.Items = []apiv1.ZoneRoute{}
		}
		if n := len(items); n > 0 && n == pageLimit(limit) {
			p.NextCursor = items[n-1].ID
		}
		httpapi.WriteJSON(w, http.StatusOK, p)
		return nil
	}))
	mux.Handle("POST /api/v1/zones", edit(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.ZoneRouteRequest
		if err := readJSON(w, r, apiv1.SchemaZoneRouteRequest, &req); err != nil {
			return err
		}
		z, err := s.CreateRoute(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusCreated, z.Revision, z)
		return nil
	}))
	mux.Handle("GET /api/v1/zones/{id}", read(func(w http.ResponseWriter, r *http.Request) error {
		z, err := s.GetRoute(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, z.Revision, z)
		return nil
	}))
	mux.Handle("PUT /api/v1/zones/{id}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.ZoneRouteRequest
		if err := readJSON(w, r, apiv1.SchemaZoneRouteRequest, &req); err != nil {
			return err
		}
		z, err := s.UpdateRoute(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, z.Revision, z)
		return nil
	}))
	mux.Handle("DELETE /api/v1/zones/{id}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		if err := s.DeleteRoute(r.Context(), actor(r), r.PathValue("id"), rev); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	// Route tests send real requests to the zone's lookup and the edge it
	// selects; they change nothing, so cluster.read suffices.
	mux.Handle("POST /api/v1/zones/{id}/test", read(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.RouteTestRequest
		if err := readJSON(w, r, apiv1.SchemaRouteTestRequest, &req); err != nil {
			return err
		}
		res, err := s.TestRoute(r.Context(), r.PathValue("id"), req)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, res)
		return nil
	}))
	// File listings (card 29) come from a lookup's replica index: the
	// entries directly below dir, for the console's file choices.
	mux.Handle("GET /api/v1/zones/{id}/files", read(func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		res, err := s.ListFiles(r.Context(), r.PathValue("id"), q.Get("dir"), q.Get("lookup_node_id"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, res)
		return nil
	}))
	// Route previews (card PG1) replay a burst dry on a lookup.
	mux.Handle("POST /api/v1/zones/{id}/route-preview", read(s.previewHandler(a)))
}
