package v1

import (
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Eridian-initiated enrollment (card 22). Direction is relative to
// Eridian: instead of an operator running `eridian enroll` on the host,
// the controller connects out to an explicitly configured target — a
// preinstalled agent (transport "agent"), or a host it installs a signed
// agent package on over SSH or WinRM — and verifies the host's identity
// against a pinned key. The resulting node is pending with delivery held;
// an operator still approves it with the fingerprint (POST
// /api/v1/nodes/{id}/approve).
//
// Card PD4: the controller is private and only dials out, so nothing calls
// back. SSH and WinRM installs configure the node's control listener
// (control_listener, pinned to the cluster CA) instead of a controller URL,
// and no invitation travels to the host: the controller opens a
// connection to that listener (a reach enrollment, card PD1, pinned to the
// node key the host printed) and the node enrolls over it. Agent targets
// on the LAN still get the invitation pushed to their accept_enrollment
// listener; agent targets elsewhere (network "remote") are dialed on their
// control listener the same way. The node's reach record becomes
// controller_dials with the address dialed (LAN or public by network).
//
// Targets and credentials live only in the controller configuration: the API
// can start enrollments against configured targets by name, never against an
// arbitrary address, and credentials are referenced by name (the secret
// stays in a file on the controller and never enters the database, events or
// API).

// RemoteNetwork says where a target is relative to the controller.
type RemoteNetwork string

const (
	// RemoteLAN: on the controller's network (default).
	RemoteLAN RemoteNetwork = "lan"
	// RemoteElsewhere: anywhere else (a cloud, another site). The
	// controller dials it; it never dials the controller.
	RemoteElsewhere RemoteNetwork = "remote"
)

// Valid reports whether n is a known network ("" means lan).
func (n RemoteNetwork) Valid() bool { return n == "" || n == RemoteLAN || n == RemoteElsewhere }

// DefaultControlPort is the node control listener port remote installs
// configure when the target names none (card PD4).
const DefaultControlPort = 7405

// RemoteTransport is how the controller reaches a target.
type RemoteTransport string

const (
	// RemoteAgent connects to a preinstalled agent's enrollment listener
	// (config accept_enrollment) over mutual TLS.
	RemoteAgent RemoteTransport = "agent"
	// RemoteSSH installs a signed Linux package over SSH.
	RemoteSSH RemoteTransport = "ssh"
	// RemoteWinRM installs a signed Windows MSI over WinRM (HTTPS).
	RemoteWinRM RemoteTransport = "winrm"
)

// Valid reports whether t is a known transport.
func (t RemoteTransport) Valid() bool {
	return t == RemoteAgent || t == RemoteSSH || t == RemoteWinRM
}

// RemoteState is the progress of a remote enrollment.
type RemoteState string

const (
	RemoteQueued     RemoteState = "queued"     // waiting for a worker (also between retries)
	RemoteConnecting RemoteState = "connecting" // dialing and verifying host identity
	RemoteInstalling RemoteState = "installing" // uploading and installing the package
	RemoteEnrolling  RemoteState = "enrolling"  // the agent enrolls (over the controller's connection, or pushed on the LAN)
	// RemoteAwaitingApproval: the agent enrolled; node_id and fingerprint
	// are set and the node is pending until an operator approves it.
	RemoteAwaitingApproval RemoteState = "awaiting_approval"
	RemoteApproved         RemoteState = "approved" // derived: the node was approved
	RemoteRejected         RemoteState = "rejected" // derived: the node was revoked before approval
	RemoteFailed           RemoteState = "failed"   // out of attempts or a permanent error
	RemoteCanceled         RemoteState = "canceled" // canceled by an operator
)

// Terminal reports whether the enrollment no longer runs (retry may restart
// failed and canceled ones).
func (s RemoteState) Terminal() bool {
	switch s {
	case RemoteAwaitingApproval, RemoteApproved, RemoteRejected, RemoteFailed, RemoteCanceled:
		return true
	}
	return false
}

func (s RemoteState) valid() bool {
	switch s {
	case RemoteQueued, RemoteConnecting, RemoteInstalling, RemoteEnrolling,
		RemoteAwaitingApproval, RemoteApproved, RemoteRejected, RemoteFailed, RemoteCanceled:
		return true
	}
	return false
}

// Remote enrollment limits.
const (
	DefaultRemoteAttempts = 3
	MaxRemoteAttempts     = 10
)

var targetNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidTargetName reports whether s is a valid remote target name.
func ValidTargetName(s string) bool { return targetNameRe.MatchString(s) }

// RemoteTarget is a configured target as shown to operators
// (eridian.remote_target/v1, GET /api/v1/remote-targets). It never carries
// credentials, only the credential's reference name.
type RemoteTarget struct {
	Schema    string          `json:"schema"`
	Name      string          `json:"name"`
	Transport RemoteTransport `json:"transport"`
	Address   string          `json:"address"` // host:port
	// HostKey is the pinned host identity: an OpenSSH "SHA256:..." host
	// key fingerprint (ssh), the sha256 of the WinRM HTTPS certificate
	// (winrm) or the agent's node key fingerprint (agent).
	HostKey    string    `json:"host_key"`
	Credential string    `json:"credential,omitempty"` // credential reference name
	Platform   *Platform `json:"platform,omitempty"`   // expected OS/arch, checked before install
	Package    string    `json:"package,omitempty"`    // signed package file name (ssh, winrm)
	Roles      []Role    `json:"roles,omitempty"`      // node roles installed (ssh, winrm)
	// Network is lan or remote (card PD4); ControlListen the node control
	// listener the controller dials to enroll it (ssh, winrm, remote agent).
	Network       RemoteNetwork `json:"network,omitempty"`
	ControlListen string        `json:"control_listen,omitempty"`
}

// Validate checks RemoteTarget invariants.
func (t *RemoteTarget) Validate() error {
	if err := CheckSchema(t.Schema, SchemaRemoteTarget); err != nil {
		return err
	}
	if !ValidTargetName(t.Name) {
		return Errorf(CodeInvalidArgument, "invalid target name %q", t.Name).WithField("name")
	}
	if !t.Transport.Valid() {
		return Errorf(CodeInvalidArgument, "unknown transport %q", t.Transport).WithField("transport")
	}
	if t.Address == "" || t.HostKey == "" {
		return NewError(CodeInvalidArgument, "address and host_key required").WithField("address")
	}
	return nil
}

// RemotePackage identifies the verified package installed on a target.
type RemotePackage struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"` // "sha256:<hex>"
	Signer string `json:"signer"` // "sha256:<hex>" of the trusted signing key
}

// RemoteEnrollment is one Eridian-initiated enrollment
// (eridian.remote_enrollment/v1, resource kind "remote_enrollment", ID
// renr_...). It never carries the invitation token or credentials.
type RemoteEnrollment struct {
	Schema    string          `json:"schema"`
	ID        string          `json:"id"`
	Revision  uint64          `json:"revision"`
	Target    string          `json:"target"`
	Transport RemoteTransport `json:"transport"`
	Address   string          `json:"address"`
	Name      string          `json:"name,omitempty"` // node name to enroll with
	State     RemoteState     `json:"state"`
	Step      string          `json:"step,omitempty"` // human-readable progress
	// Attempts counts started attempts across retries; MaxAttempts bounds
	// the current run.
	Attempts    int    `json:"attempts"`
	MaxAttempts int    `json:"max_attempts"`
	JobID       string `json:"job_id,omitempty"`
	// HostKey is the host identity verified on the last connection.
	HostKey      string         `json:"host_key,omitempty"`
	Package      *RemotePackage `json:"package,omitempty"`
	InvitationID string         `json:"invitation_id,omitempty"`
	// ReachEnrollmentID is the controller-dialed enrollment (rch_...)
	// the node enrolled over (card PD4); empty for LAN agent pushes.
	ReachEnrollmentID string `json:"reach_enrollment_id,omitempty"`
	NodeID            string `json:"node_id,omitempty"`
	Fingerprint       string `json:"fingerprint,omitempty"` // node key, confirm when approving
	// Cleanup reports removal of uploaded files and unused invitations
	// after the last attempt: "" (nothing yet), "done" or "failed".
	Cleanup   string    `json:"cleanup,omitempty"`
	ErrorCode Code      `json:"error_code,omitempty"`
	Error     string    `json:"error,omitempty"` // last error, non-secret
	CreatedBy string    `json:"created_by"`      // usr_...
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Validate checks RemoteEnrollment invariants.
func (e *RemoteEnrollment) Validate() error {
	if err := CheckSchema(e.Schema, SchemaRemoteEnrollment); err != nil {
		return err
	}
	if err := ValidateID(e.ID, PrefixRemoteEnroll); err != nil {
		return err.(*Error).WithField("id")
	}
	if !ValidTargetName(e.Target) {
		return Errorf(CodeInvalidArgument, "invalid target name %q", e.Target).WithField("target")
	}
	if !e.Transport.Valid() {
		return Errorf(CodeInvalidArgument, "unknown transport %q", e.Transport).WithField("transport")
	}
	if !e.State.valid() {
		return Errorf(CodeInvalidArgument, "unknown state %q", e.State).WithField("state")
	}
	if err := validateNodeName(e.Name); err != nil {
		return err
	}
	if e.MaxAttempts < 1 || e.MaxAttempts > MaxRemoteAttempts || e.Attempts < 0 {
		return Errorf(CodeInvalidArgument, "max_attempts must be 1-%d", MaxRemoteAttempts).WithField("max_attempts")
	}
	switch e.State {
	case RemoteAwaitingApproval, RemoteApproved, RemoteRejected:
		if err := ValidateID(e.NodeID, PrefixNode); err != nil {
			return err.(*Error).WithField("node_id")
		}
		if !fingerprintRe.MatchString(e.Fingerprint) {
			return NewError(CodeInvalidArgument, "fingerprint must be sha256:<64 lowercase hex>").WithField("fingerprint")
		}
	}
	if err := ValidateID(e.CreatedBy, PrefixUser); err != nil {
		return err.(*Error).WithField("created_by")
	}
	if e.CreatedAt.IsZero() {
		return NewError(CodeInvalidArgument, "created_at required").WithField("created_at")
	}
	return nil
}

func validateNodeName(n string) error {
	if len(n) > 128 || !utf8.ValidString(n) || strings.ContainsAny(n, "\r\n\t\x00") {
		return NewError(CodeInvalidArgument, "name must be at most 128 characters on one line").WithField("name")
	}
	return nil
}

// RemoteEnrollmentRequest starts an enrollment against a configured target
// (POST /api/v1/remote-enrollments).
type RemoteEnrollmentRequest struct {
	Schema      string `json:"schema"`
	Target      string `json:"target"`
	Name        string `json:"name,omitempty"`         // node name (default: host name)
	MaxAttempts int    `json:"max_attempts,omitempty"` // default 3, at most 10
}

// Validate checks RemoteEnrollmentRequest invariants.
func (r *RemoteEnrollmentRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaRemoteEnrollmentRequest); err != nil {
		return err
	}
	if !ValidTargetName(r.Target) {
		return Errorf(CodeInvalidArgument, "invalid target name %q", r.Target).WithField("target")
	}
	if err := validateNodeName(r.Name); err != nil {
		return err
	}
	if r.MaxAttempts < 0 || r.MaxAttempts > MaxRemoteAttempts {
		return Errorf(CodeInvalidArgument, "max_attempts must be 1-%d", MaxRemoteAttempts).WithField("max_attempts")
	}
	return nil
}

// Attempts returns MaxAttempts with the default applied.
func (r *RemoteEnrollmentRequest) Attempts() int {
	if r.MaxAttempts == 0 {
		return DefaultRemoteAttempts
	}
	return r.MaxAttempts
}

// AgentEnrollRequest is what the controller sends to a preinstalled agent's
// enrollment listener (POST /agent/v1/enroll, mutual TLS) on the LAN. The
// agent checks the token's CA pin against its configured controller CA,
// enrolls through its controller_url and answers with its
// eridian.enrollment/v1. Agents elsewhere are enrolled over their control
// listener instead (card PD4) and never dial the controller.
type AgentEnrollRequest struct {
	Schema string `json:"schema"`
	Token  string `json:"token"`
	Name   string `json:"name,omitempty"`
}

// Validate checks AgentEnrollRequest invariants.
func (r *AgentEnrollRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaAgentEnrollRequest); err != nil {
		return err
	}
	if r.Token == "" || len(r.Token) > 512 {
		return NewError(CodeInvalidArgument, "token required").WithField("token")
	}
	return validateNodeName(r.Name)
}
