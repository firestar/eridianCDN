package v1

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Node enrollment (card 07). An operator creates a single-use, expiring
// Invitation; the agent presents its token together with its own key over
// the controller's mutual-TLS node listener (EnrollRequest) and gets back an
// Enrollment in membership "pending". The operator confirms the node's key
// fingerprint (NodeApproval); only then does the agent receive a cluster
// certificate. Delivery stays "held" after approval.

// Invitation limits.
const (
	DefaultInvitationTTL = time.Hour
	MinInvitationTTL     = 5 * time.Minute
	MaxInvitationTTL     = 7 * 24 * time.Hour
)

// InvitationState is derived from an invitation's timestamps.
type InvitationState string

const (
	InvitationActive  InvitationState = "active"  // may be used once before expires_at
	InvitationUsed    InvitationState = "used"    // consumed by node_id
	InvitationExpired InvitationState = "expired" // never used, past expires_at
	InvitationRevoked InvitationState = "revoked" // withdrawn by an operator
)

// Invitation is a single-use enrollment invitation (inv_...). Token is set
// only in the response that creates it; the controller stores only a hash.
type Invitation struct {
	Schema    string          `json:"schema"`
	ID        string          `json:"id"`
	Label     string          `json:"label,omitempty"`
	State     InvitationState `json:"state"`
	CreatedBy string          `json:"created_by"` // usr_...
	CreatedAt time.Time       `json:"created_at"`
	ExpiresAt time.Time       `json:"expires_at"`
	UsedAt    *time.Time      `json:"used_at,omitempty"`
	NodeID    string          `json:"node_id,omitempty"` // node that used it
	RevokedAt *time.Time      `json:"revoked_at,omitempty"`
	// Token is the secret to pass to `meridian enroll --token`. It embeds
	// the cluster CA fingerprint so the agent can authenticate the
	// controller on first contact. Shown once.
	Token string `json:"token,omitempty"`
}

// Validate checks Invitation invariants.
func (i *Invitation) Validate() error {
	if err := CheckSchema(i.Schema, SchemaInvitation); err != nil {
		return err
	}
	if err := ValidateID(i.ID, PrefixInvite); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateLabel(i.Label); err != nil {
		return err
	}
	switch i.State {
	case InvitationActive, InvitationUsed, InvitationExpired, InvitationRevoked:
	default:
		return Errorf(CodeInvalidArgument, "unknown invitation state %q", i.State).WithField("state")
	}
	if err := ValidateID(i.CreatedBy, PrefixUser); err != nil {
		return err.(*Error).WithField("created_by")
	}
	if i.CreatedAt.IsZero() || !i.ExpiresAt.After(i.CreatedAt) {
		return NewError(CodeInvalidArgument, "expires_at must follow created_at").WithField("expires_at")
	}
	if (i.State == InvitationUsed) != (i.UsedAt != nil) {
		return NewError(CodeInvalidArgument, "used_at is set exactly when state is used").WithField("used_at")
	}
	if i.NodeID != "" {
		if err := ValidateID(i.NodeID, PrefixNode); err != nil {
			return err.(*Error).WithField("node_id")
		}
	}
	return nil
}

func validateLabel(l string) error {
	if len(l) > 128 || !utf8.ValidString(l) || strings.ContainsAny(l, "\r\n\t\x00") {
		return NewError(CodeInvalidArgument, "label must be at most 128 characters on one line").WithField("label")
	}
	return nil
}

// InvitationRequest is the body of POST /api/v1/invitations.
type InvitationRequest struct {
	Schema string `json:"schema"`
	Label  string `json:"label,omitempty"`
	// ExpiresIn is the lifetime in seconds (default 3600, 300 – 604800).
	ExpiresIn int64 `json:"expires_in,omitempty"`
}

// TTL returns the requested lifetime with the default applied.
func (r *InvitationRequest) TTL() time.Duration {
	if r.ExpiresIn == 0 {
		return DefaultInvitationTTL
	}
	return time.Duration(r.ExpiresIn) * time.Second
}

// Validate checks InvitationRequest invariants.
func (r *InvitationRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaInvitationRequest); err != nil {
		return err
	}
	if err := validateLabel(r.Label); err != nil {
		return err
	}
	if r.ExpiresIn < 0 || r.ExpiresIn > int64(MaxInvitationTTL/time.Second) || (r.ExpiresIn != 0 && r.TTL() < MinInvitationTTL) {
		return Errorf(CodeInvalidArgument, "expires_in must be between %d and %d seconds",
			int64(MinInvitationTTL/time.Second), int64(MaxInvitationTTL/time.Second)).WithField("expires_in")
	}
	return nil
}

// EnrollRequest is what an agent sends to POST /node/v1/enroll. The node's
// identity is the public key of the TLS client certificate it presents on
// that connection; the TLS handshake proves it holds the private key.
type EnrollRequest struct {
	Schema   string   `json:"schema"`
	Token    string   `json:"token"`
	Hostname string   `json:"hostname"`
	Name     string   `json:"name,omitempty"` // defaults to hostname
	Platform Platform `json:"platform"`
	Roles    []Role   `json:"roles"`
	Version  string   `json:"version"`
}

// Validate checks EnrollRequest invariants.
func (r *EnrollRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaEnrollRequest); err != nil {
		return err
	}
	if r.Token == "" || len(r.Token) > 512 {
		return NewError(CodeInvalidArgument, "token required").WithField("token")
	}
	if len(r.Hostname) > 253 || !hostnameRe.MatchString(r.Hostname) {
		return Errorf(CodeInvalidArgument, "invalid hostname %q", r.Hostname).WithField("hostname")
	}
	if len(r.Name) > 128 || !utf8.ValidString(r.Name) || strings.ContainsAny(r.Name, "\r\n\t\x00") {
		return NewError(CodeInvalidArgument, "name must be at most 128 characters on one line").WithField("name")
	}
	if !r.Platform.Supported() {
		return Errorf(CodeInvalidArgument, "unsupported platform %s/%s", r.Platform.OS, r.Platform.Arch).WithField("platform")
	}
	if len(r.Roles) == 0 {
		return NewError(CodeInvalidArgument, "at least one role required").WithField("roles")
	}
	seen := map[Role]bool{}
	for i, role := range r.Roles {
		if !role.Valid() || seen[role] || role == RoleController {
			return Errorf(CodeInvalidArgument, "invalid or duplicate node role %q", role).WithField(fmt.Sprintf("roles[%d]", i))
		}
		seen[role] = true
	}
	if r.Version == "" || len(r.Version) > 64 {
		return NewError(CodeInvalidArgument, "version required (at most 64 characters)").WithField("version")
	}
	return nil
}

// Enrollment is the node-facing view of its own enrollment, returned by the
// node listener (enroll, status, certificate rotation).
type Enrollment struct {
	Schema      string          `json:"schema"`
	NodeID      string          `json:"node_id"`
	Fingerprint string          `json:"fingerprint"` // current key, "sha256:<hex>"
	Membership  MembershipState `json:"membership"`
	Delivery    DeliveryState   `json:"delivery"`
	CA          string          `json:"ca"` // cluster CA certificate, PEM
	// Certificate is a newly issued client certificate (PEM) for the
	// node's current key. Present only when one was issued by this call.
	Certificate string     `json:"certificate,omitempty"`
	NotAfter    *time.Time `json:"not_after,omitempty"`   // of Certificate
	RenewAfter  *time.Time `json:"renew_after,omitempty"` // rotate from this time on
}

// Validate checks Enrollment invariants.
func (e *Enrollment) Validate() error {
	if err := CheckSchema(e.Schema, SchemaEnrollment); err != nil {
		return err
	}
	if err := ValidateID(e.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if !fingerprintRe.MatchString(e.Fingerprint) {
		return NewError(CodeInvalidArgument, "fingerprint must be sha256:<64 lowercase hex>").WithField("fingerprint")
	}
	switch e.Membership {
	case MembershipPending, MembershipApproved, MembershipRevoked, MembershipDecommissioned:
	default:
		return Errorf(CodeInvalidArgument, "unknown membership %q", e.Membership).WithField("membership")
	}
	switch e.Delivery {
	case DeliveryHeld, DeliveryActive, DeliveryDraining:
	default:
		return Errorf(CodeInvalidArgument, "unknown delivery %q", e.Delivery).WithField("delivery")
	}
	if e.Certificate != "" && e.Membership != MembershipApproved {
		return NewError(CodeInvalidArgument, "certificates are issued only to approved nodes").WithField("certificate")
	}
	if e.Certificate != "" && e.NotAfter == nil {
		return NewError(CodeInvalidArgument, "not_after required with certificate").WithField("not_after")
	}
	return nil
}

// CertRequest asks for a certificate for a new (or the same) key; sent by
// an approved node over mutual TLS to POST /node/v1/certificate.
type CertRequest struct {
	Schema string `json:"schema"`
	CSR    string `json:"csr"` // PKCS#10, PEM
}

// Validate checks CertRequest invariants.
func (r *CertRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCertRequest); err != nil {
		return err
	}
	if !strings.Contains(r.CSR, "-----BEGIN CERTIFICATE REQUEST-----") || len(r.CSR) > 16<<10 {
		return NewError(CodeInvalidArgument, "csr must be a PEM certificate request").WithField("csr")
	}
	return nil
}

// NodeApproval is the body of POST /api/v1/nodes/{id}/approve. The operator
// must repeat the fingerprint the node printed when it enrolled; approval is
// refused if it differs (identity confirmation).
type NodeApproval struct {
	Schema      string `json:"schema"`
	Fingerprint string `json:"fingerprint"`
}

// Validate checks NodeApproval invariants.
func (a *NodeApproval) Validate() error {
	if err := CheckSchema(a.Schema, SchemaNodeApproval); err != nil {
		return err
	}
	if NormalizeFingerprint(a.Fingerprint) == "" {
		return NewError(CodeInvalidArgument, "fingerprint must be sha256:<64 hex>").WithField("fingerprint")
	}
	return nil
}

// NormalizeFingerprint accepts "sha256:<hex>" or bare hex in any case, with
// optional ':' or space separators, and returns the canonical
// "sha256:<lowercase hex>" form, or "" if it is not a SHA-256 fingerprint.
func NormalizeFingerprint(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "sha256:")
	s = strings.NewReplacer(":", "", " ", "").Replace(s)
	s = "sha256:" + s
	if !fingerprintRe.MatchString(s) {
		return ""
	}
	return s
}
