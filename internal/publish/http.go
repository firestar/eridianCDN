package publish

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const maxBody = 256 << 10 // up to 2000 node IDs

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return body, nil
}

func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	body, err := readBody(w, r)
	if err != nil {
		return err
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

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	}
	return n
}

// Routes registers the service API on the controller's /api/ mux (behind
// auth.Service.Protect; session + CSRF; service.read / service.edit).
// Customer-scoped users (card 20) reach only services their customers own;
// other services answer not_found and unowned services need infrastructure
// scope.
//
//	GET    /api/v1/services                Page[eridian.service/v1] (after, limit)
//	POST   /api/v1/services                eridian.service_request/v1 -> 201 eridian.service/v1
//	GET    /api/v1/services/{id}           eridian.service/v1 + ETag
//	PUT    /api/v1/services/{id}           If-Match + eridian.service_request/v1 -> eridian.service/v1
//	DELETE /api/v1/services/{id}           If-Match -> 204 (unpublish)
//	GET    /api/v1/services/{id}/targets   eridian.service_resolution/v1
//	POST   /api/v1/services/{id}/signed-links  signedlink_http.go
//	POST   /api/v1/services/{id}/edge-check   eridian.edge_check_request/v1 -> eridian.edge_check/v1 (writes nothing)
//
// Writes report request fields this build does not know (unknown_fields and
// the header Eridian-Unknown-Fields) and refuse them with ?strict=1. A PUT or
// DELETE that removes protection needs ?allow_unprotect=1 (contract v47).
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	// owned runs f only when the caller's scope covers the {id} service's
	// owner.
	owned := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, handler(func(w http.ResponseWriter, r *http.Request) error {
			if !auth.ScopeFrom(r.Context()).All() {
				id := r.PathValue("id")
				sv, err := s.GetService(r.Context(), id)
				if err != nil {
					return err
				}
				if err := a.CheckCustomer(r, perm, sv.CustomerID, apiv1.ResourceService, id); err != nil {
					return err
				}
			}
			return f(w, r)
		}))
	}
	// Origin credential names a service of customer_id may use (card ST2:
	// the service form offers them in a dropdown).
	mux.Handle("GET /api/v1/origin-credentials", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		cust := r.URL.Query().Get("customer_id")
		if cust != "" && !auth.ScopeFrom(r.Context()).Has(cust) && !auth.ScopeFrom(r.Context()).All() {
			return apiv1.NewError(apiv1.CodePermissionDenied, "customer_id is outside your access").WithField("customer_id")
		}
		names := s.CredentialNames(cust)
		if names == nil {
			names = []string{}
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, apiv1.OriginCredentialNames{Schema: apiv1.SchemaOriginCredentialNames, CustomerID: cust, Names: names})
		return nil
	})))
	read := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return owned(auth.PermServiceRead, f)
	}
	edit := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return owned(auth.PermServiceEdit, f)
	}
	// assignable checks the owner a request body asks for.
	assignable := func(r *http.Request, customerID string) error {
		if auth.ScopeFrom(r.Context()).Has(customerID) {
			return nil
		}
		return apiv1.NewError(apiv1.CodePermissionDenied, "your access is limited to selected customers; set customer_id to one of them").
			WithField("customer_id")
	}
	mux.Handle("GET /api/v1/services", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
			}
			limit = n
		}
		var (
			items []apiv1.Service
			err   error
		)
		if sc := auth.ScopeFrom(r.Context()); sc.All() {
			items, err = s.ListServices(r.Context(), q.Get("after"), limit)
		} else {
			items, err = s.listOwned(r, sc, q.Get("after"), pageLimit(limit))
		}
		if err != nil {
			return err
		}
		p := apiv1.ServicePage{Page: apiv1.Page[apiv1.Service]{Items: items}}
		if p.Items == nil {
			p.Items = []apiv1.Service{}
		}
		if n := len(items); n > 0 && n == pageLimit(limit) {
			p.NextCursor = items[n-1].ID
		}
		// Live rates (v25 console) of the listed services that reported.
		if s.opts.Rate != nil {
			for _, sv := range p.Items {
				if rt, ok := s.opts.Rate(sv.ID); ok {
					if p.Rates == nil {
						p.Rates = map[string]apiv1.ServiceRate{}
					}
					p.Rates[sv.ID] = rt
				}
			}
		}
		// Which of them have a rollout, so a client does not ask (and get a
		// 404) for each service that was published directly.
		if p.Rollouts, err = s.RolloutIDs(r.Context(), p.Items); err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, p)
		return nil
	})))
	mux.Handle("POST /api/v1/services", a.Require(auth.PermServiceEdit, handler(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.ServiceRequest
		unknown, err := readRequest(w, r, apiv1.SchemaServiceRequest, "", &req)
		if err != nil {
			return err
		}
		if err := assignable(r, req.CustomerID); err != nil {
			return err
		}
		if err := s.scopedCredentials(a, r, &req, "", nil); err != nil {
			return err
		}
		sv, err := s.CreateService(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusCreated, sv.Revision, writtenService{sv, unknown})
		return nil
	})))
	mux.Handle("GET /api/v1/services/{id}", read(func(w http.ResponseWriter, r *http.Request) error {
		sv, err := s.GetService(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, sv.Revision, sv)
		return nil
	}))
	mux.Handle("PUT /api/v1/services/{id}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.ServiceRequest
		unknown, err := readRequest(w, r, apiv1.SchemaServiceRequest, "", &req)
		if err != nil {
			return err
		}
		if err := assignable(r, req.CustomerID); err != nil {
			return err
		}
		if err := s.scopedCredentials(a, r, &req, r.PathValue("id"), nil); err != nil {
			return err
		}
		sv, err := s.UpdateService(r.Context(), actor(r), r.PathValue("id"), rev, req, writeOpts(r)...)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, sv.Revision, writtenService{sv, unknown})
		return nil
	}))
	mux.Handle("DELETE /api/v1/services/{id}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		if err := s.DeleteService(r.Context(), actor(r), r.PathValue("id"), rev, writeOpts(r)...); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	s.signedLinkRoute(mux, edit)
	mux.Handle("GET /api/v1/services/{id}/targets", read(func(w http.ResponseWriter, r *http.Request) error {
		res, err := s.ResolveService(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		if s.opts.Rate != nil {
			if rt, ok := s.opts.Rate(res.ServiceID); ok {
				res.Rate = &rt
			}
		}
		httpapi.WriteJSON(w, http.StatusOK, res)
		return nil
	}))
	s.edgeCheckRoutes(mux, a) // edgecheck.go
}

// listOwned pages through services owned by the scope's customers after
// the cursor.
func (s *Service) listOwned(r *http.Request, sc auth.Scope, after string, limit int) ([]apiv1.Service, error) {
	var out []apiv1.Service
	for {
		page, err := s.ListServices(r.Context(), after, 1000)
		if err != nil {
			return nil, err
		}
		for _, sv := range page {
			if sc.Has(sv.CustomerID) {
				if out = append(out, sv); len(out) == limit {
					return out, nil
				}
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}
