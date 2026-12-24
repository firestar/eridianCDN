package acmedns

import (
	"io"
	"mime"
	"net/http"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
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

func writeProvider(w http.ResponseWriter, status int, p apiv1.DNSProvider) {
	w.Header().Set("ETag", apiv1.ETag(p.Revision))
	httpapi.WriteJSON(w, status, p)
}

// Routes registers the DNS provider API (session or API credential +
// CSRF). Reading is service.read (certificate editors pick providers);
// changes are cluster.edit. Secrets are stored credentials
// (/api/v1/credentials, kinds dns.<kind>) and never appear here.
//
//	GET    /api/v1/dns-provider-kinds        eridian.dns_provider_kinds/v1
//	GET    /api/v1/dns-providers             Page[eridian.dns_provider/v1]
//	POST   /api/v1/dns-providers             eridian.dns_provider_request/v1 -> 201
//	GET    /api/v1/dns-providers/{id}        eridian.dns_provider/v1 + ETag
//	PUT    /api/v1/dns-providers/{id}        If-Match + eridian.dns_provider_request/v1
//	DELETE /api/v1/dns-providers/{id}        If-Match -> 204 (refused while a certificate uses it)
//	POST   /api/v1/dns-providers/{id}/test   sign in, find every zone; records last_test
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
	// A provider of kind eridian writes records into hosted domains (zone
	// records, DNS-01): listing a domain in one needs dns.edit as well, or
	// cluster.edit alone (an API credential or MCP grant without dns.edit)
	// would change hosted DNS (card D8 security review).
	hostedEdit := func(r *http.Request, req apiv1.DNSProviderRequest) error {
		if req.Kind != apiv1.DNSEridian {
			return nil
		}
		if p, _ := auth.PrincipalFrom(r.Context()); !p.Can(auth.PermDNSEdit) {
			return apiv1.NewError(apiv1.CodePermissionDenied, "a DNS provider of kind eridian writes into hosted domains: it needs permission dns.edit").WithField("kind")
		}
		return nil
	}
	mux.Handle("GET /api/v1/dns-provider-kinds", h(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request) error {
		httpapi.WriteJSON(w, http.StatusOK, s.HostedKinds(r.Context())) // kind eridian once a hosted domain exists (D4)
		return nil
	}))
	mux.Handle("GET /api/v1/dns-providers", h(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request) error {
		items, err := s.List(r.Context())
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.DNSProvider]{Items: items})
		return nil
	}))
	mux.Handle("POST /api/v1/dns-providers", h(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.DNSProviderRequest
		if err := readJSON(w, r, apiv1.SchemaDNSProviderRequest, &req); err != nil {
			return err
		}
		if err := hostedEdit(r, req); err != nil {
			return err
		}
		p, err := s.Create(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		writeProvider(w, http.StatusCreated, p)
		return nil
	}))
	mux.Handle("GET /api/v1/dns-providers/{id}", h(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request) error {
		p, err := s.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeProvider(w, http.StatusOK, p)
		return nil
	}))
	mux.Handle("PUT /api/v1/dns-providers/{id}", h(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.DNSProviderRequest
		if err := readJSON(w, r, apiv1.SchemaDNSProviderRequest, &req); err != nil {
			return err
		}
		if err := hostedEdit(r, req); err != nil {
			return err
		}
		p, err := s.Update(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeProvider(w, http.StatusOK, p)
		return nil
	}))
	mux.Handle("DELETE /api/v1/dns-providers/{id}", h(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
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
	mux.Handle("POST /api/v1/dns-providers/{id}/test", h(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		p, err := s.Test(r.Context(), actor(r), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeProvider(w, http.StatusOK, p)
		return nil
	}))
}
