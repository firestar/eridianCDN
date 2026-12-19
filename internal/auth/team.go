package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Team management (card 20): members, invitations, last-owner protection
// and session revocation. Every write is one store transaction, so the
// last-owner check and the change it guards commit together.

func decodeUser(res store.Resource) (apiv1.User, error) {
	var u apiv1.User
	if err := json.Unmarshal(res.Data, &u); err != nil {
		return u, apiv1.Wrap(apiv1.CodeInternal, err, "decode user")
	}
	return u, nil
}

func loadUser(r *store.ReadTx, id string) (apiv1.User, uint64, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixUser); err != nil {
		return apiv1.User{}, 0, apiv1.Errorf(apiv1.CodeNotFound, "user %s not found", id)
	}
	res, err := r.Get(apiv1.ResourceUser, id)
	if err != nil {
		return apiv1.User{}, 0, err
	}
	u, err := decodeUser(res)
	return u, res.Revision, err
}

func putUser(tx *store.Tx, u apiv1.User, rev uint64, ch store.Change) (uint64, error) {
	if err := u.Validate(); err != nil {
		return 0, err
	}
	doc, err := json.Marshal(u)
	if err != nil {
		return 0, apiv1.Wrap(apiv1.CodeInternal, err, "encode user")
	}
	r, err := tx.Update(apiv1.ResourceUser, u.ID, rev, doc, ch)
	return r.Number, err
}

// eachUser calls fn for every user, in ID order.
func eachUser(r *store.ReadTx, fn func(apiv1.User) error) error {
	after := ""
	for {
		page, err := r.List(apiv1.ResourceUser, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			u, err := decodeUser(res)
			if err != nil {
				return err
			}
			if err := fn(u); err != nil {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func isActiveOwner(u apiv1.User) bool {
	return u.Role == apiv1.UserOwner && u.Status == apiv1.UserActive
}

var errLastOwner = apiv1.NewError(apiv1.CodeFailedPrecondition,
	"the cluster must keep at least one active owner; promote another member to owner first").WithDetail("reason", "last_owner")

// keepOwner fails when cur is the only active owner and next would not be
// one (next == nil: the user is removed).
func keepOwner(r *store.ReadTx, cur apiv1.User, next *apiv1.User) error {
	if !isActiveOwner(cur) || (next != nil && isActiveOwner(*next)) {
		return nil
	}
	others := 0
	if err := eachUser(r, func(u apiv1.User) error {
		if u.ID != cur.ID && isActiveOwner(u) {
			others++
		}
		return nil
	}); err != nil {
		return err
	}
	if others == 0 {
		return errLastOwner
	}
	return nil
}

// checkCustomers requires every scoped customer to exist.
func checkCustomers(r *store.ReadTx, ids []string) error {
	for _, id := range ids {
		if _, err := r.Get(apiv1.ResourceCustomer, id); err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "customer %s does not exist", id).WithField("customer_ids")
			}
			return err
		}
	}
	return nil
}

// normScope canonicalizes a grant for storage.
func normScope(role apiv1.UserRole, scope apiv1.UserScope, ids []string) (apiv1.UserScope, []string) {
	if role == apiv1.UserOwner || scope == "" || scope == apiv1.ScopeInfrastructure {
		return apiv1.ScopeInfrastructure, nil
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return apiv1.ScopeCustomers, ids
}

// revokeUserSessions revokes userID's live sessions except keep (a session
// ID, or ""), auditing each, and returns how many were revoked.
func revokeUserSessions(tx *store.Tx, userID, keep, reason string, actor apiv1.Actor, c ClientInfo) (int, error) {
	rows, err := tx.Query(`SELECT id FROM auth_sessions WHERE user_id = ? AND revoked_at = 0 AND expires_at > ? AND id != ?`,
		userID, store.Nanos(tx.Now()), keep)
	if err != nil {
		return 0, store.DBError(tx.Context(), err, "list sessions")
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, store.DBError(tx.Context(), err, "list sessions")
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, store.DBError(tx.Context(), err, "list sessions")
	}
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE auth_sessions SET revoked_at = ?, revoke_reason = ? WHERE id = ? AND revoked_at = 0`,
			store.Nanos(tx.Now()), reason, id); err != nil {
			return 0, err
		}
		if _, err := tx.Append(event("session.revoked", actor, apiv1.Subject{Kind: apiv1.ResourceSession, ID: id},
			c.data(map[string]any{"user_id": userID, "reason": reason}))); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// ---- members ----

// ListUsers returns a page of members ordered by ID.
func (s *Service) ListUsers(ctx context.Context, after string, limit int) (out []apiv1.User, err error) {
	st, err := s.Store()
	if err != nil {
		return nil, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		page, err := r.List(apiv1.ResourceUser, after, limit)
		if err != nil {
			return err
		}
		for _, res := range page {
			u, err := decodeUser(res)
			if err != nil {
				return err
			}
			out = append(out, u)
		}
		return nil
	})
	return out, err
}

// GetUser returns a member and its revision.
func (s *Service) GetUser(ctx context.Context, id string) (u apiv1.User, rev uint64, err error) {
	st, err := s.Store()
	if err != nil {
		return u, 0, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		u, rev, err = loadUser(r, id)
		return err
	})
	return u, rev, err
}

// PreviewUser reports the effective permissions member id would hold after
// req, without changing anything (card 21). It applies the same checks as
// UpdateUser, so a change that would leave no active owner or name a
// missing customer fails here first.
func (s *Service) PreviewUser(ctx context.Context, id string, req apiv1.UserUpdate) (apiv1.EffectivePermissions, error) {
	if err := req.Validate(); err != nil {
		return apiv1.EffectivePermissions{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.EffectivePermissions{}, err
	}
	var next apiv1.User
	err = st.View(ctx, func(r *store.ReadTx) error {
		cur, _, err := loadUser(r, id)
		if err != nil {
			return err
		}
		next = cur
		next.Role, next.Status = req.Role, req.Status
		next.Scope, next.CustomerIDs = normScope(req.Role, req.Scope, req.CustomerIDs)
		if err := checkCustomers(r, next.CustomerIDs); err != nil {
			return err
		}
		return keepOwner(r, cur, &next)
	})
	if err != nil {
		return apiv1.EffectivePermissions{}, err
	}
	return Effective(next), nil
}

// PreviewInvitation reports the effective permissions an invitation would
// grant once accepted (card 21). Nothing is stored.
func (s *Service) PreviewInvitation(ctx context.Context, req apiv1.TeamInvitationRequest) (apiv1.EffectivePermissions, error) {
	if err := req.Validate(); err != nil {
		return apiv1.EffectivePermissions{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.EffectivePermissions{}, err
	}
	u := apiv1.User{Role: req.Role, Status: apiv1.UserActive}
	u.Scope, u.CustomerIDs = normScope(req.Role, req.Scope, req.CustomerIDs)
	if err := st.View(ctx, func(r *store.ReadTx) error { return checkCustomers(r, u.CustomerIDs) }); err != nil {
		return apiv1.EffectivePermissions{}, err
	}
	return Effective(u), nil
}

// Activity returns the newest events userID caused or that are about them
// (sign-ins, denials, access and MFA changes), before seq when > 0.
func (s *Service) Activity(ctx context.Context, userID string, before uint64, limit int) ([]apiv1.Event, error) {
	st, err := s.Store()
	if err != nil {
		return nil, err
	}
	return st.Events(ctx, store.EventQuery{User: userID, Before: before, Desc: true, Limit: limit})
}

// UpdateUser changes a member's name, role, scope and status (team.manage).
// The last active owner cannot be demoted or disabled. Disabling revokes
// the member's sessions; role and scope changes apply to live sessions at
// their next request.
func (s *Service) UpdateUser(ctx context.Context, p *Principal, id string, rev uint64, req apiv1.UserUpdate, c ClientInfo) (apiv1.User, uint64, error) {
	if err := req.Validate(); err != nil {
		return apiv1.User{}, 0, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.User{}, 0, err
	}
	var (
		out    apiv1.User
		newRev uint64
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, _, err := loadUser(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		next := cur
		next.DisplayName = strings.TrimSpace(req.DisplayName)
		next.Role, next.Status = req.Role, req.Status
		next.Scope, next.CustomerIDs = normScope(req.Role, req.Scope, req.CustomerIDs)
		if err := checkCustomers(&tx.ReadTx, next.CustomerIDs); err != nil {
			return err
		}
		if err := keepOwner(&tx.ReadTx, cur, &next); err != nil {
			return err
		}
		changed := map[string]any{}
		if cur.Role != next.Role {
			changed["role"] = map[string]any{"from": cur.Role, "to": next.Role}
		}
		if cur.EffectiveScope() != next.EffectiveScope() || !slices.Equal(cur.CustomerIDs, next.CustomerIDs) {
			changed["scope"] = map[string]any{"from": cur.EffectiveScope(), "to": next.Scope, "customer_ids": next.CustomerIDs}
		}
		if cur.Status != next.Status {
			changed["status"] = map[string]any{"from": cur.Status, "to": next.Status}
		}
		if newRev, err = putUser(tx, next, rev, store.Change{Actor: p.Actor(), Summary: "member access updated",
			EventData: mustJSON(changed)}); err != nil {
			return err
		}
		if cur.Status == apiv1.UserActive && next.Status != apiv1.UserActive {
			if _, err := revokeUserSessions(tx, id, "", "user_disabled", p.Actor(), c); err != nil {
				return err
			}
			if _, err := revokeUserCredentials(tx, id, "user_disabled", p.Actor(), c); err != nil {
				return err
			}
		}
		out = next
		return nil
	})
	return out, newRev, err
}

// DeleteUser removes a member: its account, credentials, MFA state and
// sessions. The last active owner cannot be removed. The email can be
// invited again afterwards.
func (s *Service) DeleteUser(ctx context.Context, p *Principal, id string, rev uint64, c ClientInfo) error {
	st, err := s.Store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		cur, _, err := loadUser(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := keepOwner(&tx.ReadTx, cur, nil); err != nil {
			return err
		}
		if _, err := revokeUserSessions(tx, id, "", "user_removed", p.Actor(), c); err != nil {
			return err
		}
		if _, err := revokeUserCredentials(tx, id, "user_removed", p.Actor(), c); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM auth_api_credentials WHERE user_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM auth_credentials WHERE user_id = ?`, id); err != nil {
			return err
		}
		if err := clearMFA(tx, id); err != nil {
			return err
		}
		_, err = tx.Delete(apiv1.ResourceUser, id, rev, store.Change{Actor: p.Actor(), Summary: "member removed",
			EventData: mustJSON(map[string]any{"email": cur.Email, "role": cur.Role})})
		return err
	})
}

// ResetMFA turns off another member's MFA after they lost their
// authenticator and recovery codes (team.manage) and revokes their
// sessions. Members disable their own MFA with a code instead.
func (s *Service) ResetMFA(ctx context.Context, p *Principal, id string, c ClientInfo) (apiv1.User, uint64, error) {
	if id == p.User.ID {
		return apiv1.User{}, 0, apiv1.NewError(apiv1.CodeFailedPrecondition,
			"reset your own MFA from My account with a code or recovery code")
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.User{}, 0, err
	}
	var (
		out apiv1.User
		rev uint64
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		u, cur, err := loadUser(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := clearMFA(tx, id); err != nil {
			return err
		}
		if _, err := revokeUserSessions(tx, id, "", "mfa_reset", p.Actor(), c); err != nil {
			return err
		}
		u.MFAEnabled = false
		if rev, err = putUser(tx, u, cur, store.Change{Actor: p.Actor(), Summary: "MFA reset by an owner",
			EventData: mustJSON(c.data(map[string]any{"mfa": "reset"}))}); err != nil {
			return err
		}
		out = u
		return nil
	})
	return out, rev, err
}

// ---- sessions ----

// ListSessions returns userID's live sessions, newest first; current marks
// the caller's own.
func (s *Service) ListSessions(ctx context.Context, userID, current string) ([]apiv1.SessionInfo, error) {
	st, err := s.Store()
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := []apiv1.SessionInfo{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		rows, err := r.Query(`SELECT id, created_at, last_seen_at, expires_at, client_ip, user_agent FROM auth_sessions
			WHERE user_id = ? AND revoked_at = 0 AND expires_at > ? AND last_seen_at > ? ORDER BY created_at DESC LIMIT 1000`,
			userID, store.Nanos(now), store.Nanos(now.Add(-s.opts.SessionIdle)))
		if err != nil {
			return store.DBError(ctx, err, "list sessions")
		}
		defer rows.Close()
		for rows.Next() {
			var (
				si           = apiv1.SessionInfo{Schema: apiv1.SchemaSessionInfo, UserID: userID}
				cat, ls, exp int64
			)
			if err := rows.Scan(&si.ID, &cat, &ls, &exp, &si.ClientIP, &si.UserAgent); err != nil {
				return store.DBError(ctx, err, "list sessions")
			}
			si.CreatedAt, si.LastSeenAt, si.ExpiresAt = store.FromNanos(cat), store.FromNanos(ls), store.FromNanos(exp)
			si.Current = si.ID == current
			out = append(out, si)
		}
		return store.DBError(ctx, rows.Err(), "list sessions")
	})
	return out, err
}

// RevokeSession revokes one of userID's sessions.
func (s *Service) RevokeSession(ctx context.Context, actor apiv1.Actor, userID, sessionID, reason string, c ClientInfo) error {
	st, err := s.Store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		n, err := tx.Exec(`UPDATE auth_sessions SET revoked_at = ?, revoke_reason = ? WHERE id = ? AND user_id = ? AND revoked_at = 0`,
			store.Nanos(tx.Now()), reason, sessionID, userID)
		if err != nil {
			return err
		}
		if n == 0 {
			return apiv1.Errorf(apiv1.CodeNotFound, "session %s not found", sessionID)
		}
		_, err = tx.Append(event("session.revoked", actor, apiv1.Subject{Kind: apiv1.ResourceSession, ID: sessionID},
			c.data(map[string]any{"user_id": userID, "reason": reason})))
		return err
	})
}

// RevokeSessions revokes all of userID's sessions except keep.
func (s *Service) RevokeSessions(ctx context.Context, actor apiv1.Actor, userID, keep, reason string, c ClientInfo) (n int, err error) {
	st, err := s.Store()
	if err != nil {
		return 0, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if _, _, err := loadUser(&tx.ReadTx, userID); err != nil {
			return err
		}
		n, err = revokeUserSessions(tx, userID, keep, reason, actor, c)
		return err
	})
	return n, err
}

// ---- invitations ----

type inviteAccess struct {
	Role        apiv1.UserRole  `json:"role"`
	Scope       apiv1.UserScope `json:"scope"`
	CustomerIDs []string        `json:"customer_ids,omitempty"`
}

const inviteColumns = `id, email, display_name, access, created_by, created_at, expires_at, accepted_at, user_id, revoked_at`

func scanInvite(sc interface{ Scan(...any) error }, now time.Time) (apiv1.TeamInvitation, error) {
	var (
		inv                    = apiv1.TeamInvitation{Schema: apiv1.SchemaTeamInvitation}
		access                 string
		cat, exp, acc, revoked int64
	)
	if err := sc.Scan(&inv.ID, &inv.Email, &inv.DisplayName, &access, &inv.CreatedBy, &cat, &exp, &acc, &inv.UserID, &revoked); err != nil {
		return inv, err
	}
	var a inviteAccess
	if err := json.Unmarshal([]byte(access), &a); err != nil {
		return inv, apiv1.Wrap(apiv1.CodeInternal, err, "decode invitation")
	}
	inv.Role, inv.Scope, inv.CustomerIDs = a.Role, a.Scope, a.CustomerIDs
	inv.CreatedAt, inv.ExpiresAt = store.FromNanos(cat), store.FromNanos(exp)
	switch {
	case acc != 0:
		t := store.FromNanos(acc)
		inv.AcceptedAt, inv.State = &t, apiv1.TeamInviteAccepted
	case revoked != 0:
		t := store.FromNanos(revoked)
		inv.RevokedAt, inv.State = &t, apiv1.TeamInviteRevoked
	case !now.Before(inv.ExpiresAt):
		inv.State = apiv1.TeamInviteExpired
	default:
		inv.State = apiv1.TeamInvitePending
	}
	return inv, nil
}

// emailTaken reports a conflict when email signs in an existing account or
// has a pending invitation.
func emailTaken(r *store.ReadTx, email, exceptInvite string, now time.Time) error {
	var n int
	if err := r.QueryRow(`SELECT count(*) FROM auth_credentials WHERE login = ?`, email).Scan(&n); err != nil {
		return store.DBError(r.Context(), err, "check email")
	}
	if n > 0 {
		return apiv1.NewError(apiv1.CodeConflict, "a member with this email already exists").WithField("email")
	}
	if err := r.QueryRow(`SELECT count(*) FROM team_invitations WHERE email = ? AND id != ? AND accepted_at = 0 AND revoked_at = 0 AND expires_at > ?`,
		email, exceptInvite, store.Nanos(now)).Scan(&n); err != nil {
		return store.DBError(r.Context(), err, "check email")
	}
	if n > 0 {
		return apiv1.NewError(apiv1.CodeConflict, "this email already has a pending invitation; revoke it to invite again").WithField("email")
	}
	return nil
}

// CreateInvitation invites email with a role and scope (team.manage). The
// returned document carries the single-use token; nothing is emailed.
func (s *Service) CreateInvitation(ctx context.Context, p *Principal, req apiv1.TeamInvitationRequest, c ClientInfo) (apiv1.TeamInvitation, error) {
	if err := req.Validate(); err != nil {
		return apiv1.TeamInvitation{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.TeamInvitation{}, err
	}
	email, _ := apiv1.NormalizeEmail(req.Email)
	scope, ids := normScope(req.Role, req.Scope, req.CustomerIDs)
	ttl := apiv1.DefaultTeamInviteTTL
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	tok, err := newToken()
	if err != nil {
		return apiv1.TeamInvitation{}, err
	}
	inv := apiv1.TeamInvitation{
		Schema: apiv1.SchemaTeamInvitation, ID: apiv1.NewID(apiv1.PrefixTeamInvite), Email: email,
		DisplayName: strings.TrimSpace(req.DisplayName), Role: req.Role, Scope: scope, CustomerIDs: ids,
		State: apiv1.TeamInvitePending, CreatedBy: p.User.ID,
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if err := emailTaken(&tx.ReadTx, email, "", tx.Now()); err != nil {
			return err
		}
		if err := checkCustomers(&tx.ReadTx, ids); err != nil {
			return err
		}
		inv.CreatedAt, inv.ExpiresAt = tx.Now(), tx.Now().Add(ttl)
		access := mustJSON(inviteAccess{Role: inv.Role, Scope: scope, CustomerIDs: ids})
		if _, err := tx.Exec(`INSERT INTO team_invitations (id, token_hash, email, display_name, access, created_by, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, inv.ID, tokenHash(tok), email, inv.DisplayName, string(access), p.User.ID,
			store.Nanos(inv.CreatedAt), store.Nanos(inv.ExpiresAt)); err != nil {
			return err
		}
		_, err := tx.Append(event("team.invitation_created", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceTeamInvitation, ID: inv.ID},
			c.data(map[string]any{"email": email, "role": inv.Role, "scope": scope, "customer_ids": ids, "expires_at": inv.ExpiresAt})))
		return err
	})
	if err != nil {
		return apiv1.TeamInvitation{}, err
	}
	inv.Token = tok
	return inv, nil
}

// ListInvitations returns invitations newest first (at most 1000).
func (s *Service) ListInvitations(ctx context.Context) ([]apiv1.TeamInvitation, error) {
	st, err := s.Store()
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := []apiv1.TeamInvitation{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		rows, err := r.Query(`SELECT ` + inviteColumns + ` FROM team_invitations ORDER BY created_at DESC LIMIT 1000`)
		if err != nil {
			return store.DBError(ctx, err, "list invitations")
		}
		defer rows.Close()
		for rows.Next() {
			inv, err := scanInvite(rows, now)
			if err != nil {
				return store.DBError(ctx, err, "list invitations")
			}
			out = append(out, inv)
		}
		return store.DBError(ctx, rows.Err(), "list invitations")
	})
	return out, err
}

// RevokeInvitation cancels a pending invitation.
func (s *Service) RevokeInvitation(ctx context.Context, p *Principal, id string, c ClientInfo) error {
	st, err := s.Store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		inv, err := scanInvite(tx.QueryRow(`SELECT `+inviteColumns+` FROM team_invitations WHERE id = ?`, id), tx.Now())
		if errors.Is(err, sql.ErrNoRows) {
			return apiv1.Errorf(apiv1.CodeNotFound, "invitation %s not found", id)
		}
		if err != nil {
			return store.DBError(ctx, err, "read invitation")
		}
		if inv.State == apiv1.TeamInviteAccepted {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "invitation was already accepted; manage the member instead")
		}
		if inv.State == apiv1.TeamInviteRevoked {
			return nil
		}
		if _, err := tx.Exec(`UPDATE team_invitations SET revoked_at = ? WHERE id = ? AND revoked_at = 0 AND accepted_at = 0`,
			store.Nanos(tx.Now()), id); err != nil {
			return err
		}
		_, err = tx.Append(event("team.invitation_revoked", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceTeamInvitation, ID: id},
			c.data(map[string]any{"email": inv.Email})))
		return err
	})
}

var errBadInvite = apiv1.NewError(apiv1.CodePermissionDenied, "invitation is invalid, expired, revoked or already used; ask an owner for a new one")

// pendingInvite loads the pending invitation for token or fails with
// errBadInvite and a reason for the audit record. An invitation is only as
// good as its creator's authority: once the inviter is removed, disabled
// or loses team.manage, its outstanding invitations stop working.
func pendingInvite(r *store.ReadTx, token string, now time.Time) (apiv1.TeamInvitation, string, error) {
	inv, err := scanInvite(r.QueryRow(`SELECT `+inviteColumns+` FROM team_invitations WHERE token_hash = ?`, tokenHash(token)), now)
	if errors.Is(err, sql.ErrNoRows) {
		return inv, "invalid_token", errBadInvite
	}
	if err != nil {
		return inv, "", store.DBError(r.Context(), err, "read invitation")
	}
	if inv.State != apiv1.TeamInvitePending {
		return inv, string(inv.State), errBadInvite
	}
	creator, _, err := loadUser(r, inv.CreatedBy)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound || (err == nil && !Allowed(creator, PermTeamManage)) {
		return inv, "inviter_inactive", errBadInvite
	}
	if err != nil {
		return inv, "", err
	}
	return inv, "", nil
}

func (s *Service) rejectInvite(ctx context.Context, c ClientInfo, inv apiv1.TeamInvitation, reason string) {
	s.ipLim.fail("ip:" + c.IP)
	id := inv.ID
	if id == "" {
		id = "unknown"
	}
	s.audit(ctx, event("team.invitation_rejected", anonymousActor, apiv1.Subject{Kind: apiv1.ResourceTeamInvitation, ID: id},
		c.data(map[string]any{"reason": reason})))
}

// LookupInvitation returns a pending invitation (without token) for the
// public accept page. Failures are throttled per client address.
func (s *Service) LookupInvitation(ctx context.Context, req apiv1.TeamInvitationToken, c ClientInfo) (apiv1.TeamInvitation, error) {
	if err := req.Validate(); err != nil {
		return apiv1.TeamInvitation{}, err
	}
	if err := s.throttle(c.IP, ""); err != nil {
		return apiv1.TeamInvitation{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.TeamInvitation{}, err
	}
	var (
		inv    apiv1.TeamInvitation
		reason string
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		inv, reason, err = pendingInvite(r, req.Token, s.now())
		return err
	})
	if reason != "" {
		s.rejectInvite(ctx, c, inv, reason)
	}
	return inv, err
}

// AcceptInvitation creates the invited account with its own password and
// signs it in. The token is consumed in the same transaction, so a token
// creates at most one account.
func (s *Service) AcceptInvitation(ctx context.Context, req apiv1.TeamInvitationAccept, c ClientInfo) (apiv1.Session, string, error) {
	if err := req.Validate(); err != nil {
		return apiv1.Session{}, "", err
	}
	if err := s.throttle(c.IP, ""); err != nil {
		return apiv1.Session{}, "", err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.Session{}, "", err
	}
	// Cheap check first so a wrong token never costs a password hash.
	var (
		inv    apiv1.TeamInvitation
		reason string
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		inv, reason, err = pendingInvite(r, req.Token, s.now())
		return err
	}); err != nil {
		if reason != "" {
			s.rejectInvite(ctx, c, inv, reason)
		}
		return apiv1.Session{}, "", err
	}
	hash, err := s.hash(ctx, req.Password)
	if err != nil {
		return apiv1.Session{}, "", err
	}
	var (
		sess  apiv1.Session
		token string
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		inv, reason, err = pendingInvite(&tx.ReadTx, req.Token, tx.Now())
		if err != nil {
			return err
		}
		if err := emailTaken(&tx.ReadTx, inv.Email, inv.ID, tx.Now()); err != nil {
			reason = "email_taken"
			return err
		}
		// Customers deleted since the invitation drop out of its scope.
		ids := inv.CustomerIDs[:0:0]
		for _, id := range inv.CustomerIDs {
			if _, err := tx.Get(apiv1.ResourceCustomer, id); err == nil {
				ids = append(ids, id)
			}
		}
		if inv.Scope == apiv1.ScopeCustomers && len(ids) == 0 {
			reason = "customers_removed"
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "every customer this invitation was scoped to has been removed; ask an owner for a new invitation")
		}
		name := strings.TrimSpace(req.DisplayName)
		if name == "" {
			name = inv.DisplayName
		}
		if name == "" {
			name, _, _ = strings.Cut(inv.Email, "@")
		}
		user := apiv1.User{
			Schema: apiv1.SchemaUser, ID: apiv1.NewID(apiv1.PrefixUser), Email: inv.Email, DisplayName: truncate(name, 100),
			Role: inv.Role, Status: apiv1.UserActive, CreatedAt: tx.Now(), Scope: inv.Scope, CustomerIDs: ids,
		}
		if err := user.Validate(); err != nil {
			return err
		}
		doc, err := json.Marshal(user)
		if err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "encode user")
		}
		if _, err := tx.Create(apiv1.ResourceUser, user.ID, doc, store.Change{
			Actor: userActor(user.ID), Summary: "member joined by invitation",
			EventData: mustJSON(map[string]any{"role": user.Role, "scope": user.Scope, "invitation_id": inv.ID}),
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO auth_credentials (user_id, login, password_hash, updated_at) VALUES (?, ?, ?, ?)`,
			user.ID, user.Email, hash, store.Nanos(tx.Now())); err != nil {
			return err
		}
		n, err := tx.Exec(`UPDATE team_invitations SET accepted_at = ?, user_id = ? WHERE id = ? AND accepted_at = 0 AND revoked_at = 0`,
			store.Nanos(tx.Now()), user.ID, inv.ID)
		if err != nil {
			return err
		}
		if n != 1 {
			reason = "already_used"
			return errBadInvite
		}
		if _, err := tx.Append(event("team.invitation_accepted", userActor(user.ID), apiv1.Subject{Kind: apiv1.ResourceTeamInvitation, ID: inv.ID},
			c.data(map[string]any{"user_id": user.ID, "email": user.Email}))); err != nil {
			return err
		}
		sess, token, err = s.createSession(tx, user, c, "invitation")
		return err
	})
	if err != nil {
		if reason != "" {
			s.rejectInvite(ctx, c, inv, reason)
		}
		return apiv1.Session{}, "", err
	}
	return sess, token, nil
}
