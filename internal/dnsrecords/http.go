package dnsrecords

import (
	"io"
	"mime"
	"net/http"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const maxBody = 16 << 10

func handler(f func(w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := f(w, r); err != nil {
			httpapi.WriteError(w, err)
		}
	}
}

// Routes registers the managed zone DNS API on the controller's /api/ mux
// (behind auth.Service.Protect; cluster.read / cluster.edit like the zone
// routes):
//
//	GET  /api/v1/zones/{id}/dns        eridian.zone_dns_status/v1
//	POST /api/v1/zones/{id}/dns/sync   (no body) -> eridian.zone_dns_status/v1 after a pass;
//	POST /api/v1/zones/{id}/dns/adopt  eridian.zone_dns_adopt/v1 -> eridian.zone_dns_status/v1 after a pass;
//	                                   dns.edit as well when the zone's provider is kind eridian
//	                                   (Adopt, hostedAdopt: card D8 F3 residual)
//	                                   zone's previous DNS provider (card D4) instead
//	POST /api/v1/zones/{id}/dns/adopt  eridian.zone_dns_adopt/v1 -> eridian.zone_dns_status/v1 after a pass
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	read := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterRead, handler(f))
	}
	edit := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterEdit, handler(f))
	}
	write := func(w http.ResponseWriter, st apiv1.ZoneDNSStatus, err error) error {
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, st)
		return nil
	}
	mux.Handle("GET /api/v1/zones/{id}/dns", read(func(w http.ResponseWriter, r *http.Request) error {
		st, err := s.Status(r.Context(), r.PathValue("id"))
		return write(w, st, err)
	}))
	mux.Handle("POST /api/v1/zones/{id}/dns/sync", edit(func(w http.ResponseWriter, r *http.Request) error {
		if r.URL.Query().Get("remove_previous") == "true" {
			p, _ := auth.PrincipalFrom(r.Context())
			st, err := s.RemovePrevious(r.Context(), p.Actor(), r.PathValue("id"))
			return write(w, st, err)
		}
		st, err := s.Sync(r.Context(), r.PathValue("id"))
		return write(w, st, err)
	}))
	mux.Handle("POST /api/v1/zones/{id}/dns/adopt", edit(func(w http.ResponseWriter, r *http.Request) error {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
		}
		var req apiv1.ZoneDNSAdopt
		if err := apiv1.Decode(body, apiv1.SchemaZoneDNSAdopt, &req); err != nil {
			return err
		}
		p, _ := auth.PrincipalFrom(r.Context())
		st, err := s.Adopt(r.Context(), p.Actor(), r.PathValue("id"), req)
		return write(w, st, err)
	}))
}
