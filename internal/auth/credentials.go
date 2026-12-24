package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// API credentials (card MCP1): bearer secrets for scripts and the MCP
// bridge. A credential is owned by one user and holds a set of grants; on
// every request its effective permissions are grants ∩ what the owner may
// do right now (Allowed: role, active status, customer scope), and its
// customer reach is the owner's current scope. Credentials are managed only
// from browser sessions with CSRF and re-authentication; bearer requests
// never reach session, account (/api/v1/me...), credential or setup routes.

// credentialRetention keeps expired and revoked rows listed for audit
// lookups before pruning.
const credentialRetention = 30 * 24 * time.Hour

// readOnlyGrants is the default grant set of a new credential.
var readOnlyGrants = []Permission{PermAuditRead, PermTeamRead, PermClusterRead, PermCustomerRead, PermServiceRead, PermDNSRead}

// grantable permissions may be put on a credential. Team management and
// grantable permissions may be put on a credential. Team management and
// setup stay browser-only: they change who can sign in and need MFA.
// credentials.secret_write is grantable but never a default: it lets the
// credential write secret material without a fresh password. Nor is
// share_content.read or service_log.read, although they only read: they
// open the data itself and personal data.
var grantable = map[Permission]bool{
	PermAuditRead: true, PermTeamRead: true, PermClusterRead: true, PermClusterEdit: true,
	PermCustomerRead: true, PermCustomerEdit: true, PermCustomerManage: true,
	PermServiceRead: true, PermServiceEdit: true, PermCredentialSecretWrite: true,
	PermShareContentRead: true, PermServiceLogRead: true, PermDNSRead: true, PermDNSEdit: true,
}

// GrantablePermissions lists the permissions a credential may carry, in
// AllPermissions order.
func GrantablePermissions() []string {
	var out []string
	for _, p := range AllPermissions {
		if grantable[p] {
			out = append(out, string(p))
		}
	}
	return out
}

// credential is the authenticated API credential (or, kind ViaMCPGrant,
// the remote MCP OAuth grant) behind a Principal.
type credential struct {
	id     string
	grants map[Permission]bool
	row    credentialRow // as read when the request authenticated (API credentials only)
	kind   string        // viaAPICredential or ViaMCPGrant
}

// credentialEffective lists the permissions a credential with grants holds
// for u now.
func credentialEffective(u apiv1.User, grants map[Permission]bool) []string {
	out := []string{}
	for _, p := range AllPermissions {
		if grants[p] && Allowed(u, p) {
			out = append(out, string(p))
		}
	}
	return out
}

func newCredentialToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "generate token")
	}
	return apiv1.APICredentialTokenPrefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func tokenHint(tok string) string { return tok[len(tok)-4:] }

var (
	errBadCredential = apiv1.NewError(apiv1.CodeUnauthenticated, "API credential is invalid, expired or revoked")
	errBrowserOnly   = apiv1.NewError(apiv1.CodePermissionDenied, "API credentials are managed from a signed-in browser session")
	errNotCredential = apiv1.NewError(apiv1.CodePermissionDenied,
		"this endpoint describes the API credential on the request; send Authorization: Bearer with an API credential")
)

// bearerToken returns the Authorization: Bearer value and whether the
// header was present at all.
func bearerToken(h string) (string, bool) {
	if h == "" {
		return "", false
	}
	scheme, tok, _ := strings.Cut(strings.TrimSpace(h), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", true
	}
	return strings.TrimSpace(tok), true
}

// credentialExcluded reports routes an API credential (or MCP grant) may
// never call: sign-in and sessions, invitation acceptance (it opens a
// session), the caller's own account (password, MFA, sessions,
// credentials, MCP authorizations), any credential management, OAuth
// consent and first-install setup.
func credentialExcluded(path string) bool {
	switch {
	case path == "/api/v1/session" || strings.HasPrefix(path, "/api/v1/session/"):
	case path == "/api/v1/me" || strings.HasPrefix(path, "/api/v1/me/"):
	case path == "/api/v1/setup" || strings.HasPrefix(path, "/api/v1/setup/"):
	case path == "/api/v1/oauth" || strings.HasPrefix(path, "/api/v1/oauth/"):
	case strings.HasPrefix(path, "/api/v1/team/invitations/lookup"), strings.HasPrefix(path, "/api/v1/team/invitations/accept"):
	case strings.Contains(path, "/api-credentials"):
	default:
		return false
	}
	return true
}

// credentialRow is a stored credential.
type credentialRow struct {
	id, userID, name, hint, lastIP, reason string
	perms                                  []string
	created, expires, rotated, used, revok int64
}

const credentialCols = `id, user_id, name, permissions, hint, created_at, expires_at, rotated_at, last_used_at, last_used_ip, revoked_at, revoke_reason`

func scanCredential(sc interface{ Scan(...any) error }) (credentialRow, error) {
	var (
		c     credentialRow
		perms string
	)
	if err := sc.Scan(&c.id, &c.userID, &c.name, &perms, &c.hint, &c.created, &c.expires, &c.rotated, &c.used, &c.lastIP, &c.revok, &c.reason); err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(perms), &c.perms); err != nil {
		return c, apiv1.Wrap(apiv1.CodeInternal, err, "decode credential permissions")
	}
	return c, nil
}

func grantSet(perms []string) map[Permission]bool {
	m := make(map[Permission]bool, len(perms))
	for _, p := range perms {
		if grantable[Permission(p)] {
			m[Permission(p)] = true
		}
	}
	return m
}

func optTime(n int64) *time.Time {
	if n == 0 {
		return nil
	}
	t := store.FromNanos(n)
	return &t
}

// doc renders c for owner u at now.
func (c credentialRow) doc(u apiv1.User, now time.Time) apiv1.APICredential {
	d := apiv1.APICredential{
		Schema: apiv1.SchemaAPICredential, ID: c.id, UserID: c.userID, Name: c.name,
		Permissions: slices.Clone(c.perms), EffectivePermissions: []string{}, Hint: c.hint,
		State: apiv1.APICredentialActive, CreatedAt: store.FromNanos(c.created), ExpiresAt: store.FromNanos(c.expires),
		RotatedAt: optTime(c.rotated), LastUsedAt: optTime(c.used), LastUsedIP: c.lastIP,
		RevokedAt: optTime(c.revok), RevokeReason: c.reason,
	}
	if d.Permissions == nil {
		d.Permissions = []string{}
	}
	switch {
	case c.revok != 0:
		d.State = apiv1.APICredentialRevoked
	case !now.Before(d.ExpiresAt):
		d.State = apiv1.APICredentialExpired
	default:
		d.EffectivePermissions = credentialEffective(u, grantSet(c.perms))
	}
	return d
}

// AuthenticateCredential resolves a bearer API credential. Unknown,
// revoked or expired credentials and disabled or removed owners are all
// unauthenticated. The returned Principal carries the owner's current
// account; Require and the scope checks bound it by the credential's grants.
func (s *Service) AuthenticateCredential(ctx context.Context, token string, c ClientInfo) (*Principal, error) {
	if !strings.HasPrefix(token, apiv1.APICredentialTokenPrefix) || len(token) > 128 {
		return nil, errBadCredential
	}
	st, err := s.Store()
	if err != nil {
		return nil, err
	}
	var (
		row  credentialRow
		user apiv1.User
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		var err error
		row, err = scanCredential(r.QueryRow(`SELECT `+credentialCols+` FROM auth_api_credentials WHERE token_hash = ?`, tokenHash(token)))
		if errors.Is(err, sql.ErrNoRows) {
			return errBadCredential
		}
		if err != nil {
			return store.DBError(ctx, err, "read API credential")
		}
		user, _, err = loadUser(r, row.userID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return errBadCredential
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	now := s.now()
	if row.revok != 0 || !now.Before(store.FromNanos(row.expires)) || user.Status != apiv1.UserActive {
		return nil, errBadCredential
	}
	if now.Sub(store.FromNanos(row.used)) >= lastSeenEvery || row.lastIP != truncate(c.IP, 64) {
		err := st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE auth_api_credentials SET last_used_at = ?, last_used_ip = ? WHERE id = ? AND revoked_at = 0`,
				store.Nanos(now), truncate(c.IP, 64), row.id)
			return err
		})
		if err != nil {
			s.log.Warn("could not record API credential use", "credential_id", row.id, "err", err)
		}
	}
	grants := grantSet(row.perms)
	sess := apiv1.Session{
		Schema: apiv1.SchemaSession, User: user, CreatedAt: store.FromNanos(row.created),
		ExpiresAt: store.FromNanos(row.expires), IdleExpiresAt: store.FromNanos(row.expires),
		Permissions: credentialEffective(user, grants),
	}
	return &Principal{User: user, Session: sess, cred: &credential{id: row.id, grants: grants, row: row, kind: viaAPICredential}}, nil
}

// reauth checks p's password and, when MFA is on, consumes its second
// factor inside tx. It returns the factor used ("password", "totp",
// "recovery").
func (s *Service) reauth(tx *store.Tx, p *Principal, code string, c ClientInfo) (string, error) {
	on, err := mfaEnabled(&tx.ReadTx, p.User.ID)
	if err != nil || !on {
		return "password", err
	}
	if strings.TrimSpace(code) == "" {
		return "", apiv1.NewError(apiv1.CodePermissionDenied, "enter the code from your authenticator app or a recovery code").
			WithField("code").WithDetail("mfa_required", "true")
	}
	return s.secondFactor(tx, p, code, c)
}

func expiryDays(d int) time.Duration {
	if d == 0 {
		d = apiv1.DefaultAPICredentialDays
	}
	return time.Duration(d) * 24 * time.Hour
}

// grantsFor resolves a request's permission list against u: empty means
// the read-only defaults u holds; otherwise each must be grantable and held
// by u now.
func grantsFor(u apiv1.User, req []string) ([]string, error) {
	if len(req) == 0 {
		var out []string
		for _, p := range readOnlyGrants {
			if Allowed(u, p) {
				out = append(out, string(p))
			}
		}
		if len(out) == 0 {
			return nil, apiv1.NewError(apiv1.CodePermissionDenied, "your account holds no permission a credential could carry")
		}
		return out, nil
	}
	want := map[Permission]bool{}
	for _, p := range req {
		perm := Permission(p)
		if !grantable[perm] {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "permission %q cannot be granted to an API credential", p).
				WithField("permissions").WithDetail("permission", p)
		}
		if !Allowed(u, perm) {
			return nil, apiv1.Errorf(apiv1.CodePermissionDenied, "you do not hold %s, so a credential cannot either", p).
				WithField("permissions").WithDetail("permission", p)
		}
		want[perm] = true
	}
	var out []string
	for _, p := range AllPermissions {
		if want[p] {
			out = append(out, string(p))
		}
	}
	return out, nil
}

// browserOnly refuses credential management from an API credential.
func browserOnly(p *Principal) error {
	if p.cred != nil {
		return errBrowserOnly
	}
	return nil
}

// CreateAPICredential issues a credential for the signed-in caller after
// re-authentication and returns its secret (the only time it is shown).
func (s *Service) CreateAPICredential(ctx context.Context, p *Principal, req apiv1.APICredentialRequest, c ClientInfo) (apiv1.APICredentialSecret, error) {
	if err := browserOnly(p); err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	if err := req.Validate(); err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	perms, err := grantsFor(p.User, req.Permissions)
	if err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	if err := s.checkPassword(ctx, p, req.Password, c); err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	tok, err := newCredentialToken()
	if err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	var out apiv1.APICredentialSecret
	err = st.Update(ctx, func(tx *store.Tx) error {
		factor, err := s.reauth(tx, p, req.Code, c)
		if err != nil {
			return err
		}
		u, _, err := loadUser(&tx.ReadTx, p.User.ID)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM auth_api_credentials WHERE user_id = ? AND revoked_at = 0 AND expires_at > ?`,
			u.ID, store.Nanos(tx.Now())).Scan(&n); err != nil {
			return store.DBError(ctx, err, "count API credentials")
		}
		if n >= apiv1.MaxAPICredentials {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "you already have %d active API credentials; revoke one first", n)
		}
		now := tx.Now()
		row := credentialRow{
			id: apiv1.NewID(apiv1.PrefixAPICredential), userID: u.ID, name: strings.TrimSpace(req.Name), perms: perms,
			hint: tokenHint(tok), created: store.Nanos(now), expires: store.Nanos(now.Add(expiryDays(req.ExpiresInDays))),
		}
		if _, err := tx.Exec(`INSERT INTO auth_api_credentials (id, token_hash, user_id, name, permissions, hint, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, row.id, tokenHash(tok), row.userID, row.name, string(mustJSON(perms)), row.hint,
			row.created, row.expires); err != nil {
			return err
		}
		if _, err := tx.Append(event("api_credential.created", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceAPICredential, ID: row.id},
			c.data(map[string]any{"user_id": u.ID, "name": row.name, "permissions": perms,
				"expires_at": store.FromNanos(row.expires), "factor": factor}))); err != nil {
			return err
		}
		out = apiv1.APICredentialSecret{Schema: apiv1.SchemaAPICredentialSecret, Credential: row.doc(u, now), Token: tok}
		return nil
	})
	return out, err
}

// RotateAPICredential replaces one of the caller's credential secrets after
// re-authentication. The old secret stops working at once; ID, name and
// grants stay and the expiry restarts. Revoked credentials cannot be
// rotated; expired ones can.
func (s *Service) RotateAPICredential(ctx context.Context, p *Principal, id string, req apiv1.APICredentialRotate, c ClientInfo) (apiv1.APICredentialSecret, error) {
	if err := browserOnly(p); err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	if err := req.Validate(); err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	if err := s.checkPassword(ctx, p, req.Password, c); err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	tok, err := newCredentialToken()
	if err != nil {
		return apiv1.APICredentialSecret{}, err
	}
	var out apiv1.APICredentialSecret
	err = st.Update(ctx, func(tx *store.Tx) error {
		factor, err := s.reauth(tx, p, req.Code, c)
		if err != nil {
			return err
		}
		row, err := scanCredential(tx.QueryRow(`SELECT `+credentialCols+` FROM auth_api_credentials WHERE id = ? AND user_id = ?`, id, p.User.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return apiv1.Errorf(apiv1.CodeNotFound, "API credential %s not found", id)
		}
		if err != nil {
			return store.DBError(ctx, err, "read API credential")
		}
		if row.revok != 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "API credential %s is revoked; create a new one", id)
		}
		u, _, err := loadUser(&tx.ReadTx, p.User.ID)
		if err != nil {
			return err
		}
		now := tx.Now()
		row.hint, row.rotated, row.expires = tokenHint(tok), store.Nanos(now), store.Nanos(now.Add(expiryDays(req.ExpiresInDays)))
		if _, err := tx.Exec(`UPDATE auth_api_credentials SET token_hash = ?, hint = ?, rotated_at = ?, expires_at = ? WHERE id = ? AND revoked_at = 0`,
			tokenHash(tok), row.hint, row.rotated, row.expires, id); err != nil {
			return err
		}
		if _, err := tx.Append(event("api_credential.rotated", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceAPICredential, ID: id},
			c.data(map[string]any{"user_id": u.ID, "name": row.name, "expires_at": store.FromNanos(row.expires), "factor": factor}))); err != nil {
			return err
		}
		out = apiv1.APICredentialSecret{Schema: apiv1.SchemaAPICredentialSecret, Credential: row.doc(u, now), Token: tok}
		return nil
	})
	return out, err
}

// ListAPICredentials returns userID's credentials, newest first, including
// expired and revoked ones still within retention.
func (s *Service) ListAPICredentials(ctx context.Context, userID string) ([]apiv1.APICredential, error) {
	st, err := s.Store()
	if err != nil {
		return nil, err
	}
	out := []apiv1.APICredential{}
	now := s.now()
	err = st.View(ctx, func(r *store.ReadTx) error {
		u, _, err := loadUser(r, userID)
		if err != nil {
			return err
		}
		rows, err := r.Query(`SELECT `+credentialCols+` FROM auth_api_credentials WHERE user_id = ? ORDER BY created_at DESC LIMIT 500`, userID)
		if err != nil {
			return store.DBError(ctx, err, "list API credentials")
		}
		defer rows.Close()
		for rows.Next() {
			row, err := scanCredential(rows)
			if err != nil {
				return store.DBError(ctx, err, "list API credentials")
			}
			out = append(out, row.doc(u, now))
		}
		return store.DBError(ctx, rows.Err(), "list API credentials")
	})
	return out, err
}

// RevokeAPICredential revokes one of userID's credentials. Revoking twice
// is harmless.
func (s *Service) RevokeAPICredential(ctx context.Context, actor apiv1.Actor, userID, id, reason string, c ClientInfo) error {
	st, err := s.Store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		var revok int64
		err := tx.QueryRow(`SELECT revoked_at FROM auth_api_credentials WHERE id = ? AND user_id = ?`, id, userID).Scan(&revok)
		if errors.Is(err, sql.ErrNoRows) {
			return apiv1.Errorf(apiv1.CodeNotFound, "API credential %s not found", id)
		}
		if err != nil || revok != 0 {
			return store.DBError(ctx, err, "read API credential")
		}
		return revokeCredential(tx, id, userID, reason, actor, c)
	})
}

func revokeCredential(tx *store.Tx, id, userID, reason string, actor apiv1.Actor, c ClientInfo) error {
	n, err := tx.Exec(`UPDATE auth_api_credentials SET revoked_at = ?, revoke_reason = ? WHERE id = ? AND revoked_at = 0`,
		store.Nanos(tx.Now()), reason, id)
	if err != nil || n == 0 {
		return err
	}
	_, err = tx.Append(event("api_credential.revoked", actor, apiv1.Subject{Kind: apiv1.ResourceAPICredential, ID: id},
		c.data(map[string]any{"user_id": userID, "reason": reason})))
	return err
}

// revokeUserCredentials revokes userID's unrevoked credentials (owner
// disabled or removed), auditing each. Expired ones are revoked too, since
// an expired credential can otherwise be revived by rotation.
func revokeUserCredentials(tx *store.Tx, userID, reason string, actor apiv1.Actor, c ClientInfo) (int, error) {
	rows, err := tx.Query(`SELECT id FROM auth_api_credentials WHERE user_id = ? AND revoked_at = 0`, userID)
	if err != nil {
		return 0, store.DBError(tx.Context(), err, "list API credentials")
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, store.DBError(tx.Context(), err, "list API credentials")
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, store.DBError(tx.Context(), err, "list API credentials")
	}
	for _, id := range ids {
		if err := revokeCredential(tx, id, userID, reason, actor, c); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// pruneCredentials deletes credential rows that ended long ago.
func pruneCredentials(tx *store.Tx, cutoff int64) error {
	_, err := tx.Exec(`DELETE FROM auth_api_credentials WHERE expires_at < ? OR (revoked_at != 0 AND revoked_at < ?)`, cutoff, cutoff)
	return err
}
