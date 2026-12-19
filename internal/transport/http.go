package transport

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
)

const maxBody = 16 << 10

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

// readSettings decodes a settings body without validating it: the
// validate endpoint reports every problem instead of the first.
func readSettings(w http.ResponseWriter, r *http.Request) (apiv1.TransportSettings, error) {
	var ts apiv1.TransportSettings
	body, err := readBody(w, r)
	if err != nil {
		return ts, err
	}
	if err := json.Unmarshal(body, &ts); err != nil {
		return ts, apiv1.Errorf(apiv1.CodeInvalidArgument, "malformed JSON: %v", err)
	}
	return ts, apiv1.CheckSchema(ts.Schema, apiv1.SchemaTransportSettings)
}

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func writeView(w http.ResponseWriter, v apiv1.Transport) {
	if v.Current.Revision > 0 {
		w.Header().Set("ETag", apiv1.ETag(v.Current.Revision))
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, v)
}

// Routes registers the transport settings API on the controller's /api/
// mux (behind auth.Service.Protect; session + CSRF):
//
//	GET  /api/v1/transport            cluster.read  meridian.transport/v1 + ETag
//	POST /api/v1/transport/validate   cluster.read  meridian.transport_settings/v1 -> meridian.transport_validation/v1 (writes nothing)
//	PUT  /api/v1/transport            cluster.edit  If-Match + meridian.transport_settings/v1 -> meridian.transport/v1
//	POST /api/v1/transport/rollback   cluster.edit  If-Match + meridian.transport_rollback/v1 -> meridian.transport/v1
//
// If-Match may be omitted only while the settings were never changed.
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	handle := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := f(w, r); err != nil {
				httpapi.WriteError(w, err)
			}
		}))
	}
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	mux.Handle("GET /api/v1/transport", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.Get(r.Context())
		if err != nil {
			return err
		}
		writeView(w, v)
		return nil
	}))
	mux.Handle("POST /api/v1/transport/validate", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		next, err := readSettings(w, r)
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
	mux.Handle("PUT /api/v1/transport", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		next, err := readSettings(w, r)
		if err != nil {
			return err
		}
		v, err := s.Put(r.Context(), actor(r), rev, next)
		if err != nil {
			return err
		}
		writeView(w, v)
		return nil
	}))
	mux.Handle("POST /api/v1/transport/rollback", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var rb apiv1.TransportRollback
		if err := readJSON(w, r, apiv1.SchemaTransportRollback, &rb); err != nil {
			return err
		}
		v, err := s.Rollback(r.Context(), actor(r), rev, rb)
		if err != nil {
			return err
		}
		writeView(w, v)
		return nil
	}))
}
