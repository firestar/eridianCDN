package certs

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const maxBody = 3 * apiv1.MaxCertificatePEM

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

func ifMatch(r *http.Request, required bool) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		if required {
			return 0, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match required").WithField("If-Match")
		}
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

func writeCert(w http.ResponseWriter, status int, c apiv1.Certificate) {
	w.Header().Set("ETag", apiv1.ETag(c.Revision))
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, status, c)
}

// Routes registers the certificate API (session + CSRF; service.read /
// service.edit, scoped like services: customer-scoped users reach only
// their customers' certificates, others read as not_found). Responses
// never include private keys.
//
//	GET    /api/v1/certificates                 Page[eridian.certificate/v1] (after, limit)
//	POST   /api/v1/certificates                 eridian.certificate_request/v1 -> 201
//	GET    /api/v1/certificates/{id}            eridian.certificate/v1 + ETag
//	PUT    /api/v1/certificates/{id}            If-Match + eridian.certificate_request/v1
//	DELETE /api/v1/certificates/{id}            If-Match -> 204 (refused while a service uses it)
//	POST   /api/v1/certificates/{id}/renew      -> 202 (managed: issue now)
//	POST   /api/v1/certificates/{id}/rollback   If-Match -> previous version becomes current
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	owned := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, handler(func(w http.ResponseWriter, r *http.Request) error {
			if !auth.ScopeFrom(r.Context()).All() {
				c, err := s.GetCertificate(r.Context(), r.PathValue("id"))
				if err != nil {
					return err
				}
				if err := a.CheckCustomer(r, perm, c.CustomerID, apiv1.ResourceCertificate, c.ID); err != nil {
					return err
				}
			}
			return f(w, r)
		}))
	}
	assignable := func(r *http.Request, customerID string) error {
		if auth.ScopeFrom(r.Context()).Has(customerID) {
			return nil
		}
		return apiv1.NewError(apiv1.CodePermissionDenied, "your access is limited to selected customers; set customer_id to one of them").
			WithField("customer_id")
	}
	mux.Handle("GET /api/v1/certificates", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit := 100
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
			}
			limit = min(n, 1000)
		}
		sc := auth.ScopeFrom(r.Context())
		items, err := s.ListCertificates(r.Context(), q.Get("after"), limit, func(c *apiv1.Certificate) bool {
			return sc.All() || sc.Has(c.CustomerID)
		})
		if err != nil {
			return err
		}
		p := apiv1.Page[apiv1.Certificate]{Items: items}
		if n := len(items); n == limit {
			p.NextCursor = items[n-1].ID
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, p)
		return nil
	})))
	// Whether managed certificates can be ordered now (card ST2): the
	// Domains page explains what to set when ACME is off.
	mux.Handle("GET /api/v1/certificates/acme", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		st := apiv1.ACMEStatus{Schema: apiv1.SchemaACMEStatus, SettingsSection: "acme"}
		if c := s.acmeConfig(); c != nil && c.DirectoryURL != "" {
			st.Enabled, st.DirectoryURL = true, c.DirectoryURL
		} else {
			st.Reason = "No ACME directory is set (or its terms are not accepted). Managed certificates stay pending until an administrator " +
				"sets the directory URL and accepts the CA's terms in Settings > Managed certificates (ACME); imported certificates work meanwhile."
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, st)
		return nil
	})))
	// Card PD5: whether each managed certificate's domains can be
	// validated with their challenges (HTTP-01: online edges and public
	// port 80; DNS-01: the provider), and the same for a request not
	// created yet (the Domains form).
	mux.Handle("GET /api/v1/certificates/readiness", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		sc := auth.ScopeFrom(r.Context())
		items, err := s.ListCertificates(r.Context(), "", 1000, func(c *apiv1.Certificate) bool {
			return c.Source == apiv1.CertificateManaged && (sc.All() || sc.Has(c.CustomerID))
		})
		if err != nil {
			return err
		}
		out := apiv1.CertificateReadinessList{Schema: apiv1.SchemaCertificateReadinessList, Items: []apiv1.CertificateReadiness{}}
		for _, c := range items {
			out.Items = append(out.Items, s.CertificateReadiness(r.Context(), c))
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	})))
	mux.Handle("POST /api/v1/certificates/readiness", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.CertificateReadinessRequest
		if err := readJSON(w, r, apiv1.SchemaCertificateReadinessRequest, &req); err != nil {
			return err
		}
		if err := req.Validate(); err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, s.Readiness(r.Context(), req.Domains, req.Challenges))
		return nil
	})))
	mux.Handle("POST /api/v1/certificates", a.Require(auth.PermServiceEdit, handler(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.CertificateRequest
		if err := readJSON(w, r, apiv1.SchemaCertificateRequest, &req); err != nil {
			return err
		}
		if err := assignable(r, req.CustomerID); err != nil {
			return err
		}
		c, err := s.CreateCertificate(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		writeCert(w, http.StatusCreated, c)
		return nil
	})))
	mux.Handle("GET /api/v1/certificates/{id}", owned(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request) error {
		c, err := s.GetCertificate(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeCert(w, http.StatusOK, c)
		return nil
	}))
	mux.Handle("PUT /api/v1/certificates/{id}", owned(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r, false)
		if err != nil {
			return err
		}
		var req apiv1.CertificateRequest
		if err := readJSON(w, r, apiv1.SchemaCertificateRequest, &req); err != nil {
			return err
		}
		if err := assignable(r, req.CustomerID); err != nil {
			return err
		}
		c, err := s.UpdateCertificate(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeCert(w, http.StatusOK, c)
		return nil
	}))
	mux.Handle("DELETE /api/v1/certificates/{id}", owned(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r, false)
		if err != nil {
			return err
		}
		if err := s.DeleteCertificate(r.Context(), actor(r), r.PathValue("id"), rev); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("POST /api/v1/certificates/{id}/renew", owned(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request) error {
		c, err := s.RenewCertificate(r.Context(), actor(r), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeCert(w, http.StatusAccepted, c)
		return nil
	}))
	mux.Handle("POST /api/v1/certificates/{id}/rollback", owned(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r, true)
		if err != nil {
			return err
		}
		c, err := s.RollbackCertificate(r.Context(), actor(r), r.PathValue("id"), rev)
		if err != nil {
			return err
		}
		writeCert(w, http.StatusOK, c)
		return nil
	}))
}
