package v1

import (
	"strings"
	"time"
)

// Team access documents (card 20): invitations, member changes, profile,
// password, MFA and session management.

// Invitation lifetime bounds.
const (
	DefaultTeamInviteTTL = 7 * 24 * time.Hour
	MaxTeamInviteTTL     = 30 * 24 * time.Hour
)

// TeamInvitationState is an invitation's lifecycle state.
type TeamInvitationState string

const (
	TeamInvitePending  TeamInvitationState = "pending"
	TeamInviteAccepted TeamInvitationState = "accepted"
	TeamInviteExpired  TeamInvitationState = "expired"
	TeamInviteRevoked  TeamInvitationState = "revoked"
)

// TeamInvitationRequest is the body of POST /api/v1/team/invitations.
type TeamInvitationRequest struct {
	Schema      string    `json:"schema"`
	Email       string    `json:"email"`
	DisplayName string    `json:"display_name,omitempty"` // suggested; the invitee may change it
	Role        UserRole  `json:"role"`
	Scope       UserScope `json:"scope,omitempty"` // empty: infrastructure
	CustomerIDs []string  `json:"customer_ids,omitempty"`
	TTLSeconds  int64     `json:"ttl_seconds,omitempty"` // 0: DefaultTeamInviteTTL
}

// Validate checks TeamInvitationRequest field formats.
func (r *TeamInvitationRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaTeamInvitationRequest); err != nil {
		return err
	}
	if _, err := NormalizeEmail(r.Email); err != nil {
		return err
	}
	if r.DisplayName != "" {
		if err := ValidateDisplayName(r.DisplayName); err != nil {
			return err
		}
	}
	if err := ValidateGrant(r.Role, r.Scope, r.CustomerIDs); err != nil {
		return err
	}
	if r.TTLSeconds < 0 || time.Duration(r.TTLSeconds)*time.Second > MaxTeamInviteTTL ||
		(r.TTLSeconds > 0 && r.TTLSeconds < 300) {
		return NewError(CodeInvalidArgument, "ttl_seconds must be between 300 and 2592000").WithField("ttl_seconds")
	}
	return nil
}

// TeamInvitation is a team member invitation (ID tinv_...). Token is the
// single-use secret, present only in the response that created it; only
// its hash is stored.
type TeamInvitation struct {
	Schema      string              `json:"schema"`
	ID          string              `json:"id"`
	Email       string              `json:"email"`
	DisplayName string              `json:"display_name,omitempty"`
	Role        UserRole            `json:"role"`
	Scope       UserScope           `json:"scope"`
	CustomerIDs []string            `json:"customer_ids,omitempty"`
	State       TeamInvitationState `json:"state"`
	CreatedBy   string              `json:"created_by"`
	CreatedAt   time.Time           `json:"created_at"`
	ExpiresAt   time.Time           `json:"expires_at"`
	AcceptedAt  *time.Time          `json:"accepted_at,omitempty"`
	UserID      string              `json:"user_id,omitempty"` // the account created on acceptance
	RevokedAt   *time.Time          `json:"revoked_at,omitempty"`
	Token       string              `json:"token,omitempty"`
}

// Validate checks TeamInvitation invariants.
func (i *TeamInvitation) Validate() error {
	if err := CheckSchema(i.Schema, SchemaTeamInvitation); err != nil {
		return err
	}
	if err := ValidateID(i.ID, PrefixTeamInvite); err != nil {
		return err.(*Error).WithField("id")
	}
	if _, err := NormalizeEmail(i.Email); err != nil {
		return err
	}
	if err := ValidateGrant(i.Role, i.Scope, i.CustomerIDs); err != nil {
		return err
	}
	switch i.State {
	case TeamInvitePending, TeamInviteAccepted, TeamInviteExpired, TeamInviteRevoked:
	default:
		return Errorf(CodeInvalidArgument, "unknown invitation state %q", i.State).WithField("state")
	}
	if err := ValidateID(i.CreatedBy, PrefixUser); err != nil {
		return err.(*Error).WithField("created_by")
	}
	if !i.ExpiresAt.After(i.CreatedAt) {
		return NewError(CodeInvalidArgument, "expires_at must be after created_at").WithField("expires_at")
	}
	if i.UserID != "" {
		if err := ValidateID(i.UserID, PrefixUser); err != nil {
			return err.(*Error).WithField("user_id")
		}
	}
	return nil
}

// TeamInvitationToken is the body of the public POST
// /api/v1/team/invitations/lookup: it returns the invitation (without
// token) so the accept page can show who is invited and with what access.
type TeamInvitationToken struct {
	Schema string `json:"schema"`
	Token  string `json:"token"`
}

// Validate checks TeamInvitationToken bounds.
func (t *TeamInvitationToken) Validate() error {
	if err := CheckSchema(t.Schema, SchemaTeamInvitationToken); err != nil {
		return err
	}
	if t.Token == "" || len(t.Token) > 256 {
		return NewError(CodeInvalidArgument, "invitation token required").WithField("token")
	}
	return nil
}

// TeamInvitationAccept is the body of the public POST
// /api/v1/team/invitations/accept. It creates the account and signs in.
type TeamInvitationAccept struct {
	Schema      string `json:"schema"`
	Token       string `json:"token"`
	DisplayName string `json:"display_name,omitempty"` // empty: the invitation's, else the email's local part
	Password    string `json:"password"`
}

// Validate checks TeamInvitationAccept field formats.
func (a *TeamInvitationAccept) Validate() error {
	if err := CheckSchema(a.Schema, SchemaTeamInvitationAccept); err != nil {
		return err
	}
	if a.Token == "" || len(a.Token) > 256 {
		return NewError(CodeInvalidArgument, "invitation token required").WithField("token")
	}
	if a.DisplayName != "" {
		if err := ValidateDisplayName(a.DisplayName); err != nil {
			return err
		}
	}
	return ValidatePassword(a.Password)
}

// UserUpdate is the body of PUT /api/v1/users/{id} (If-Match): the
// owner-managed fields of a member. Every field is replaced.
type UserUpdate struct {
	Schema      string     `json:"schema"`
	DisplayName string     `json:"display_name"`
	Role        UserRole   `json:"role"`
	Scope       UserScope  `json:"scope,omitempty"`
	CustomerIDs []string   `json:"customer_ids,omitempty"`
	Status      UserStatus `json:"status"`
}

// Validate checks UserUpdate field formats.
func (u *UserUpdate) Validate() error {
	if err := CheckSchema(u.Schema, SchemaUserUpdate); err != nil {
		return err
	}
	if err := ValidateDisplayName(u.DisplayName); err != nil {
		return err
	}
	if err := ValidateGrant(u.Role, u.Scope, u.CustomerIDs); err != nil {
		return err
	}
	if u.Status != UserActive && u.Status != UserDisabled {
		return Errorf(CodeInvalidArgument, "unknown user status %q", u.Status).WithField("status")
	}
	return nil
}

// ProfileUpdate is the body of PUT /api/v1/me/profile (If-Match). Changing
// the email (the sign-in name) needs CurrentPassword.
type ProfileUpdate struct {
	Schema          string `json:"schema"`
	DisplayName     string `json:"display_name"`
	Email           string `json:"email"`
	CurrentPassword string `json:"current_password,omitempty"`
}

// Validate checks ProfileUpdate field formats.
func (p *ProfileUpdate) Validate() error {
	if err := CheckSchema(p.Schema, SchemaProfileUpdate); err != nil {
		return err
	}
	if err := ValidateDisplayName(p.DisplayName); err != nil {
		return err
	}
	if _, err := NormalizeEmail(p.Email); err != nil {
		return err
	}
	if len(p.CurrentPassword) > MaxPasswordLen {
		return NewError(CodeInvalidArgument, "current_password too long").WithField("current_password")
	}
	return nil
}

// PasswordChange is the body of PUT /api/v1/me/password. Other sessions
// of the user are revoked.
type PasswordChange struct {
	Schema          string `json:"schema"`
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// Validate checks PasswordChange field formats.
func (p *PasswordChange) Validate() error {
	if err := CheckSchema(p.Schema, SchemaPasswordChange); err != nil {
		return err
	}
	if p.CurrentPassword == "" || len(p.CurrentPassword) > MaxPasswordLen {
		return NewError(CodeInvalidArgument, "current_password required").WithField("current_password")
	}
	if err := ValidatePassword(p.NewPassword); err != nil {
		return err.(*Error).WithField("new_password")
	}
	return nil
}

// MFAChallenge proves the caller holds the account: the current password
// and, when MFA is enabled, a TOTP or recovery code. Body of POST
// /api/v1/me/mfa/setup (password only), POST
// /api/v1/me/mfa/disable and POST /api/v1/me/mfa/recovery-codes.
type MFAChallenge struct {
	Schema   string `json:"schema"`
	Password string `json:"password"`
	Code     string `json:"code,omitempty"`
}

// Validate checks MFAChallenge bounds.
func (m *MFAChallenge) Validate() error {
	if err := CheckSchema(m.Schema, SchemaMFAChallenge); err != nil {
		return err
	}
	if m.Password == "" || len(m.Password) > MaxPasswordLen {
		return NewError(CodeInvalidArgument, "password required").WithField("password")
	}
	if len(m.Code) > 64 {
		return NewError(CodeInvalidArgument, "code too long").WithField("code")
	}
	return nil
}

// MFASetup is the pending TOTP secret returned by POST /api/v1/me/mfa/setup.
// MFA is not enforced until POST /api/v1/me/mfa/enable confirms a code.
type MFASetup struct {
	Schema     string `json:"schema"`
	Secret     string `json:"secret"`      // base32, no padding
	OTPAuthURI string `json:"otpauth_uri"` // otpauth://totp/... for QR codes
	Algorithm  string `json:"algorithm"`   // SHA1
	Digits     int    `json:"digits"`      // 6
	Period     int    `json:"period"`      // seconds, 30
}

// MFACode is the body of POST /api/v1/me/mfa/enable.
type MFACode struct {
	Schema string `json:"schema"`
	Code   string `json:"code"`
}

// Validate checks MFACode bounds.
func (m *MFACode) Validate() error {
	if err := CheckSchema(m.Schema, SchemaMFACode); err != nil {
		return err
	}
	if c := strings.TrimSpace(m.Code); c == "" || len(c) > 64 {
		return NewError(CodeInvalidArgument, "code required").WithField("code")
	}
	return nil
}

// RecoveryCodes are single-use MFA recovery codes, shown once (POST
// /api/v1/me/mfa/enable, POST /api/v1/me/mfa/recovery-codes). Only hashes
// are stored; generating a new set invalidates the old one.
type RecoveryCodes struct {
	Schema      string    `json:"schema"`
	Codes       []string  `json:"codes"`
	GeneratedAt time.Time `json:"generated_at"`
}

// MFAStatus is GET /api/v1/me/mfa.
type MFAStatus struct {
	Schema            string     `json:"schema"`
	Enabled           bool       `json:"enabled"`
	Pending           bool       `json:"pending"` // setup started, not confirmed
	EnabledAt         *time.Time `json:"enabled_at,omitempty"`
	RecoveryRemaining int        `json:"recovery_codes_remaining"`
}

// SessionInfo describes one of a user's sessions (GET /api/v1/me/sessions,
// GET /api/v1/users/{id}/sessions). It never carries the secret.
type SessionInfo struct {
	Schema     string    `json:"schema"`
	ID         string    `json:"id"`
	UserID     string    `json:"user_id"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	ClientIP   string    `json:"client_ip,omitempty"`
	UserAgent  string    `json:"user_agent,omitempty"`
	Current    bool      `json:"current,omitempty"` // the caller's own session
}

// SessionRevocation reports how many sessions a revoke call ended.
type SessionRevocation struct {
	Schema  string `json:"schema"`
	Revoked int    `json:"revoked"`
}

// PermissionGrant is one effectively held permission. Scope "all" covers
// every resource; "customers" only CustomerIDs and what they own.
type PermissionGrant struct {
	Permission string    `json:"permission"`
	Scope      UserScope `json:"scope"`
}

// EffectivePermissions is GET /api/v1/users/{id}/permissions and GET
// /api/v1/me/permissions: what the member can do right now, after role,
// scope and status.
type EffectivePermissions struct {
	Schema      string            `json:"schema"`
	UserID      string            `json:"user_id"`
	Role        UserRole          `json:"role"`
	Status      UserStatus        `json:"status"`
	Scope       UserScope         `json:"scope"`
	CustomerIDs []string          `json:"customer_ids,omitempty"`
	Granted     []PermissionGrant `json:"granted"`
	Denied      []string          `json:"denied"`
}
