package fleet

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

// maxActionBody fits MaxFleetAction targets with fingerprints.
const maxActionBody = 512 << 10

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, want, v)
}

// ParseQuery reads FleetQuery from URL parameters q, site, group, share,
// membership, delivery, maintenance (true/false), connectivity, role,
// version, os and reach (node_dials/controller_dials).
func ParseQuery(r *http.Request) (apiv1.FleetQuery, error) {
	v := r.URL.Query()
	q := apiv1.FleetQuery{
		Q: v.Get("q"), SiteID: v.Get("site"), GroupID: v.Get("group"), ShareID: v.Get("share"),
		Membership: apiv1.MembershipState(v.Get("membership")), Delivery: apiv1.DeliveryState(v.Get("delivery")),
		Connectivity: apiv1.Connectivity(v.Get("connectivity")), Role: apiv1.Role(v.Get("role")),
		Version: v.Get("version"), OS: v.Get("os"), Reach: apiv1.ReachMode(v.Get("reach")),
	}
	if m := v.Get("maintenance"); m != "" {
		b, err := strconv.ParseBool(m)
		if err != nil {
			return q, apiv1.NewError(apiv1.CodeInvalidArgument, "maintenance must be true or false").WithField("maintenance")
		}
		q.Maintenance = &b
	}
	return q, q.Validate()
}

// Routes registers the fleet API on the controller's /api/ mux (behind
// auth.Service.Protect; session + CSRF):
//
//	GET  /api/v1/fleet                     eridian.fleet_page/v1 (after, limit, q, site, group, share,
//	                                       membership, delivery, maintenance, connectivity, role, version, os, reach)
//	POST /api/v1/fleet/actions             eridian.fleet_action/v1 -> eridian.fleet_action_result/v1
//	POST /api/v1/nodes/{id}/decommission   If-Match -> eridian.node/v1 (delivery must be held)
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	mux.Handle("GET /api/v1/fleet", a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, err := ParseQuery(r)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		limit := 0
		if v := r.URL.Query().Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit"))
				return
			}
			limit = n
		}
		p, err := s.List(r.Context(), q, r.URL.Query().Get("after"), limit)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, p)
	})))
	mux.Handle("POST /api/v1/fleet/actions", a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.FleetAction
		if err := readJSON(w, r, maxActionBody, apiv1.SchemaFleetAction, &req); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		res, err := s.Apply(r.Context(), actor(r), req)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, res)
	})))
	mux.Handle("POST /api/v1/nodes/{id}/decommission", a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rev := uint64(0)
		if v := r.Header.Get("If-Match"); v != "" {
			var err error
			if rev, err = apiv1.ParseETag(v); err != nil {
				httpapi.WriteError(w, err)
				return
			}
		}
		if rev == 0 {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match with the current revision is required").WithField("If-Match"))
			return
		}
		id := r.PathValue("id")
		if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
			httpapi.WriteError(w, err.(*apiv1.Error).WithField("id"))
			return
		}
		n, detail, err := s.Decommission(r.Context(), actor(r), id, rev, "")
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		s.ctl.Notify()
		if detail != "" {
			w.Header().Set("Eridian-Detail", detail)
		}
		w.Header().Set("ETag", apiv1.ETag(n.Revision))
		httpapi.WriteJSON(w, http.StatusOK, n)
	})))
}
