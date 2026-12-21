package v1

import (
	"strings"
	"time"
	"unicode/utf8"
)

// First-install wizard (card 14). The cluster resource (kind "cluster", ID
// ClusterID) records the cluster name and the wizard's progress; everything
// else the wizard shows is derived from the real invitation, node and share
// state, so a reload or a controller restart resumes where setup stopped.

// ClusterID is the ID of the single cluster resource.
const ClusterID = "main"

// SetupMode is how the first server joins.
type SetupMode string

const (
	// SetupSingleHost enrolls the agent running in the controller's own
	// process; the invitation never leaves the controller.
	SetupSingleHost SetupMode = "single_host"
	// SetupInvitation issues an invitation for `eridian enroll` on another
	// host (incoming: the agent connects to Eridian).
	SetupInvitation SetupMode = "invitation"
)

// Valid reports whether m is a known mode.
func (m SetupMode) Valid() bool { return m == SetupSingleHost || m == SetupInvitation }

// SetupLocation is where a joining server is relative to the controller
// (card PD4). The controller is private and only dials out.
type SetupLocation string

const (
	// SetupOnLAN: on the controller's network; the server connects to the
	// controller's node listener with an invitation (default).
	SetupOnLAN SetupLocation = "lan"
	// SetupElsewhere: anywhere else. The server is installed with a
	// control listener and the controller dials it; it never dials the
	// controller and is never given a controller URL.
	SetupElsewhere SetupLocation = "elsewhere"
)

// Valid reports whether l is a known location ("" means lan).
func (l SetupLocation) Valid() bool { return l == "" || l == SetupOnLAN || l == SetupElsewhere }

// ClusterSetup is the wizard's persisted progress.
type ClusterSetup struct {
	Mode         SetupMode `json:"mode,omitempty"`
	InvitationID string    `json:"invitation_id,omitempty"` // latest join invitation
	// ReachEnrollmentID is the latest controller-dialed join (rch_...,
	// location elsewhere, card PD4).
	ReachEnrollmentID string `json:"reach_enrollment_id,omitempty"`
	NodeID            string `json:"node_id,omitempty"`  // first server
	ShareID           string `json:"share_id,omitempty"` // first share
	// SkippedServers: setup was finished without a first server and share.
	SkippedServers bool       `json:"skipped_servers,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	CompletedBy    string     `json:"completed_by,omitempty"` // usr_...
}

// Cluster is the cluster-wide settings document (eridian.cluster/v1,
// resource "cluster", ID "main").
type Cluster struct {
	Schema    string       `json:"schema"`
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	CreatedAt time.Time    `json:"created_at"`
	Setup     ClusterSetup `json:"setup"`
	Revision  uint64       `json:"revision"`
}

// ValidateClusterName checks a cluster name: 1–64 printable characters on
// one line, no leading or trailing space.
func ValidateClusterName(s string) error {
	bad := NewError(CodeInvalidArgument, "cluster name must be 1-64 printable characters").WithField("name")
	if s == "" || s != strings.TrimSpace(s) || utf8.RuneCountInString(s) > 64 || !utf8.ValidString(s) {
		return bad
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return bad
		}
	}
	return nil
}

// Validate checks Cluster invariants.
func (c *Cluster) Validate() error {
	if err := CheckSchema(c.Schema, SchemaCluster); err != nil {
		return err
	}
	if c.ID != ClusterID {
		return Errorf(CodeInvalidArgument, "cluster id must be %q", ClusterID).WithField("id")
	}
	if err := ValidateClusterName(c.Name); err != nil {
		return err
	}
	s := c.Setup
	if s.Mode != "" && !s.Mode.Valid() {
		return Errorf(CodeInvalidArgument, "unknown setup mode %q", s.Mode).WithField("setup.mode")
	}
	for f, v := range map[string][2]string{
		"setup.invitation_id": {s.InvitationID, PrefixInvite}, "setup.node_id": {s.NodeID, PrefixNode},
		"setup.share_id": {s.ShareID, PrefixShare}, "setup.completed_by": {s.CompletedBy, PrefixUser},
		"setup.reach_enrollment_id": {s.ReachEnrollmentID, PrefixReachEnrollment},
	} {
		if v[0] != "" {
			if err := ValidateID(v[0], v[1]); err != nil {
				return err.(*Error).WithField(f)
			}
		}
	}
	if (s.CompletedAt == nil) != (s.CompletedBy == "") {
		return NewError(CodeInvalidArgument, "completed_at and completed_by are set together").WithField("setup.completed_at")
	}
	return nil
}

// ClusterRequest names the cluster (PUT /api/v1/setup/cluster,
// eridian.cluster_request/v1).
type ClusterRequest struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
}

// Validate checks ClusterRequest.
func (r *ClusterRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaClusterRequest); err != nil {
		return err
	}
	return ValidateClusterName(r.Name)
}

// SetupJoinRequest starts (or restarts) the join step (POST
// /api/v1/setup/join, eridian.setup_join_request/v1). Repeating it issues
// a new invitation and revokes the previous unused one.
type SetupJoinRequest struct {
	Schema string    `json:"schema"`
	Mode   SetupMode `json:"mode"`
	// Name for the node in the console (single_host; default: hostname).
	Name string `json:"name,omitempty"`
	// ExpiresIn is the invitation lifetime in seconds (default 3600).
	ExpiresIn int64 `json:"expires_in,omitempty"`
	// Location (card PD4, invitation mode): lan (default) issues an
	// invitation; elsewhere has the controller dial Address, the
	// installed server's control listener (host:port), optionally pinned
	// to HostKey (`eridian identity`), recorded as a public address when
	// Public. Elsewhere needs no node listener and no controller URL.
	Location SetupLocation `json:"location,omitempty"`
	Address  string        `json:"address,omitempty"`
	HostKey  string        `json:"host_key,omitempty"`
	Public   bool          `json:"public,omitempty"`
}

// Validate checks SetupJoinRequest.
func (r *SetupJoinRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaSetupJoinRequest); err != nil {
		return err
	}
	if !r.Mode.Valid() {
		return Errorf(CodeInvalidArgument, "mode must be %s or %s", SetupSingleHost, SetupInvitation).WithField("mode")
	}
	if r.Name != "" {
		if err := validateLabel(r.Name); err != nil {
			return err.(*Error).WithField("name")
		}
	}
	if !r.Location.Valid() {
		return Errorf(CodeInvalidArgument, "location must be %s or %s", SetupOnLAN, SetupElsewhere).WithField("location")
	}
	if r.Location == SetupElsewhere {
		if r.Mode != SetupInvitation {
			return NewError(CodeInvalidArgument, "a server elsewhere joins in invitation mode").WithField("mode")
		}
		req := ReachEnroll{Schema: SchemaReachEnroll, Address: r.Address, HostKey: r.HostKey, Name: r.Name, Public: r.Public}
		if err := req.Validate(); err != nil {
			return err
		}
	} else if r.Address != "" || r.HostKey != "" || r.Public {
		return NewError(CodeInvalidArgument, "address, host_key and public are for a server elsewhere").WithField("address")
	}
	inv := InvitationRequest{Schema: SchemaInvitationRequest, ExpiresIn: r.ExpiresIn}
	return inv.Validate()
}

// SetupShareRequest creates the first share and places it on the first
// server (POST /api/v1/setup/share, eridian.setup_share_request/v1).
// Repeating it after a partial failure reuses the share created before.
type SetupShareRequest struct {
	Schema string    `json:"schema"`
	Name   string    `json:"name"`
	Path   string    `json:"path"` // folder on the first server
	Role   ShareRole `json:"role,omitempty"`
}

// Validate checks SetupShareRequest field formats.
func (r *SetupShareRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaSetupShareRequest); err != nil {
		return err
	}
	if err := validateShareName(r.Name); err != nil {
		return err
	}
	if r.Path == "" || len(r.Path) > 4096 {
		return NewError(CodeInvalidArgument, "folder path required").WithField("path")
	}
	if r.Role != "" && !r.Role.Valid() {
		return Errorf(CodeInvalidArgument, "unknown share role %q", r.Role).WithField("role")
	}
	return nil
}

// SetupComplete finishes setup (POST /api/v1/setup/complete,
// eridian.setup_complete/v1). Without SkipServers the first server must be
// approved and hold the first share.
type SetupComplete struct {
	Schema      string `json:"schema"`
	SkipServers bool   `json:"skip_servers,omitempty"`
}

// SetupStepID names a wizard step, in order.
type SetupStepID string

const (
	StepOwner   SetupStepID = "owner"
	StepCluster SetupStepID = "cluster"
	StepJoin    SetupStepID = "join"
	StepApprove SetupStepID = "approve"
	StepShare   SetupStepID = "share"
	StepFinish  SetupStepID = "finish"
)

// SetupSteps lists the steps in wizard order.
var SetupSteps = []SetupStepID{StepOwner, StepCluster, StepJoin, StepApprove, StepShare, StepFinish}

// SetupStepState is one step's derived state.
type SetupStepState string

const (
	StepDone    SetupStepState = "done"
	StepCurrent SetupStepState = "current"
	StepPending SetupStepState = "pending"
	StepSkipped SetupStepState = "skipped"
)

// SetupStep is one wizard step.
type SetupStep struct {
	ID     SetupStepID    `json:"id"`
	State  SetupStepState `json:"state"`
	Detail string         `json:"detail,omitempty"` // human-readable, non-secret
}

// SetupCommand is a copyable CLI command shown by the wizard.
type SetupCommand struct {
	ID       string `json:"id"`
	Purpose  string `json:"purpose"`  // enroll | validate | recovery
	Platform string `json:"platform"` // linux | windows | any
	// Location says which servers an enroll command is for (card PD4):
	// lan (connects to the controller with an invitation) or elsewhere
	// (control listener the controller dials; never a controller URL).
	// Empty: any server.
	Location SetupLocation `json:"location,omitempty"`
	Title    string        `json:"title"`
	Command  string        `json:"command"`
}

// SetupTokenPlaceholder stands for the invitation token in commands of a
// wizard document; only the join response carries the token itself.
const SetupTokenPlaceholder = "<invitation-token>"

// SetupLocalNode describes the agent in the controller's own process.
type SetupLocalNode struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"` // why single-host setup is unavailable
	NodeID    string `json:"node_id,omitempty"`
}

// SetupWizard is the wizard's state (GET /api/v1/setup/wizard,
// eridian.setup_wizard/v1), derived on every read.
type SetupWizard struct {
	Schema    string      `json:"schema"`
	Completed bool        `json:"completed"`
	Current   SetupStepID `json:"current"`
	Steps     []SetupStep `json:"steps"`
	// Cluster is absent until the cluster is named; Revision is its
	// revision (If-Match for wizard writes, 0 before it exists).
	Cluster  *Cluster `json:"cluster,omitempty"`
	Revision uint64   `json:"revision"`
	// NodeListener is false when controller.node_listen is unset: no node
	// can enroll until it is configured.
	NodeListener  bool   `json:"node_listener"`
	ControllerURL string `json:"controller_url,omitempty"` // for LAN node configs only
	// CAPin is the cluster CA fingerprint a server elsewhere pins in its
	// control listener (card PD4).
	CAPin      string         `json:"ca_pin,omitempty"`
	LocalNode  SetupLocalNode `json:"local_node"`
	Invitation *Invitation    `json:"invitation,omitempty"` // never carries the token here
	// Reach is the controller-dialed join of a server elsewhere (card PD4).
	Reach    *ReachEnrollment `json:"reach_enrollment,omitempty"`
	Node     *NodeIdentity    `json:"node,omitempty"`
	Share    *Share           `json:"share,omitempty"`
	Member   *ShareMember     `json:"member,omitempty"`
	Commands []SetupCommand   `json:"commands"`
}

// SetupJoin answers POST /api/v1/setup/join (eridian.setup_join/v1). For
// invitation mode Token and the enroll Commands carry the secret; show
// them once.
type SetupJoin struct {
	Schema   string         `json:"schema"`
	Wizard   SetupWizard    `json:"wizard"`
	Token    string         `json:"token,omitempty"`
	Commands []SetupCommand `json:"commands,omitempty"`
}
