package v1

import (
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"
)

// UserRole is a console/API user's role. Operators and viewers may be
// limited further by a UserScope; the owner always holds every permission.
type UserRole string

const (
	UserOwner    UserRole = "owner"    // full control, including team and auth settings
	UserOperator UserRole = "operator" // manages infrastructure and delivery
	UserViewer   UserRole = "viewer"   // read-only
)

// Valid reports whether r is a known user role.
func (r UserRole) Valid() bool {
	return r == UserOwner || r == UserOperator || r == UserViewer
}

// UserStatus is whether a user may sign in.
type UserStatus string

const (
	UserActive   UserStatus = "active"
	UserDisabled UserStatus = "disabled" // suspended: sessions rejected, sign-in refused, restorable
)

// UserScope limits what an operator or viewer's role applies to (card 20).
// Infrastructure scope covers the whole cluster and every customer.
// Customers scope covers only the listed customers and the services they
// own; infrastructure (nodes, shares, sites, audit, team) is out of reach.
type UserScope string

const (
	ScopeInfrastructure UserScope = "infrastructure"
	ScopeCustomers      UserScope = "customers"
)

// MaxScopeCustomers bounds a customer scope's list.
const MaxScopeCustomers = 500

// ValidateGrant checks a role/scope/customer combination. An empty scope
// means infrastructure. Owners always have infrastructure scope.
func ValidateGrant(role UserRole, scope UserScope, customerIDs []string) error {
	if !role.Valid() {
		return Errorf(CodeInvalidArgument, "unknown user role %q", role).WithField("role")
	}
	switch scope {
	case "", ScopeInfrastructure:
		if len(customerIDs) > 0 {
			return NewError(CodeInvalidArgument, "customer_ids apply only to the customers scope").WithField("customer_ids")
		}
	case ScopeCustomers:
		if role == UserOwner {
			return NewError(CodeInvalidArgument, "owners always have infrastructure scope").WithField("scope")
		}
		if len(customerIDs) == 0 || len(customerIDs) > MaxScopeCustomers {
			return Errorf(CodeInvalidArgument, "customers scope needs 1-%d customer IDs", MaxScopeCustomers).WithField("customer_ids")
		}
		seen := make(map[string]bool, len(customerIDs))
		for _, id := range customerIDs {
			if err := ValidateID(id, PrefixCustomer); err != nil {
				return err.(*Error).WithField("customer_ids")
			}
			if seen[id] {
				return Errorf(CodeInvalidArgument, "customer %s listed twice", id).WithField("customer_ids")
			}
			seen[id] = true
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown scope %q", scope).WithField("scope")
	}
	return nil
}

// User is a console/API account (resource kind "user", ID usr_...). It never
// carries credentials; password hashes and MFA secrets live in separate
// tables.
type User struct {
	Schema      string     `json:"schema"`
	ID          string     `json:"id"`
	Email       string     `json:"email"` // normalized (lowercase), also the sign-in name
	DisplayName string     `json:"display_name"`
	Role        UserRole   `json:"role"`
	Status      UserStatus `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	// Scope and CustomerIDs (card 20); empty scope (older documents) means
	// infrastructure.
	Scope       UserScope `json:"scope,omitempty"`
	CustomerIDs []string  `json:"customer_ids,omitempty"`
	// MFAEnabled: sign-in also needs a TOTP or recovery code (card 20).
	MFAEnabled bool `json:"mfa_enabled,omitempty"`
	// LastActive is the last authenticated request of the user (v25
	// console), recorded at most once a minute; nil: none recorded.
	LastActive *time.Time `json:"last_active,omitempty"`
}

// EffectiveScope is u's scope with the legacy empty value resolved.
func (u *User) EffectiveScope() UserScope {
	if u.Scope == "" || u.Role == UserOwner {
		return ScopeInfrastructure
	}
	return u.Scope
}

// Validate checks User invariants.
func (u *User) Validate() error {
	if err := CheckSchema(u.Schema, SchemaUser); err != nil {
		return err
	}
	if err := ValidateID(u.ID, PrefixUser); err != nil {
		return err.(*Error).WithField("id")
	}
	if _, err := NormalizeEmail(u.Email); err != nil {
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

// NormalizeEmail validates a sign-in email address and returns its canonical
// lowercase form.
func NormalizeEmail(s string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(s))
	bad := NewError(CodeInvalidArgument, "a valid email address is required").WithField("email")
	if e == "" || len(e) > 254 {
		return "", bad
	}
	a, err := mail.ParseAddress(e)
	if err != nil || a.Address != e || a.Name != "" {
		return "", bad
	}
	return e, nil
}

// ValidateDisplayName checks a user's display name: 1–100 printable
// characters.
func ValidateDisplayName(s string) error {
	n := utf8.RuneCountInString(s)
	if strings.TrimSpace(s) == "" || n > 100 || !utf8.ValidString(s) {
		return NewError(CodeInvalidArgument, "display name must be 1-100 characters").WithField("display_name")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return NewError(CodeInvalidArgument, "display name must not contain control characters").WithField("display_name")
		}
	}
	return nil
}

// Password length bounds (bytes for the maximum, characters for the
// minimum). The maximum bounds hashing cost.
const (
	MinPasswordLen = 12
	MaxPasswordLen = 1024
)

// ValidatePassword checks a new password against the length policy.
func ValidatePassword(p string) error {
	if utf8.RuneCountInString(p) < MinPasswordLen {
		return Errorf(CodeInvalidArgument, "password must be at least %d characters", MinPasswordLen).WithField("password")
	}
	if len(p) > MaxPasswordLen {
		return Errorf(CodeInvalidArgument, "password must be at most %d bytes", MaxPasswordLen).WithField("password")
	}
	return nil
}

// SetupStatus is returned by GET /api/v1/setup (no session needed). Until
// the owner exists the console shows first-boot setup.
type SetupStatus struct {
	Schema       string `json:"schema"`
	Bootstrapped bool   `json:"bootstrapped"` // the owner account exists; setup is closed for good
}

// OwnerSetup is the body of POST /api/v1/setup/owner. BootstrapToken is the
// single-use secret the controller writes to
// <data_dir>/controller/bootstrap-token on first start.
type OwnerSetup struct {
	Schema         string `json:"schema"`
	BootstrapToken string `json:"bootstrap_token"`
	Email          string `json:"email"`
	DisplayName    string `json:"display_name"`
	Password       string `json:"password"`
}

// Validate checks OwnerSetup field formats (not the token's validity).
func (o *OwnerSetup) Validate() error {
	if err := CheckSchema(o.Schema, SchemaOwnerSetup); err != nil {
		return err
	}
	if o.BootstrapToken == "" || len(o.BootstrapToken) > 256 {
		return NewError(CodeInvalidArgument, "bootstrap token required").WithField("bootstrap_token")
	}
	if _, err := NormalizeEmail(o.Email); err != nil {
		return err
	}
	if err := ValidateDisplayName(o.DisplayName); err != nil {
		return err
	}
	return ValidatePassword(o.Password)
}

// Login is the body of POST /api/v1/session. MFACode (TOTP or recovery
// code) is required for users with MFA enabled; without it a correct
// password answers unauthenticated with detail mfa_required=true.
type Login struct {
	Schema   string `json:"schema"`
	Email    string `json:"email"`
	Password string `json:"password"`
	MFACode  string `json:"mfa_code,omitempty"`
}

// Validate checks Login field presence and bounds.
func (l *Login) Validate() error {
	if err := CheckSchema(l.Schema, SchemaLogin); err != nil {
		return err
	}
	if l.Email == "" || len(l.Email) > 254 {
		return NewError(CodeInvalidArgument, "email required").WithField("email")
	}
	if l.Password == "" || len(l.Password) > MaxPasswordLen {
		return NewError(CodeInvalidArgument, "password required").WithField("password")
	}
	if len(l.MFACode) > 64 {
		return NewError(CodeInvalidArgument, "mfa_code too long").WithField("mfa_code")
	}
	return nil
}

// Session describes the caller's signed-in session (GET/POST
// /api/v1/session, POST /api/v1/setup/owner). The session secret itself
// travels only in an HttpOnly cookie. CSRFToken must be echoed in the
// X-CSRF-Token header on every state-changing request.
type Session struct {
	Schema        string    `json:"schema"`
	ID            string    `json:"id"` // ses_..., audit and revocation handle, not a credential
	User          User      `json:"user"`
	CSRFToken     string    `json:"csrf_token"`
	CreatedAt     time.Time `json:"created_at"`
	ExpiresAt     time.Time `json:"expires_at"`      // absolute limit
	IdleExpiresAt time.Time `json:"idle_expires_at"` // extended by activity, never past ExpiresAt
	// Permissions the user effectively holds (card 20), for the console to
	// hide controls. The API enforces them regardless; see
	// EffectivePermissions for scopes.
	Permissions []string `json:"permissions,omitempty"`
}

// Validate checks Session invariants.
func (s *Session) Validate() error {
	if err := CheckSchema(s.Schema, SchemaSession); err != nil {
		return err
	}
	if err := ValidateID(s.ID, PrefixSession); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := s.User.Validate(); err != nil {
		return err.(*Error).WithField("user." + err.(*Error).Field)
	}
	if s.CSRFToken == "" {
		return NewError(CodeInvalidArgument, "csrf_token required").WithField("csrf_token")
	}
	if s.ExpiresAt.Before(s.IdleExpiresAt) {
		return NewError(CodeInvalidArgument, "idle_expires_at must not be after expires_at").WithField("idle_expires_at")
	}
	return nil
}

// CSRFHeader carries Session.CSRFToken on state-changing requests.
const CSRFHeader = "X-CSRF-Token"

// ConsoleOriginHeader carries the console's own origin (location.origin)
// on every API call the browser console makes (card PD4). With Origin it
// tells the controller which console address a request comes from, so
// the session cookie mode (Secure __Host- for https, plain for http) is
// chosen per request: LAN http and public https consoles both work.
const ConsoleOriginHeader = "X-Eridian-Origin"
