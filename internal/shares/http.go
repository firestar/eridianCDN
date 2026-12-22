package shares

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const (
	maxBody      = 64 << 10
	maxBatchBody = 1 << 20 // MaxShareBatch items
)

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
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

func pageParams(r *http.Request) (string, int, error) {
	q := r.URL.Query()
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return "", 0, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
		}
		limit = n
	}
	return q.Get("after"), limit, nil
}

func writeDoc(w http.ResponseWriter, status int, rev uint64, v any) {
	if rev > 0 {
		w.Header().Set("ETag", apiv1.ETag(rev))
	}
	httpapi.WriteJSON(w, status, v)
}

// handler adapts a function returning an error to an http.HandlerFunc.
func handler(f func(w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := f(w, r); err != nil {
			httpapi.WriteError(w, err)
		}
	}
}

// Routes registers the share API on the controller's /api/ mux (behind
// auth.Service.Protect; session + CSRF; cluster.read / cluster.edit):
//
//	GET    /api/v1/shares                              Page[eridian.share/v1] (after, limit)
//	POST   /api/v1/shares                              eridian.share_request/v1 -> 201 eridian.share/v1
//	GET    /api/v1/shares/{id}                         eridian.share/v1 + ETag
//	PUT    /api/v1/shares/{id}                         If-Match + eridian.share_request/v1 -> eridian.share/v1
//	DELETE /api/v1/shares/{id}                         If-Match; refused while it has members -> 204
//	POST   /api/v1/shares/{id}/pause                   If-Match + eridian.share_pause/v1 -> eridian.share/v1
//	GET    /api/v1/shares/{id}/members                 Page[eridian.share_member/v1] (after = node ID, limit)
//	POST   /api/v1/shares/{id}/assignments             eridian.share_assignment/v1 -> eridian.share_assignment_result/v1
//	GET    /api/v1/shares/{id}/members/{node}          eridian.share_member/v1 + ETag
//	PUT    /api/v1/shares/{id}/members/{node}          [If-Match] + eridian.share_member_request/v1 -> 201 created / 200
//	DELETE /api/v1/shares/{id}/members/{node}          If-Match -> 204
//	POST   /api/v1/shares/{id}/members/{node}/pause    If-Match + eridian.share_pause/v1 -> eridian.share_member/v1
//	GET    /api/v1/nodes/{id}/shares                   Page[eridian.share_member/v1] (all of the node's memberships)
//	GET    /api/v1/shares/{id}/placement               eridian.share_placement/v1 (card 12: zones, copies, capacity, backlog)
//	POST   /api/v1/shares/{id}/placement/plan          eridian.placement_plan_request/v1 -> eridian.share_placement/v1 (dry run)
//	POST   /api/v1/shares/{id}/placement/whatif        eridian.placement_whatif_request/v1 -> eridian.placement_whatif/v1 (PG6 dry run: hypothetical servers, copies compare)
//	GET    /api/v1/shares/{id}/catchup                 eridian.share_catchup/v1 (PG7: per-server catch-up; node_id)
//	GET    /api/v1/nodes/{id}/catchup                  eridian.node_catchup/v1 (PG7: the server's catch-up per share)
//	PUT    /api/v1/shares/{id}/files/{path...}         raw body -> eridian.share_file_upload/v1 (v45; see fileRoutes)
//	DELETE /api/v1/shares/{id}/files/{path...}         -> eridian.share_file_delete/v1 (v45)
//	GET    /api/v1/shares/{id}/file-list               eridian.share_file_list/v1 (v46; see readRoutes)
//	GET    /api/v1/shares/{id}/files/{path...}         the file's bytes (v46; share_content.read)
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	read := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterRead, handler(f))
	}
	edit := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterEdit, handler(f))
	}

	mux.Handle("GET /api/v1/shares", read(func(w http.ResponseWriter, r *http.Request) error {
		after, limit, err := pageParams(r)
		if err != nil {
			return err
		}
		items, err := s.ListShares(r.Context(), after, limit)
		if err != nil {
			return err
		}
		cursor := ""
		if n := len(items); n > 0 && n == pageLimit(limit) {
			cursor = items[n-1].ID
		}
		httpapi.WriteJSON(w, http.StatusOK, s.SharePage(r.Context(), items, cursor))
		return nil
	}))
	mux.Handle("POST /api/v1/shares", edit(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.ShareRequest
		if err := readJSON(w, r, maxBody, apiv1.SchemaShareRequest, &req); err != nil {
			return err
		}
		sh, err := s.CreateShare(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusCreated, sh.Revision, sh)
		return nil
	}))
	mux.Handle("GET /api/v1/shares/{id}", read(func(w http.ResponseWriter, r *http.Request) error {
		sh, err := s.GetShare(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, sh.Revision, sh)
		return nil
	}))
	mux.Handle("PUT /api/v1/shares/{id}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.ShareRequest
		if err := readJSON(w, r, maxBody, apiv1.SchemaShareRequest, &req); err != nil {
			return err
		}
		sh, err := s.UpdateShare(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, sh.Revision, sh)
		return nil
	}))
	mux.Handle("DELETE /api/v1/shares/{id}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		if err := s.DeleteShare(r.Context(), actor(r), r.PathValue("id"), rev); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("POST /api/v1/shares/{id}/pause", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.SharePause
		if err := readJSON(w, r, maxBody, apiv1.SchemaSharePause, &req); err != nil {
			return err
		}
		sh, err := s.PauseShare(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, sh.Revision, sh)
		return nil
	}))
	mux.Handle("GET /api/v1/shares/{id}/members", read(func(w http.ResponseWriter, r *http.Request) error {
		after, limit, err := pageParams(r)
		if err != nil {
			return err
		}
		items, cursor, err := s.ListMembers(r.Context(), r.PathValue("id"), after, limit)
		if err != nil {
			return err
		}
		if items == nil {
			items = []apiv1.ShareMember{}
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.ShareMember]{Items: items, NextCursor: cursor})
		return nil
	}))
	mux.Handle("POST /api/v1/shares/{id}/assignments", edit(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.ShareAssignment
		if err := readJSON(w, r, maxBatchBody, apiv1.SchemaShareAssignment, &req); err != nil {
			return err
		}
		res, err := s.Assign(r.Context(), actor(r), r.PathValue("id"), req)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, res)
		return nil
	}))
	mux.Handle("GET /api/v1/shares/{id}/members/{node}", read(func(w http.ResponseWriter, r *http.Request) error {
		m, err := s.GetMember(r.Context(), r.PathValue("id"), r.PathValue("node"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		writeDoc(w, http.StatusOK, m.Revision, m)
		return nil
	}))
	mux.Handle("PUT /api/v1/shares/{id}/members/{node}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.ShareMemberRequest
		if err := readJSON(w, r, maxBody, apiv1.SchemaShareMemberRequest, &req); err != nil {
			return err
		}
		m, err := s.PutMember(r.Context(), actor(r), r.PathValue("id"), r.PathValue("node"), rev, req)
		if err != nil {
			return err
		}
		code := http.StatusOK
		if rev == 0 {
			code = http.StatusCreated
		}
		writeDoc(w, code, m.Revision, m)
		return nil
	}))
	mux.Handle("DELETE /api/v1/shares/{id}/members/{node}", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		if err := s.DeleteMember(r.Context(), actor(r), r.PathValue("id"), r.PathValue("node"), rev); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("POST /api/v1/shares/{id}/members/{node}/pause", edit(func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.SharePause
		if err := readJSON(w, r, maxBody, apiv1.SchemaSharePause, &req); err != nil {
			return err
		}
		m, err := s.PauseMember(r.Context(), actor(r), r.PathValue("id"), r.PathValue("node"), rev, req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, m.Revision, m)
		return nil
	}))
	mux.Handle("GET /api/v1/nodes/{id}/shares", read(func(w http.ResponseWriter, r *http.Request) error {
		items, err := s.ListNodeMembers(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		if items == nil {
			items = []apiv1.ShareMember{}
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.ShareMember]{Items: items})
		return nil
	}))
	mux.Handle("GET /api/v1/shares/{id}/placement", read(func(w http.ResponseWriter, r *http.Request) error {
		st, err := s.Placement(r.Context(), r.PathValue("id"), nil, false)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, st)
		return nil
	}))
	// A plan is a dry run: it changes nothing, so cluster.read suffices
	// (still POST, so it carries the CSRF token).
	mux.Handle("POST /api/v1/shares/{id}/placement/plan", read(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.PlacementPlanRequest
		if err := readJSON(w, r, maxBody, apiv1.SchemaPlacementPlanRequest, &req); err != nil {
			return err
		}
		st, err := s.Placement(r.Context(), r.PathValue("id"), req.Placement, true)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, st)
		return nil
	}))
	// PG6 what-if: hypothetical servers and a copies comparison, also a
	// dry run.
	mux.Handle("POST /api/v1/shares/{id}/placement/whatif", read(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.PlacementWhatIfRequest
		if err := readJSON(w, r, maxBody, apiv1.SchemaPlacementWhatIfRequest, &req); err != nil {
			return err
		}
		res, err := s.PlacementWhatIf(r.Context(), r.PathValue("id"), req)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, res)
		return nil
	}))
	// Conflicts, retained versions, restore and resolve (card 24).
	s.conflictRoutes(mux, a)
	// Per-server catch-up status (PG7).
	s.catchupRoutes(mux, a)
	// File upload and delete through the controller (contract v45).
	s.fileRoutes(mux, a)
	// Listing every file and downloading one (contract v46).
	s.readRoutes(mux, a)
}
