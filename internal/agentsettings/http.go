package agentsettings

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const maxBody = 16 << 10

// readSettings decodes a settings body without validating it: the
// validate endpoints report every problem instead of the first.
func readSettings(w http.ResponseWriter, r *http.Request) (apiv1.AgentSettings, error) {
	var a apiv1.AgentSettings
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return a, apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return a, apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return a, apiv1.Errorf(apiv1.CodeInvalidArgument, "malformed JSON: %v", err)
	}
	return a, apiv1.CheckSchema(a.Schema, apiv1.SchemaAgentSettings)
}

// readRollback reads a rollback: If-Match is required (the current
// revision) and the body is eridian.version_rollback/v1.
func readRollback(w http.ResponseWriter, r *http.Request) (uint64, apiv1.VersionRollback, error) {
	var rb apiv1.VersionRollback
	if r.Header.Get("If-Match") == "" {
		return 0, rb, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match header required").WithField("If-Match")
	}
	rev, err := ifMatch(r)
	if err != nil {
		return 0, rb, err
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return 0, rb, apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return 0, rb, apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return rev, rb, apiv1.Decode(body, apiv1.SchemaVersionRollback, &rb)
}

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func write(w http.ResponseWriter, rev uint64, v any) {
	if rev > 0 {
		w.Header().Set("ETag", apiv1.ETag(rev))
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, v)
}

// Routes registers the agent settings API on the controller's /api/ mux
// (behind auth.Service.Protect; session + CSRF):
//
//	GET  /api/v1/agent-settings                        cluster.read  eridian.agent_settings_list/v1
//	GET  /api/v1/groups/{id}/agent-settings            cluster.read  eridian.group_agent_settings/v1 + ETag
//	POST /api/v1/groups/{id}/agent-settings/validate   cluster.read  eridian.agent_settings/v1 -> eridian.agent_settings_validation/v1
//	PUT  /api/v1/groups/{id}/agent-settings            cluster.edit  If-Match + eridian.agent_settings/v1 -> eridian.group_agent_settings/v1
//	GET  /api/v1/groups/{id}/agent-settings/history    cluster.read  eridian.agent_settings_history/v1
//	POST /api/v1/groups/{id}/agent-settings/rollback   cluster.edit  If-Match + eridian.version_rollback/v1 -> eridian.group_agent_settings/v1
//	(same under /api/v1/nodes/{id}/agent-settings with eridian.node_agent_settings/v1)
//
// If-Match may be omitted only before the first write; PUT with no fields
// set clears the record (inherit everything).
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	handle := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := f(w, r); err != nil {
				httpapi.WriteError(w, err)
			}
		}))
	}
	mux.Handle("GET /api/v1/agent-settings", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.List(r.Context())
		if err != nil {
			return err
		}
		write(w, 0, v)
		return nil
	}))
	for _, group := range []bool{true, false} {
		base := "/api/v1/nodes/{id}/agent-settings"
		if group {
			base = "/api/v1/groups/{id}/agent-settings"
		}
		get := func(r *http.Request) (uint64, any, error) {
			if group {
				v, err := s.GetGroup(r.Context(), r.PathValue("id"))
				return v.Settings.Revision, v, err
			}
			v, err := s.GetNode(r.Context(), r.PathValue("id"))
			return v.Override.Revision, v, err
		}
		mux.Handle("GET "+base, handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
			rev, v, err := get(r)
			if err != nil {
				return err
			}
			write(w, rev, v)
			return nil
		}))
		mux.Handle("POST "+base+"/validate", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
			next, err := readSettings(w, r)
			if err != nil {
				return err
			}
			v, err := s.Validate(r.Context(), r.PathValue("id"), group, next)
			if err != nil {
				return err
			}
			write(w, 0, v)
			return nil
		}))
		mux.Handle("PUT "+base, handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
			rev, err := ifMatch(r)
			if err != nil {
				return err
			}
			next, err := readSettings(w, r)
			if err != nil {
				return err
			}
			p, _ := auth.PrincipalFrom(r.Context())
			if err := s.Put(r.Context(), p.Actor(), r.PathValue("id"), group, rev, next); err != nil {
				return err
			}
			nrev, v, err := get(r)
			if err != nil {
				return err
			}
			write(w, nrev, v)
			return nil
		}))
	}
	// Version history and rollback (literal routes: settings parity,
	// internal/mcpmodules/parity_test.go).
	for _, rt := range []struct {
		history, rollback string
		group             bool
	}{
		{"GET /api/v1/groups/{id}/agent-settings/history", "POST /api/v1/groups/{id}/agent-settings/rollback", true},
		{"GET /api/v1/nodes/{id}/agent-settings/history", "POST /api/v1/nodes/{id}/agent-settings/rollback", false},
	} {
		group := rt.group
		mux.Handle(rt.history, handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
			v, err := s.History(r.Context(), r.PathValue("id"), group)
			if err != nil {
				return err
			}
			write(w, 0, v)
			return nil
		}))
		mux.Handle(rt.rollback, handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
			rev, rb, err := readRollback(w, r)
			if err != nil {
				return err
			}
			p, _ := auth.PrincipalFrom(r.Context())
			if err := s.Rollback(r.Context(), p.Actor(), r.PathValue("id"), group, rev, rb); err != nil {
				return err
			}
			var v any
			var nrev uint64
			if group {
				g, err := s.GetGroup(r.Context(), r.PathValue("id"))
				if err != nil {
					return err
				}
				v, nrev = g, g.Settings.Revision
			} else {
				n, err := s.GetNode(r.Context(), r.PathValue("id"))
				if err != nil {
					return err
				}
				v, nrev = n, n.Override.Revision
			}
			write(w, nrev, v)
			return nil
		}))
	}
	// The cluster default record (card ST3).
	s.DefaultsRoutes(mux, a, handle)
}
