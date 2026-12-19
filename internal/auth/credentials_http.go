package auth

import (
	"net/http"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

// credentialRoutes registers API credential management (card MCP1). Every
// route needs a browser session (API credentials are refused by Protect
// and again by browserOnly); writes need CSRF; create and rotate also need
// the current password and, with MFA on, a TOTP or recovery code.
//
//	GET    /api/v1/me/api-credentials               Page[eridian.api_credential/v1] (newest first)
//	POST   /api/v1/me/api-credentials               eridian.api_credential_request/v1 -> 201 eridian.api_credential_secret/v1
//	POST   /api/v1/me/api-credentials/{id}/rotate   eridian.api_credential_rotate/v1 -> eridian.api_credential_secret/v1
//	DELETE /api/v1/me/api-credentials/{id}          revoke -> 204
//	GET    /api/v1/users/{id}/api-credentials       team.manage  Page[eridian.api_credential/v1]
//	DELETE /api/v1/users/{id}/api-credentials/{cid} team.manage  revoke -> 204
//
// The one route only an API credential may call (card MCP4) describes the
// credential on the request, so the MCP bridge can learn its owner and
// effective permissions without a permission gate:
//
//	GET    /api/v1/credential                        eridian.credential_identity/v1
func (s *Service) credentialRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/credential", func(w http.ResponseWriter, r *http.Request) {
		p, ok := principalFrom(r.Context())
		if !ok || p.cred == nil || p.cred.kind != viaAPICredential {
			writeError(w, errNotCredential)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.CredentialIdentity{
			Schema: apiv1.SchemaCredentialIdentity, Credential: p.cred.row.doc(p.User, s.now()),
			User: p.User, ServerTime: s.now().UTC(),
		})
	})
	browser := func(f func(http.ResponseWriter, *http.Request, *Principal) error) http.Handler {
		return handle(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
			if err := browserOnly(p); err != nil {
				return err
			}
			return f(w, r, p)
		})
	}
	list := func(w http.ResponseWriter, r *http.Request, userID string) error {
		items, err := s.ListAPICredentials(r.Context(), userID)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.APICredential]{Items: items})
		return nil
	}
	mux.Handle("GET /api/v1/me/api-credentials", browser(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		return list(w, r, p.User.ID)
	}))
	mux.Handle("POST /api/v1/me/api-credentials", browser(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		var req apiv1.APICredentialRequest
		if err := readJSON(w, r, apiv1.SchemaAPICredentialRequest, &req); err != nil {
			return err
		}
		out, err := s.CreateAPICredential(r.Context(), p, req, Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusCreated, out)
		return nil
	}))
	mux.Handle("POST /api/v1/me/api-credentials/{id}/rotate", browser(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		var req apiv1.APICredentialRotate
		if err := readJSON(w, r, apiv1.SchemaAPICredentialRotate, &req); err != nil {
			return err
		}
		out, err := s.RotateAPICredential(r.Context(), p, r.PathValue("id"), req, Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("DELETE /api/v1/me/api-credentials/{id}", browser(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		if err := s.RevokeAPICredential(r.Context(), p.Actor(), p.User.ID, r.PathValue("id"), "revoked_by_user", Client(r)); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("GET /api/v1/users/{id}/api-credentials", s.Require(PermTeamManage, browser(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		return list(w, r, r.PathValue("id"))
	})))
	mux.Handle("DELETE /api/v1/users/{id}/api-credentials/{cid}", s.Require(PermTeamManage, browser(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		if err := s.RevokeAPICredential(r.Context(), p.Actor(), r.PathValue("id"), r.PathValue("cid"), "revoked_by_admin", Client(r)); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})))
}
