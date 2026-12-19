package auth

import (
	"net/http"
	"strconv"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func handle(f func(w http.ResponseWriter, r *http.Request, p *Principal) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := PrincipalFrom(r.Context())
		if !ok {
			writeError(w, errNoSession)
			return
		}
		if err := f(w, r, p); err != nil {
			writeError(w, err)
		}
	}
}

func writeUser(w http.ResponseWriter, status int, u apiv1.User, rev uint64) {
	w.Header().Set("ETag", apiv1.ETag(rev))
	httpapi.WriteJSON(w, status, u)
}

func pageLimit(r *http.Request) (int, error) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return 100, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
	}
	return min(n, 1000), nil
}

// writeActivity serves a newest-first event page for userID; next_cursor is
// passed back as before=<seq>.
func (s *Service) writeActivity(w http.ResponseWriter, r *http.Request, userID string) error {
	limit, err := pageLimit(r)
	if err != nil {
		return err
	}
	var before uint64
	if v := r.URL.Query().Get("before"); v != "" {
		if before, err = strconv.ParseUint(v, 10, 64); err != nil {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "before must be an event seq").WithField("before")
		}
	}
	evs, err := s.Activity(r.Context(), userID, before, limit)
	if err != nil {
		return err
	}
	page := apiv1.Page[apiv1.Event]{Items: evs}
	if page.Items == nil {
		page.Items = []apiv1.Event{}
	}
	if n := len(evs); n > 0 && n == limit {
		page.NextCursor = strconv.FormatUint(evs[n-1].Seq, 10)
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, page)
	return nil
}

// teamRoutes registers team access endpoints (card 20). All need a session
// except invitation lookup/accept; writes need CSRF.
//
//	GET    /api/v1/users                      team.read   Page[eridian.user/v1] (after, limit)
//	GET    /api/v1/users/{id}                 team.read   eridian.user/v1 + ETag
//	PUT    /api/v1/users/{id}                 team.manage If-Match + eridian.user_update/v1 -> eridian.user/v1
//	DELETE /api/v1/users/{id}                 team.manage If-Match -> 204
//	GET    /api/v1/users/{id}/permissions     team.read   eridian.effective_permissions/v1
//	POST   /api/v1/users/{id}/permissions/preview team.manage eridian.user_update/v1 -> eridian.effective_permissions/v1 (nothing changes)
//	GET    /api/v1/users/{id}/activity        audit.read  Page[eridian.event/v1] newest first (before, limit)
//	GET    /api/v1/users/{id}/sessions        team.manage Page[eridian.session_info/v1]
//	DELETE /api/v1/users/{id}/sessions        team.manage -> eridian.session_revocation/v1
//	DELETE /api/v1/users/{id}/mfa             team.manage MFA recovery reset -> eridian.user/v1
//	GET    /api/v1/team/invitations           team.read   Page[eridian.team_invitation/v1]
//	POST   /api/v1/team/invitations           team.manage eridian.team_invitation_request/v1 -> 201 (with token)
//	POST   /api/v1/team/invitations/preview   team.manage eridian.team_invitation_request/v1 -> eridian.effective_permissions/v1 (nothing stored)
//	DELETE /api/v1/team/invitations/{id}      team.manage -> 204
//	POST   /api/v1/team/invitations/lookup    public eridian.team_invitation_token/v1 -> eridian.team_invitation/v1
//	POST   /api/v1/team/invitations/accept    public eridian.team_invitation_accept/v1 -> 201 eridian.session/v1 + cookie
//
// Every signed-in user manages their own account:
//
//	GET    /api/v1/me                         eridian.user/v1 + ETag
//	PUT    /api/v1/me/profile                 If-Match + eridian.profile_update/v1 -> eridian.user/v1
//	PUT    /api/v1/me/password                eridian.password_change/v1 -> eridian.session_revocation/v1
//	GET    /api/v1/me/permissions             eridian.effective_permissions/v1
//	GET    /api/v1/me/activity                Page[eridian.event/v1] own access history, newest first (before, limit)
//	GET    /api/v1/me/sessions                Page[eridian.session_info/v1]
//	DELETE /api/v1/me/sessions                revoke all others -> eridian.session_revocation/v1
//	DELETE /api/v1/me/sessions/{id}           -> 204 (the current one also signs out)
//	GET    /api/v1/me/mfa                     eridian.mfa_status/v1
//	POST   /api/v1/me/mfa/setup               eridian.mfa_challenge/v1 -> eridian.mfa_setup/v1
//	POST   /api/v1/me/mfa/enable              eridian.mfa_code/v1 -> eridian.recovery_codes/v1
//	POST   /api/v1/me/mfa/disable             eridian.mfa_challenge/v1 -> eridian.mfa_status/v1
//	POST   /api/v1/me/mfa/recovery-codes      eridian.mfa_challenge/v1 -> eridian.recovery_codes/v1
func (s *Service) teamRoutes(mux *http.ServeMux) {
	read := func(f func(http.ResponseWriter, *http.Request, *Principal) error) http.Handler {
		return s.Require(PermTeamRead, handle(f))
	}
	manage := func(f func(http.ResponseWriter, *http.Request, *Principal) error) http.Handler {
		return s.Require(PermTeamManage, handle(f))
	}

	// ---- members ----
	mux.Handle("GET /api/v1/users", read(func(w http.ResponseWriter, r *http.Request, _ *Principal) error {
		limit, err := pageLimit(r)
		if err != nil {
			return err
		}
		items, err := s.ListUsers(r.Context(), r.URL.Query().Get("after"), limit)
		if err != nil {
			return err
		}
		page := apiv1.Page[apiv1.User]{Items: s.withLastActive(r.Context(), items)}
		if page.Items == nil {
			page.Items = []apiv1.User{}
		}
		if n := len(items); n > 0 && n == limit {
			page.NextCursor = items[n-1].ID
		}
		httpapi.WriteJSON(w, http.StatusOK, page)
		return nil
	}))
	mux.Handle("GET /api/v1/users/{id}", read(func(w http.ResponseWriter, r *http.Request, _ *Principal) error {
		u, rev, err := s.GetUser(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeUser(w, http.StatusOK, s.withLastActive(r.Context(), []apiv1.User{u})[0], rev)
		return nil
	}))
	mux.Handle("PUT /api/v1/users/{id}", manage(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.UserUpdate
		if err := readJSON(w, r, apiv1.SchemaUserUpdate, &req); err != nil {
			return err
		}
		u, nrev, err := s.UpdateUser(r.Context(), p, r.PathValue("id"), rev, req, Client(r))
		if err != nil {
			return err
		}
		writeUser(w, http.StatusOK, u, nrev)
		return nil
	}))
	mux.Handle("DELETE /api/v1/users/{id}", manage(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		if err := s.DeleteUser(r.Context(), p, r.PathValue("id"), rev, Client(r)); err != nil {
			return err
		}
		if r.PathValue("id") == p.User.ID {
			s.setCookie(w, r, "", time.Time{})
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("GET /api/v1/users/{id}/permissions", read(func(w http.ResponseWriter, r *http.Request, _ *Principal) error {
		u, _, err := s.GetUser(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, Effective(u))
		return nil
	}))
	mux.Handle("POST /api/v1/users/{id}/permissions/preview", manage(func(w http.ResponseWriter, r *http.Request, _ *Principal) error {
		var req apiv1.UserUpdate
		if err := readJSON(w, r, apiv1.SchemaUserUpdate, &req); err != nil {
			return err
		}
		e, err := s.PreviewUser(r.Context(), r.PathValue("id"), req)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, e)
		return nil
	}))
	mux.Handle("GET /api/v1/users/{id}/activity", s.Require(PermAuditRead, handle(func(w http.ResponseWriter, r *http.Request, _ *Principal) error {
		id := r.PathValue("id")
		if _, _, err := s.GetUser(r.Context(), id); err != nil {
			return err
		}
		return s.writeActivity(w, r, id)
	})))
	mux.Handle("GET /api/v1/users/{id}/sessions", manage(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		id := r.PathValue("id")
		if _, _, err := s.GetUser(r.Context(), id); err != nil {
			return err
		}
		items, err := s.ListSessions(r.Context(), id, p.Session.ID)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.SessionInfo]{Items: items})
		return nil
	}))
	mux.Handle("DELETE /api/v1/users/{id}/sessions", manage(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		id := r.PathValue("id")
		keep := ""
		if id == p.User.ID {
			keep = p.Session.ID // revoking your own sessions keeps this one
		}
		n, err := s.RevokeSessions(r.Context(), p.Actor(), id, keep, "revoked_by_owner", Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.SessionRevocation{Schema: apiv1.SchemaSessionRevocation, Revoked: n})
		return nil
	}))
	mux.Handle("DELETE /api/v1/users/{id}/mfa", manage(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		u, rev, err := s.ResetMFA(r.Context(), p, r.PathValue("id"), Client(r))
		if err != nil {
			return err
		}
		writeUser(w, http.StatusOK, u, rev)
		return nil
	}))

	// ---- invitations ----
	mux.Handle("GET /api/v1/team/invitations", read(func(w http.ResponseWriter, r *http.Request, _ *Principal) error {
		items, err := s.ListInvitations(r.Context())
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.TeamInvitation]{Items: items})
		return nil
	}))
	mux.Handle("POST /api/v1/team/invitations", manage(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		var req apiv1.TeamInvitationRequest
		if err := readJSON(w, r, apiv1.SchemaTeamInvitationRequest, &req); err != nil {
			return err
		}
		inv, err := s.CreateInvitation(r.Context(), p, req, Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusCreated, inv)
		return nil
	}))
	mux.Handle("POST /api/v1/team/invitations/preview", manage(func(w http.ResponseWriter, r *http.Request, _ *Principal) error {
		var req apiv1.TeamInvitationRequest
		if err := readJSON(w, r, apiv1.SchemaTeamInvitationRequest, &req); err != nil {
			return err
		}
		e, err := s.PreviewInvitation(r.Context(), req)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, e)
		return nil
	}))
	mux.Handle("DELETE /api/v1/team/invitations/{id}", manage(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		if err := s.RevokeInvitation(r.Context(), p, r.PathValue("id"), Client(r)); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.HandleFunc("POST /api/v1/team/invitations/lookup", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.TeamInvitationToken
		if err := readJSON(w, r, apiv1.SchemaTeamInvitationToken, &req); err != nil {
			writeError(w, err)
			return
		}
		inv, err := s.LookupInvitation(r.Context(), req, Client(r))
		if err != nil {
			writeError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, inv)
	})
	mux.HandleFunc("POST /api/v1/team/invitations/accept", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.TeamInvitationAccept
		if err := readJSON(w, r, apiv1.SchemaTeamInvitationAccept, &req); err != nil {
			writeError(w, err)
			return
		}
		sess, token, err := s.AcceptInvitation(r.Context(), req, Client(r))
		if err != nil {
			writeError(w, err)
			return
		}
		s.setCookie(w, r, token, sess.ExpiresAt)
		httpapi.WriteJSON(w, http.StatusCreated, sess)
	})

	// ---- my account ----
	me := func(f func(http.ResponseWriter, *http.Request, *Principal) error) http.Handler { return handle(f) }
	mux.Handle("GET /api/v1/me", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		u, rev, err := s.Me(r.Context(), p)
		if err != nil {
			return err
		}
		writeUser(w, http.StatusOK, s.withLastActive(r.Context(), []apiv1.User{u})[0], rev)
		return nil
	}))
	mux.Handle("PUT /api/v1/me/profile", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.ProfileUpdate
		if err := readJSON(w, r, apiv1.SchemaProfileUpdate, &req); err != nil {
			return err
		}
		u, nrev, err := s.UpdateProfile(r.Context(), p, rev, req, Client(r))
		if err != nil {
			return err
		}
		writeUser(w, http.StatusOK, u, nrev)
		return nil
	}))
	mux.Handle("PUT /api/v1/me/password", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		var req apiv1.PasswordChange
		if err := readJSON(w, r, apiv1.SchemaPasswordChange, &req); err != nil {
			return err
		}
		n, err := s.ChangePassword(r.Context(), p, req, Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.SessionRevocation{Schema: apiv1.SchemaSessionRevocation, Revoked: n})
		return nil
	}))
	mux.Handle("GET /api/v1/me/permissions", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		httpapi.WriteJSON(w, http.StatusOK, Effective(p.User))
		return nil
	}))
	mux.Handle("GET /api/v1/me/sessions", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		items, err := s.ListSessions(r.Context(), p.User.ID, p.Session.ID)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.SessionInfo]{Items: items})
		return nil
	}))
	mux.Handle("DELETE /api/v1/me/sessions", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		n, err := s.RevokeSessions(r.Context(), p.Actor(), p.User.ID, p.Session.ID, "revoked_by_user", Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.SessionRevocation{Schema: apiv1.SchemaSessionRevocation, Revoked: n})
		return nil
	}))
	mux.Handle("GET /api/v1/me/activity", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		return s.writeActivity(w, r, p.User.ID)
	}))
	mux.Handle("DELETE /api/v1/me/sessions/{id}", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		id := r.PathValue("id")
		reason := "revoked_by_user"
		if id == p.Session.ID {
			reason = "logout"
		}
		if err := s.RevokeSession(r.Context(), p.Actor(), p.User.ID, id, reason, Client(r)); err != nil {
			return err
		}
		if id == p.Session.ID {
			s.setCookie(w, r, "", time.Time{})
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("GET /api/v1/me/mfa", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		st, err := s.MFAStatus(r.Context(), p.User.ID)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, st)
		return nil
	}))
	mux.Handle("POST /api/v1/me/mfa/setup", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		var req apiv1.MFAChallenge
		if err := readJSON(w, r, apiv1.SchemaMFAChallenge, &req); err != nil {
			return err
		}
		out, err := s.BeginMFA(r.Context(), p, req, Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("POST /api/v1/me/mfa/enable", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		var req apiv1.MFACode
		if err := readJSON(w, r, apiv1.SchemaMFACode, &req); err != nil {
			return err
		}
		out, err := s.EnableMFA(r.Context(), p, req, Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("POST /api/v1/me/mfa/disable", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		var req apiv1.MFAChallenge
		if err := readJSON(w, r, apiv1.SchemaMFAChallenge, &req); err != nil {
			return err
		}
		out, err := s.DisableMFA(r.Context(), p, req, Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("POST /api/v1/me/mfa/recovery-codes", me(func(w http.ResponseWriter, r *http.Request, p *Principal) error {
		var req apiv1.MFAChallenge
		if err := readJSON(w, r, apiv1.SchemaMFAChallenge, &req); err != nil {
			return err
		}
		out, err := s.RegenerateRecoveryCodes(r.Context(), p, req, Client(r))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
}
