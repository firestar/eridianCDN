package linkpolicy

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
)

const maxBody = 16 << 10

func readRequest(w http.ResponseWriter, r *http.Request) (apiv1.LinkPolicyRequest, error) {
	var req apiv1.LinkPolicyRequest
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return req, apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return req, apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return req, apiv1.Decode(body, apiv1.SchemaLinkPolicyRequest, &req)
}

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func writePolicy(w http.ResponseWriter, status int, p apiv1.LinkPolicy) {
	w.Header().Set("ETag", apiv1.ETag(p.Revision))
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, status, p)
}

// Routes registers the link policy API on the controller's /api/ mux
// (behind auth.Service.Protect; session + CSRF):
//
//	GET    /api/v1/link-policies?node=&peer=&after=&limit=  cluster.read  meridian.link_policy_page/v1
//	GET    /api/v1/link-policies/{id}                       cluster.read  meridian.link_policy/v1 + ETag
//	POST   /api/v1/link-policies                            cluster.edit  meridian.link_policy_request/v1 -> 201 meridian.link_policy/v1
//	PUT    /api/v1/link-policies/{id}                       cluster.edit  If-Match + meridian.link_policy_request/v1 -> meridian.link_policy/v1
//	DELETE /api/v1/link-policies/{id}                       cluster.edit  If-Match -> 204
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
	mux.Handle("GET /api/v1/link-policies", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		v := r.URL.Query()
		limit := 0
		if l := v.Get("limit"); l != "" {
			n, err := strconv.Atoi(l)
			if err != nil || n < 1 {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
			}
			limit = n
		}
		page, err := s.List(r.Context(), Query{Node: v.Get("node"), Peer: v.Get("peer")}, v.Get("after"), limit)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, page)
		return nil
	}))
	mux.Handle("GET /api/v1/link-policies/{id}", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		p, err := s.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writePolicy(w, http.StatusOK, p)
		return nil
	}))
	mux.Handle("POST /api/v1/link-policies", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		req, err := readRequest(w, r)
		if err != nil {
			return err
		}
		p, err := s.Create(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		writePolicy(w, http.StatusCreated, p)
		return nil
	}))
	mux.Handle("PUT /api/v1/link-policies/{id}", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		req, err := readRequest(w, r)
		if err != nil {
			return err
		}
		p, err := s.Put(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writePolicy(w, http.StatusOK, p)
		return nil
	}))
	mux.Handle("DELETE /api/v1/link-policies/{id}", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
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
}
