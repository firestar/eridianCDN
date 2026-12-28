package clustersettings

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const maxBody = 64 << 10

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

// readDoc decodes a document without validating its values: the
// validate endpoint reports every problem instead of the first.
func readDoc(w http.ResponseWriter, r *http.Request) (apiv1.SettingsDocument, error) {
	var d apiv1.SettingsDocument
	body, err := readBody(w, r)
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return d, apiv1.Errorf(apiv1.CodeInvalidArgument, "malformed JSON: %v", err)
	}
	if d.Scope != "" && d.Scope != apiv1.SettingsScopeCluster {
		return d, apiv1.NewError(apiv1.CodeInvalidArgument, "scope must match the URL").WithField("scope")
	}
	return d, apiv1.CheckSchema(d.Schema, apiv1.SchemaSettingsDocument)
}

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func writeView(w http.ResponseWriter, v apiv1.Settings) {
	if v.Current.Revision > 0 {
		w.Header().Set("ETag", apiv1.ETag(v.Current.Revision))
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, v)
}

// Routes registers the settings API on the controller's /api/ mux
// (behind auth.Service.Protect; session or API credential + CSRF):
//
//	GET  /api/v1/settings/catalog           cluster.read  eridian.settings_catalog/v1
//	GET  /api/v1/settings/cluster           cluster.read  eridian.settings/v1 + ETag
//	POST /api/v1/settings/cluster/validate  cluster.read  eridian.settings_document/v1 -> eridian.settings_validation/v1 (writes nothing)
//	PUT  /api/v1/settings/cluster           cluster.edit  If-Match + eridian.settings_document/v1 -> eridian.settings/v1
//	POST /api/v1/settings/cluster/rollback  cluster.edit  If-Match + eridian.settings_rollback/v1 -> eridian.settings/v1
//
// If-Match may be omitted only while the document does not exist. PUT
// replaces every value: keys left out return to their defaults.
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	handle := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := f(w, r); err != nil {
				var e *apiv1.Error
				if errors.As(err, &e) && e.Code == apiv1.CodePermissionDenied && e.Details["permission"] == string(auth.PermDNSEdit) {
					a.AuditDenied(r, auth.PermDNSEdit) // checkDNSEdit
				}
				httpapi.WriteError(w, err)
			}
		}))
	}
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	mux.Handle("GET /api/v1/settings/catalog", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		httpapi.WriteJSON(w, http.StatusOK, s.Catalog())
		return nil
	}))
	mux.Handle("GET /api/v1/settings/cluster", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.Get(r.Context())
		if err != nil {
			return err
		}
		writeView(w, v)
		return nil
	}))
	mux.Handle("POST /api/v1/settings/cluster/validate", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		next, err := readDoc(w, r)
		if err != nil {
			return err
		}
		v, err := s.Validate(r.Context(), next)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, v)
		return nil
	}))
	mux.Handle("PUT /api/v1/settings/cluster", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		next, err := readDoc(w, r)
		if err != nil {
			return err
		}
		if err := s.confirm(r, next.Values, next.Reauth); err != nil {
			return err
		}
		v, err := s.Put(r.Context(), actor(r), rev, next)
		if err != nil {
			return err
		}
		writeView(w, v)
		return nil
	}))
	mux.Handle("POST /api/v1/settings/cluster/rollback", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		body, err := readBody(w, r)
		if err != nil {
			return err
		}
		var rb apiv1.SettingsRollback
		if err := apiv1.Decode(body, apiv1.SchemaSettingsRollback, &rb); err != nil {
			return err
		}
		if target, err := s.versionValues(r.Context(), rb.Revision); err != nil {
			return err
		} else if err := s.confirm(r, target, rb.Reauth); err != nil {
			return err
		}
		v, err := s.Rollback(r.Context(), actor(r), rev, rb)
		if err != nil {
			return err
		}
		writeView(w, v)
		return nil
	}))
	s.fileCredentialRoutes(mux, handle, actor)
}

// confirm requires re-authentication when values change a key with
// SettingKey.Reauth (card ST2). Bearer callers (API credentials, MCP)
// cannot type a password: they pass only when the credential holds
// credentials.secret_write (auth.Service.Reauthenticate).
func (s *Service) confirm(r *http.Request, values map[string]json.RawMessage, re *apiv1.CredentialReauth) error {
	keys, err := s.ReauthKeys(r.Context(), values)
	if err != nil || len(keys) == 0 {
		return err
	}
	if s.opts.Reauth == nil {
		return apiv1.NewError(apiv1.CodeFailedPrecondition, "re-authentication is not available").WithDetail("reason", "reauth_required")
	}
	if p, _ := auth.PrincipalFrom(r.Context()); p.Bearer() {
		if re == nil {
			re = &apiv1.CredentialReauth{}
		}
		_, err = s.opts.Reauth(r, re.Password, re.Code)
		if apiv1.CodeOf(err) == apiv1.CodePermissionDenied {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "changing %s is a trust or secret change: confirm with your current password "+
				"in the console, or use an API credential granted credentials.secret_write", strings.Join(keys, ", ")).
				WithField("reauth.password").WithDetail("reason", "reauth_required").WithDetail("permission", "credentials.secret_write")
		}
		return err
	}
	if re == nil || re.Password == "" {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "changing %s is a trust or secret change: confirm with your current password "+
			"in the console (API credentials need the credentials.secret_write grant)", strings.Join(keys, ", ")).
			WithField("reauth.password").WithDetail("reason", "reauth_required")
	}
	_, err = s.opts.Reauth(r, re.Password, re.Code)
	return err
}
