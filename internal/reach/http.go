package reach

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const maxBody = 16 << 10

func readBody(w http.ResponseWriter, r *http.Request, schema string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, schema, v)
}

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func write(w http.ResponseWriter, status int, rev uint64, v any) {
	if rev > 0 {
		w.Header().Set("ETag", apiv1.ETag(rev))
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, status, v)
}

// Routes registers the reach API on the controller's /api/ mux (see the
// table in api/v1/reach.go): reads need cluster.read, writes cluster.edit.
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
	mux.Handle("GET /api/v1/reach", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
			}
			limit = n
		}
		items, err := s.List(r.Context(), q.Get("after"), limit, apiv1.ReachMode(q.Get("mode")))
		if err != nil {
			return err
		}
		p := apiv1.Page[apiv1.ReachStatus]{Items: items}
		want := limit
		if want == 0 {
			want = 100
		}
		if n := len(items); n > 0 && n == min(want, 1000) {
			p.NextCursor = items[len(items)-1].NodeID
		}
		write(w, http.StatusOK, 0, p)
		return nil
	}))
	mux.Handle("GET /api/v1/nodes/{id}/reach", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		st, err := s.Status(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		write(w, http.StatusOK, st.Record.Revision, st)
		return nil
	}))
	mux.Handle("GET /api/v1/groups/{id}/reach", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		g, err := s.Group(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		write(w, http.StatusOK, g.Revision, g)
		return nil
	}))
	for _, scope := range []string{apiv1.ReachScopeNode, apiv1.ReachScopeGroup} {
		base := "/api/v1/nodes/{id}/reach"
		if scope == apiv1.ReachScopeGroup {
			base = "/api/v1/groups/{id}/reach"
		}
		mux.Handle("PUT "+base, handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
			rev, err := ifMatch(r)
			if err != nil {
				return err
			}
			var req apiv1.NodeReachRequest
			if err := readBody(w, r, apiv1.SchemaNodeReachRequest, &req); err != nil {
				return err
			}
			rec, err := s.Put(r.Context(), actor(r), scope, r.PathValue("id"), rev, req)
			if err != nil {
				return err
			}
			write(w, http.StatusOK, rec.Revision, rec)
			return nil
		}))
		mux.Handle("DELETE "+base, handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
			if r.Header.Get("If-Match") == "" {
				return apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match header required").WithField("If-Match")
			}
			rev, err := ifMatch(r)
			if err != nil {
				return err
			}
			if err := s.Delete(r.Context(), actor(r), scope, r.PathValue("id"), rev); err != nil {
				return err
			}
			w.WriteHeader(http.StatusNoContent)
			return nil
		}))
	}
	mux.Handle("GET /api/v1/reach/enrollments", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		items, err := s.Enrollments(r.Context())
		if err != nil {
			return err
		}
		list := apiv1.ReachEnrollmentList{Schema: apiv1.SchemaReachEnrollmentList, Items: items}
		if s.opts.Enroll != nil {
			list.CAPin, _ = s.opts.Enroll.CAPin()
		}
		write(w, http.StatusOK, 0, list)
		return nil
	}))
	mux.Handle("POST /api/v1/reach/enrollments", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.ReachEnroll
		if err := readBody(w, r, apiv1.SchemaReachEnroll, &req); err != nil {
			return err
		}
		e, err := s.CreateEnrollment(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		write(w, http.StatusCreated, e.Revision, e)
		return nil
	}))
	mux.Handle("GET /api/v1/reach/enrollments/{id}", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		e, err := s.Enrollment(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		write(w, http.StatusOK, e.Revision, e)
		return nil
	}))
	mux.Handle("DELETE /api/v1/reach/enrollments/{id}", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		e, err := s.CancelEnrollment(r.Context(), actor(r), r.PathValue("id"))
		if err != nil {
			return err
		}
		write(w, http.StatusOK, e.Revision, e)
		return nil
	}))
}
