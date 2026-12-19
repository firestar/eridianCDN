package v1

import (
	"strings"
	"time"
	"unicode/utf8"
)

// API credentials (card MCP1) let scripts and the MCP bridge call the
// controller API without a browser session. A credential belongs to one
// user and carries a set of permission grants; on every request the
// controller intersects those grants with what the owning user may do right
// now (role, active status, customer scope), so a credential never exceeds
// its owner. Credentials are managed only from a signed-in browser session
// (CSRF, re-authentication with password and MFA code); a credential cannot
// manage credentials, sessions, the account or setup.
//
// The secret is shown once, in APICredentialSecret.Token, and travels as
// "Authorization: Bearer <token>". Only its SHA-256 is stored.

// PrefixAPICredential identifies API credentials (apic_...). The ID is a
// handle for listing, rotation and audit, not a secret.
const PrefixAPICredential = "apic"

// APICredentialTokenPrefix starts every API credential secret, so leaked
// tokens are recognisable (secret scanners, event redaction).
const APICredentialTokenPrefix = "erdk1_"

// ResourceAPICredential is the audit subject for API credentials; they are
// not versioned resources.
const ResourceAPICredential ResourceKind = "api_credential"

// API credential lifetime bounds, in days. Every credential expires.
const (
	DefaultAPICredentialDays = 90
	MaxAPICredentialDays     = 365
	// MaxAPICredentials bounds a user's unrevoked, unexpired credentials.
	MaxAPICredentials = 25
)

// APICredentialState is derived from expiry and revocation.
type APICredentialState string

const (
	APICredentialActive  APICredentialState = "active"
	APICredentialExpired APICredentialState = "expired"
	APICredentialRevoked APICredentialState = "revoked"
)

// APICredential describes a credential (GET /api/v1/me/api-credentials).
// It never carries the secret.
type APICredential struct {
	Schema string `json:"schema"`
	ID     string `json:"id"`
	UserID string `json:"user_id"`
	Name   string `json:"name"`
	// Permissions are the stored grants. EffectivePermissions are the ones
	// a request made now would hold: grants ∩ the owner's current
	// permissions (empty when the owner is disabled).
	Permissions          []string           `json:"permissions"`
	EffectivePermissions []string           `json:"effective_permissions"`
	Hint                 string             `json:"hint"` // last 4 characters of the secret
	State                APICredentialState `json:"state"`
	CreatedAt            time.Time          `json:"created_at"`
	ExpiresAt            time.Time          `json:"expires_at"`
	RotatedAt            *time.Time         `json:"rotated_at,omitempty"`
	LastUsedAt           *time.Time         `json:"last_used_at,omitempty"`
	LastUsedIP           string             `json:"last_used_ip,omitempty"`
	RevokedAt            *time.Time         `json:"revoked_at,omitempty"`
	RevokeReason         string             `json:"revoke_reason,omitempty"`
}

// Validate checks APICredential invariants.
func (c *APICredential) Validate() error {
	if err := CheckSchema(c.Schema, SchemaAPICredential); err != nil {
		return err
	}
	if err := ValidateID(c.ID, PrefixAPICredential); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(c.UserID, PrefixUser); err != nil {
		return err.(*Error).WithField("user_id")
	}
	if err := ValidateCredentialName(c.Name); err != nil {
		return err
	}
	switch c.State {
	case APICredentialActive, APICredentialExpired, APICredentialRevoked:
	default:
		return Errorf(CodeInvalidArgument, "unknown credential state %q", c.State).WithField("state")
	}
	if !c.ExpiresAt.After(c.CreatedAt) {
		return NewError(CodeInvalidArgument, "expires_at must be after created_at").WithField("expires_at")
	}
	return nil
}

// APICredentialRequest is the body of POST /api/v1/me/api-credentials.
// Permissions empty means the default read-only grant set. Password and
// Code (TOTP or recovery code, required when MFA is enabled) re-authenticate
// the caller.
type APICredentialRequest struct {
	Schema        string   `json:"schema"`
	Name          string   `json:"name"`
	Permissions   []string `json:"permissions,omitempty"`
	ExpiresInDays int      `json:"expires_in_days,omitempty"` // 0 = DefaultAPICredentialDays
	Password      string   `json:"password"`
	Code          string   `json:"code,omitempty"`
}

// Validate checks APICredentialRequest bounds (not the grants against the
// caller's permissions).
func (r *APICredentialRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaAPICredentialRequest); err != nil {
		return err
	}
	if err := ValidateCredentialName(r.Name); err != nil {
		return err
	}
	if len(r.Permissions) > 64 {
		return NewError(CodeInvalidArgument, "too many permissions").WithField("permissions")
	}
	seen := map[string]bool{}
	for _, p := range r.Permissions {
		if p == "" || len(p) > 64 || seen[p] {
			return Errorf(CodeInvalidArgument, "permission %q is empty, too long or listed twice", p).WithField("permissions")
		}
		seen[p] = true
	}
	if err := validateDays(r.ExpiresInDays); err != nil {
		return err
	}
	return validateReauth(r.Password, r.Code)
}

// APICredentialRotate is the body of POST
// /api/v1/me/api-credentials/{id}/rotate: a new secret replaces the old one
// at once, with a fresh expiry; ID, name and grants stay.
type APICredentialRotate struct {
	Schema        string `json:"schema"`
	ExpiresInDays int    `json:"expires_in_days,omitempty"` // 0 = DefaultAPICredentialDays
	Password      string `json:"password"`
	Code          string `json:"code,omitempty"`
}

// Validate checks APICredentialRotate bounds.
func (r *APICredentialRotate) Validate() error {
	if err := CheckSchema(r.Schema, SchemaAPICredentialRotate); err != nil {
		return err
	}
	if err := validateDays(r.ExpiresInDays); err != nil {
		return err
	}
	return validateReauth(r.Password, r.Code)
}

// APICredentialSecret answers create and rotate: the only time the secret
// is returned.
type APICredentialSecret struct {
	Schema     string        `json:"schema"`
	Credential APICredential `json:"credential"`
	Token      string        `json:"token"`
}

// CredentialIdentity answers GET /api/v1/credential, which only an API
// credential may call (card MCP4): the credential on the request (never its
// secret) and its owner as of this request. Credential.EffectivePermissions
// is what this and every following request may do until the owner's role,
// scope or status changes; User.Scope/CustomerIDs bound customer reach.
type CredentialIdentity struct {
	Schema     string        `json:"schema"`
	Credential APICredential `json:"credential"`
	User       User          `json:"user"`
	ServerTime time.Time     `json:"server_time"`
}

// Validate checks CredentialIdentity invariants.
func (c *CredentialIdentity) Validate() error {
	if err := CheckSchema(c.Schema, SchemaCredentialIdentity); err != nil {
		return err
	}
	if err := c.Credential.Validate(); err != nil {
		return err
	}
	if c.User.ID != c.Credential.UserID {
		return NewError(CodeInvalidArgument, "credential owner does not match user").WithField("user.id")
	}
	return nil
}

// ValidateCredentialName checks a credential label: 1–100 printable
// characters.
func ValidateCredentialName(s string) error {
	if strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > 100 || !utf8.ValidString(s) {
		return NewError(CodeInvalidArgument, "name must be 1-100 characters").WithField("name")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return NewError(CodeInvalidArgument, "name must not contain control characters").WithField("name")
		}
	}
	return nil
}

func validateDays(d int) error {
	if d < 0 || d > MaxAPICredentialDays {
		return Errorf(CodeInvalidArgument, "expires_in_days must be 1-%d", MaxAPICredentialDays).WithField("expires_in_days")
	}
	return nil
}

func validateReauth(password, code string) error {
	if password == "" || len(password) > MaxPasswordLen {
		return NewError(CodeInvalidArgument, "current password required").WithField("password")
	}
	if len(code) > 64 {
		return NewError(CodeInvalidArgument, "code too long").WithField("code")
	}
	return nil
}
