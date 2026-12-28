package dnshost

import (
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

// maxBody bounds JSON request bodies: a zone file of MaxZoneFileBytes
// JSON-escaped, or a change set of 1000 changes.
const maxBody = 3*apiv1.MaxZoneFileBytes + 64<<10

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
		return 0, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match required").WithField("If-Match")
	}
	return apiv1.ParseETag(v)
}

// Routes registers the DNS API (contract v48 section 8.1; session or API
// credential + CSRF). Reading is dns.read, changes are dns.edit.
//
//	GET    /api/v1/dns/domains                         Page[eridian.dns_domain/v1] (?backend=&q=&limit=&cursor=)
//	POST   /api/v1/dns/domains                         eridian.dns_domain_request/v1 -> 201
//	GET    /api/v1/dns/domains/{id}                    eridian.dns_domain/v1 + ETag
//	PUT    /api/v1/dns/domains/{id}                    If-Match + eridian.dns_domain_request/v1
//	DELETE /api/v1/dns/domains/{id}                    If-Match -> 204
//	GET    /api/v1/dns/domains/{id}/records            eridian.dns_record_list/v1 (?name=&type=&q=)
//	POST   /api/v1/dns/domains/{id}/changes/preview    eridian.dns_change_set/v1 -> eridian.dns_change_preview/v1
//	POST   /api/v1/dns/domains/{id}/changes            eridian.dns_change_set/v1 -> eridian.dns_change_result/v1
//	GET    /api/v1/dns/domains/{id}/history            Page[eridian.dns_history_entry/v1] (?limit=&cursor=)
//	POST   /api/v1/dns/domains/{id}/history/{seq}/undo eridian.dns_change_preview/v1 with change_set
//	POST   /api/v1/dns/domains/{id}/import             eridian.dns_import_request/v1 -> preview with change_set
//	GET    /api/v1/dns/domains/{id}/zonefile           text/dns
//	GET    /api/v1/dns/domains/{id}/delegation         eridian.dns_delegation/v1
//	POST   /api/v1/dns/domains/{id}/delegation/check   eridian.dns_delegation/v1
//	GET    /api/v1/dns/domains/{id}/answers            eridian.dns_answer_check/v1 (?name=&type=; card D6)
//	POST   /api/v1/dns/domains/{id}/move-check         eridian.dns_move_check/v1 (?name= repeated)
//	GET    /api/v1/dns/domains/{id}/status             eridian.dns_domain_status/v1
//	GET    /api/v1/dns/nameservers                     eridian.dns_nameserver_list/v1
//	POST   /api/v1/dns/nameservers/{node_id}/take-over eridian.dns_nameserver_list/v1 (contract v50, no body)
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	h := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if err := f(w, r); err != nil {
				httpapi.WriteError(w, err)
			}
		}))
	}
	ok := func(w http.ResponseWriter, v any, err error) error {
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, v)
		return nil
	}
	domain := func(w http.ResponseWriter, status int, d apiv1.DNSDomain, err error) error {
		if err != nil {
			return err
		}
		w.Header().Set("ETag", apiv1.ETag(d.Revision))
		httpapi.WriteJSON(w, status, d)
		return nil
	}
	read, edit := auth.PermDNSRead, auth.PermDNSEdit
	mux.Handle("GET /api/v1/dns/domains", h(read, func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		page, err := s.List(r.Context(), ListQuery{Backend: apiv1.DNSBackend(q.Get("backend")), Q: q.Get("q"), Limit: limit, Cursor: q.Get("cursor")})
		return ok(w, page, err)
	}))
	mux.Handle("POST /api/v1/dns/domains", h(edit, func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.DNSDomainRequest
		if err := readJSON(w, r, apiv1.SchemaDNSDomainRequest, &req); err != nil {
			return err
		}
		d, err := s.Create(r.Context(), actor(r), req)
		return domain(w, http.StatusCreated, d, err)
	}))
	mux.Handle("GET /api/v1/dns/domains/{id}", h(read, func(w http.ResponseWriter, r *http.Request) error {
		d, err := s.Get(r.Context(), r.PathValue("id"))
		return domain(w, http.StatusOK, d, err)
	}))
	mux.Handle("PUT /api/v1/dns/domains/{id}", h(edit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.DNSDomainRequest
		if err := readJSON(w, r, apiv1.SchemaDNSDomainRequest, &req); err != nil {
			return err
		}
		d, err := s.Update(r.Context(), actor(r), r.PathValue("id"), rev, req)
		return domain(w, http.StatusOK, d, err)
	}))
	mux.Handle("DELETE /api/v1/dns/domains/{id}", h(edit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		if err := s.Delete(r.Context(), actor(r), r.PathValue("id"), rev); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("GET /api/v1/dns/domains/{id}/records", h(read, func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		list, err := s.Records(r.Context(), r.PathValue("id"), RecordQuery{Name: q.Get("name"), Type: apiv1.RecordType(strings.ToUpper(q.Get("type"))), Q: q.Get("q")})
		return ok(w, list, err)
	}))
	mux.Handle("POST /api/v1/dns/domains/{id}/changes/preview", h(read, func(w http.ResponseWriter, r *http.Request) error {
		var cs apiv1.DNSChangeSet
		if err := readJSON(w, r, apiv1.SchemaDNSChangeSet, &cs); err != nil {
			return err
		}
		p, err := s.Preview(r.Context(), r.PathValue("id"), cs)
		return ok(w, p, err)
	}))
	mux.Handle("POST /api/v1/dns/domains/{id}/changes", h(edit, func(w http.ResponseWriter, r *http.Request) error {
		var cs apiv1.DNSChangeSet
		if err := readJSON(w, r, apiv1.SchemaDNSChangeSet, &cs); err != nil {
			return err
		}
		res, err := s.Apply(r.Context(), actor(r), r.PathValue("id"), cs)
		return ok(w, res, err)
	}))
	mux.Handle("GET /api/v1/dns/domains/{id}/history", h(read, func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		page, err := s.History(r.Context(), r.PathValue("id"), HistoryQuery{Limit: limit, Cursor: q.Get("cursor")})
		return ok(w, page, err)
	}))
	mux.Handle("POST /api/v1/dns/domains/{id}/history/{seq}/undo", h(read, func(w http.ResponseWriter, r *http.Request) error {
		seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
		if err != nil || seq == 0 {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "seq must be a history entry number").WithField("seq")
		}
		p, err := s.Undo(r.Context(), r.PathValue("id"), seq)
		return ok(w, p, err)
	}))
	mux.Handle("POST /api/v1/dns/domains/{id}/import", h(edit, func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.DNSImportRequest
		if err := readJSON(w, r, apiv1.SchemaDNSImportRequest, &req); err != nil {
			return err
		}
		p, err := s.Import(r.Context(), r.PathValue("id"), req)
		return ok(w, p, err)
	}))
	mux.Handle("GET /api/v1/dns/domains/{id}/zonefile", h(read, func(w http.ResponseWriter, r *http.Request) error {
		text, err := s.ZoneFile(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", apiv1.ZoneFileContentType+"; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="zone.txt"`)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, text)
		return nil
	}))
	mux.Handle("GET /api/v1/dns/domains/{id}/delegation", h(read, func(w http.ResponseWriter, r *http.Request) error {
		d, err := s.Delegation(r.Context(), r.PathValue("id"))
		return ok(w, d, err)
	}))
	mux.Handle("POST /api/v1/dns/domains/{id}/delegation/check", h(edit, func(w http.ResponseWriter, r *http.Request) error {
		d, err := s.CheckDelegation(r.Context(), actor(r), r.PathValue("id"))
		return ok(w, d, err)
	}))
	mux.Handle("POST /api/v1/dns/domains/{id}/move-check", h(edit, func(w http.ResponseWriter, r *http.Request) error {
		names := r.URL.Query()["name"]
		if len(names) > 50 {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "at most 50 extra names").WithField("name")
		}
		c, err := s.MoveCheck(r.Context(), r.PathValue("id"), names)
		return ok(w, c, err)
	}))
	mux.Handle("GET /api/v1/dns/domains/{id}/answers", h(read, func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		c, err := s.Answers(r.Context(), r.PathValue("id"), q.Get("name"), apiv1.RecordType(strings.ToUpper(q.Get("type"))))
		return ok(w, c, err)
	}))
	mux.Handle("GET /api/v1/dns/domains/{id}/status", h(read, func(w http.ResponseWriter, r *http.Request) error {
		st, err := s.Status(r.Context(), r.PathValue("id"))
		return ok(w, st, err)
	}))
	mux.Handle("GET /api/v1/dns/nameservers", h(read, func(w http.ResponseWriter, r *http.Request) error {
		l, err := s.Nameservers(r.Context())
		return ok(w, l, err)
	}))
	mux.Handle("POST /api/v1/dns/nameservers/{node_id}/take-over", h(edit, func(w http.ResponseWriter, r *http.Request) error {
		l, err := s.TakeOver(r.Context(), actor(r), r.PathValue("node_id"))
		return ok(w, l, err)
	}))
}
