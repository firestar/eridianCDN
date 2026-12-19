package remote

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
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
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func writeDoc(w http.ResponseWriter, status int, e apiv1.RemoteEnrollment) {
	w.Header().Set("ETag", apiv1.ETag(e.Revision))
	httpapi.WriteJSON(w, status, e)
}

// Routes registers the operator API (session + CSRF, behind
// auth.Service.Protect):
//
//	GET  /api/v1/remote-targets                    Page[meridian.remote_target/v1] (configured targets, no secrets)
//	POST /api/v1/remote-enrollments                meridian.remote_enrollment_request/v1 -> 201 meridian.remote_enrollment/v1
//	GET  /api/v1/remote-enrollments                Page[meridian.remote_enrollment/v1] (after, limit)
//	GET  /api/v1/remote-enrollments/{id}           meridian.remote_enrollment/v1 + ETag
//	POST /api/v1/remote-enrollments/{id}/cancel    If-Match -> meridian.remote_enrollment/v1
//	POST /api/v1/remote-enrollments/{id}/retry     If-Match -> meridian.remote_enrollment/v1
//
// Approving the enrolled node stays POST /api/v1/nodes/{id}/approve with the
// fingerprint shown on the enrollment.
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	mux.Handle("GET /api/v1/remote-targets", a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.RemoteTarget]{Items: s.Targets()})
	})))
	mux.Handle("POST /api/v1/remote-enrollments", a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.RemoteEnrollmentRequest
		if err := readJSON(w, r, apiv1.SchemaRemoteEnrollmentRequest, &req); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		e, err := s.Create(r.Context(), actor(r), req)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeDoc(w, http.StatusCreated, e)
	})))
	mux.Handle("GET /api/v1/remote-enrollments", a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit"))
				return
			}
			limit = n
		}
		items, err := s.List(r.Context(), q.Get("after"), limit)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		p := apiv1.Page[apiv1.RemoteEnrollment]{Items: items}
		if p.Items == nil {
			p.Items = []apiv1.RemoteEnrollment{}
		}
		want := limit
		if want == 0 {
			want = 100
		}
		if n := len(items); n > 0 && (n == want || n == 1000) {
			p.NextCursor = items[n-1].ID
		}
		httpapi.WriteJSON(w, http.StatusOK, p)
	})))
	mux.Handle("GET /api/v1/remote-enrollments/{id}", a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e, err := s.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeDoc(w, http.StatusOK, e)
	})))
	for _, op := range []struct {
		path string
		fn   func(*Service, *http.Request, apiv1.Actor, string, uint64) (apiv1.RemoteEnrollment, error)
	}{
		{"cancel", func(s *Service, r *http.Request, a apiv1.Actor, id string, rev uint64) (apiv1.RemoteEnrollment, error) {
			return s.Cancel(r.Context(), a, id, rev)
		}},
		{"retry", func(s *Service, r *http.Request, a apiv1.Actor, id string, rev uint64) (apiv1.RemoteEnrollment, error) {
			return s.Retry(r.Context(), a, id, rev)
		}},
	} {
		mux.Handle("POST /api/v1/remote-enrollments/{id}/"+op.path, a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rev, err := ifMatch(r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			if rev == 0 {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match with the current revision is required").WithField("If-Match"))
				return
			}
			e, err := op.fn(s, r, actor(r), r.PathValue("id"), rev)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			writeDoc(w, http.StatusOK, e)
		})))
	}
}
