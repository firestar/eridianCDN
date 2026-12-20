package secrets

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
		return 0, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match with the current revision is required").WithField("If-Match")
	}
	return apiv1.ParseETag(v)
}

func principal(r *http.Request) *auth.Principal {
	p, _ := auth.PrincipalFrom(r.Context())
	return p
}

// allowed reports whether the caller holds kind's read (or edit) grant
// (for an API credential: among its grants too).
func (s *Service) allowed(r *http.Request, kind string, edit bool) error {
	k, err := s.kind(kind)
	if err != nil {
		return err
	}
	perm := k.ReadPerm
	if edit {
		perm = k.EditPerm
	}
	if !principal(r).Can(perm) {
		return apiv1.Errorf(apiv1.CodePermissionDenied, "%s is required for %s credentials", perm, kind)
	}
	return nil
}

func (s *Service) reauth(r *http.Request, re apiv1.CredentialReauth) (string, error) {
	if s.opts.Reauth == nil {
		return "", apiv1.NewError(apiv1.CodeFailedPrecondition, "re-authentication is unavailable")
	}
	return s.opts.Reauth(r, re.Password, re.Code)
}

// Reauthenticate confirms the caller of r with a fresh password (and MFA
// code) for consumer flows that store credentials later (card ST3 origin
// credential import); it returns the factor used.
func (s *Service) Reauthenticate(r *http.Request, re apiv1.CredentialReauth) (string, error) {
	return s.reauth(r, re)
}

// Allowed reports whether r's principal may read (or edit) kind.
func (s *Service) Allowed(r *http.Request, kind string, edit bool) error { return s.allowed(r, kind, edit) }

func writeRev(w http.ResponseWriter, status int, e apiv1.StoredCredential) {
	w.Header().Set("ETag", apiv1.ETag(e.Revision))
	httpapi.WriteJSON(w, status, e)
}

// Routes registers the stored-credential API (session + CSRF behind
// auth.Service.Protect). Every route needs cluster.read; each kind then
// requires its own read/edit grant. Create and rotate also need a fresh
// password (and MFA code when enabled) in the body; API credentials and
// MCP grants send no password and need credentials.secret_write instead
// (auth.Service.Reauthenticate).
//
//	GET    /api/v1/credential-kinds               {"items": ["cloud.aws", ...]}
//	GET    /api/v1/credentials?kind=              Page[eridian.stored_credential/v1]
//	GET    /api/v1/credentials/{id}               + ETag
//	POST   /api/v1/credentials                    eridian.stored_credential_request/v1 -> 201 (check first)
//	POST   /api/v1/credentials/test               eridian.stored_credential_test/v1 -> eridian.credential_check/v1
//	POST   /api/v1/credentials/{id}/rotate        eridian.stored_credential_rotation/v1, If-Match
//	DELETE /api/v1/credentials/{id}               If-Match; refused while in use
//	GET    /api/v1/credentials/{id}/options       eridian.credential_options/v1 + ETag (v32)
//	PATCH  /api/v1/credentials/{id}/options       eridian.credential_options_update/v1, If-Match (kind edit grant;
//	                                              no re-authentication: no secret passes; API credentials may call it)
//
// Secret data is write-only: no response, event or log carries it.
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	h := func(pattern string, fn http.HandlerFunc) { mux.Handle(pattern, a.Require(auth.PermClusterRead, fn)) }
	fail := func(w http.ResponseWriter, err error) { httpapi.WriteError(w, err) }

	h("GET /api/v1/credential-kinds", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[string]{Items: s.Kinds()})
	})
	h("GET /api/v1/credentials", func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("kind")
		if kind != "" {
			if err := s.allowed(r, kind, false); err != nil {
				fail(w, err)
				return
			}
		}
		list, err := s.List(r.Context(), kind, func(k string) bool { return s.allowed(r, k, false) == nil })
		if err != nil {
			fail(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.StoredCredential]{Items: list})
	})
	h("GET /api/v1/credentials/{id}", func(w http.ResponseWriter, r *http.Request) {
		e, err := s.Get(r.Context(), r.PathValue("id"))
		if err == nil {
			err = s.allowed(r, e.Kind, false)
		}
		if err != nil {
			fail(w, err)
			return
		}
		writeRev(w, http.StatusOK, e)
	})
	h("POST /api/v1/credentials/test", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.StoredCredentialTest
		err := readJSON(w, r, apiv1.SchemaStoredCredentialTest, &req)
		if err == nil {
			err = req.Validate()
		}
		if err == nil {
			err = s.allowed(r, req.Kind, true)
		}
		if err != nil {
			fail(w, err)
			return
		}
		chk, err := s.Test(r.Context(), principal(r).Actor(), req.Kind, req.Data)
		if err != nil {
			fail(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, chk)
	})
	h("POST /api/v1/credentials", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.StoredCredentialRequest
		err := readJSON(w, r, apiv1.SchemaStoredCredentialRequest, &req)
		if err == nil {
			err = req.Validate()
		}
		if err == nil {
			err = s.allowed(r, req.Kind, true)
		}
		var factor string
		if err == nil {
			factor, err = s.reauth(r, req.CredentialReauth)
		}
		if err != nil {
			fail(w, err)
			return
		}
		e, _, err := s.Create(r.Context(), principal(r).Actor(), req, factor)
		if err != nil {
			fail(w, err)
			return
		}
		writeRev(w, http.StatusCreated, e)
	})
	h("POST /api/v1/credentials/{id}/rotate", func(w http.ResponseWriter, r *http.Request) {
		rev, err := ifMatch(r)
		var req apiv1.StoredCredentialRotation
		if err == nil {
			err = readJSON(w, r, apiv1.SchemaStoredCredentialRotation, &req)
		}
		if err == nil {
			err = req.Validate()
		}
		var e apiv1.StoredCredential
		if err == nil {
			e, err = s.Get(r.Context(), r.PathValue("id"))
		}
		if err == nil {
			err = s.allowed(r, e.Kind, true)
		}
		var factor string
		if err == nil {
			factor, err = s.reauth(r, req.CredentialReauth)
		}
		if err != nil {
			fail(w, err)
			return
		}
		e, _, err = s.Rotate(r.Context(), principal(r).Actor(), e.ID, rev, req, factor)
		if err != nil {
			fail(w, err)
			return
		}
		writeRev(w, http.StatusOK, e)
	})
	h("DELETE /api/v1/credentials/{id}", func(w http.ResponseWriter, r *http.Request) {
		rev, err := ifMatch(r)
		var e apiv1.StoredCredential
		if err == nil {
			e, err = s.Get(r.Context(), r.PathValue("id"))
		}
		if err == nil {
			err = s.allowed(r, e.Kind, true)
		}
		if err == nil {
			err = s.Delete(r.Context(), principal(r).Actor(), e.ID, rev)
		}
		if err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	h("GET /api/v1/credentials/{id}/options", func(w http.ResponseWriter, r *http.Request) {
		e, err := s.Get(r.Context(), r.PathValue("id"))
		if err == nil {
			err = s.allowed(r, e.Kind, false)
		}
		var o apiv1.CredentialOptions
		if err == nil {
			o, err = s.Options(r.Context(), e.ID)
		}
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("ETag", apiv1.ETag(o.Revision))
		httpapi.WriteJSON(w, http.StatusOK, o)
	})
	h("PATCH /api/v1/credentials/{id}/options", func(w http.ResponseWriter, r *http.Request) {
		rev, err := ifMatch(r)
		var req apiv1.CredentialOptionsUpdate
		if err == nil {
			err = readJSON(w, r, apiv1.SchemaCredentialOptionsUpdate, &req)
		}
		if err == nil {
			err = req.Validate()
		}
		var e apiv1.StoredCredential
		if err == nil {
			e, err = s.Get(r.Context(), r.PathValue("id"))
		}
		if err == nil {
			err = s.allowed(r, e.Kind, true)
		}
		var o apiv1.CredentialOptions
		if err == nil {
			o, err = s.UpdateOptions(r.Context(), principal(r).Actor(), e.ID, rev, req.Options)
		}
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("ETag", apiv1.ETag(o.Revision))
		httpapi.WriteJSON(w, http.StatusOK, o)
	})
}
