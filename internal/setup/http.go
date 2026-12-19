package setup

import (
	"io"
	"mime"
	"net/http"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
)

const maxBody = 64 << 10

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

// ifMatch returns the revision in If-Match, or 0 when absent.
func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func writeWizard(w http.ResponseWriter, status int, wz apiv1.SetupWizard) {
	if wz.Revision > 0 {
		w.Header().Set("ETag", apiv1.ETag(wz.Revision))
	}
	httpapi.WriteJSON(w, status, wz)
}

// Routes registers the wizard on the controller's /api/ mux (behind
// auth.Service.Protect). Writes need the owner (setup.manage) and If-Match
// with the wizard revision (none only to name a new cluster); after
// setup finished they answer failed_precondition (reason setup_completed).
//
//	GET  /api/v1/setup/wizard    meridian.setup_wizard/v1 + ETag
//	PUT  /api/v1/setup/cluster   meridian.cluster_request/v1 -> meridian.setup_wizard/v1
//	POST /api/v1/setup/join      meridian.setup_join_request/v1 -> meridian.setup_join/v1 (token shown once)
//	POST /api/v1/setup/share     meridian.setup_share_request/v1 -> meridian.setup_wizard/v1
//	POST /api/v1/setup/complete  meridian.setup_complete/v1 -> meridian.setup_wizard/v1
//
// Identity approval is POST /api/v1/nodes/{id}/approve (internal/enroll).
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	mux.Handle("GET /api/v1/setup/wizard", a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wz, err := s.Wizard(r.Context(), r.Host)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeWizard(w, http.StatusOK, wz)
	})))
	mux.Handle("PUT /api/v1/setup/cluster", a.Require(auth.PermSetupManage, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.ClusterRequest
		exp, err := ifMatch(r)
		if err == nil {
			err = readJSON(w, r, apiv1.SchemaClusterRequest, &req)
		}
		if err == nil {
			_, err = s.NameCluster(r.Context(), actor(r), exp, req)
		}
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		wz, err := s.Wizard(r.Context(), r.Host)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeWizard(w, http.StatusOK, wz)
	})))
	mux.Handle("POST /api/v1/setup/join", a.Require(auth.PermSetupManage, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.SetupJoinRequest
		exp, err := ifMatch(r)
		if err == nil {
			err = readJSON(w, r, apiv1.SchemaSetupJoinRequest, &req)
		}
		var res apiv1.SetupJoin
		if err == nil {
			res, err = s.Join(r.Context(), actor(r), exp, req, r.Host)
		}
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		if res.Wizard.Revision > 0 {
			w.Header().Set("ETag", apiv1.ETag(res.Wizard.Revision))
		}
		httpapi.WriteJSON(w, http.StatusOK, res)
	})))
	mux.Handle("POST /api/v1/setup/share", a.Require(auth.PermSetupManage, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.SetupShareRequest
		exp, err := ifMatch(r)
		if err == nil {
			err = readJSON(w, r, apiv1.SchemaSetupShareRequest, &req)
		}
		var wz apiv1.SetupWizard
		if err == nil {
			wz, err = s.CreateShare(r.Context(), actor(r), exp, req, r.Host)
		}
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeWizard(w, http.StatusOK, wz)
	})))
	mux.Handle("POST /api/v1/setup/complete", a.Require(auth.PermSetupManage, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.SetupComplete
		exp, err := ifMatch(r)
		if err == nil {
			err = readJSON(w, r, apiv1.SchemaSetupComplete, &req)
		}
		var wz apiv1.SetupWizard
		if err == nil {
			wz, err = s.Complete(r.Context(), actor(r), exp, req, r.Host)
		}
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeWizard(w, http.StatusOK, wz)
	})))
}
