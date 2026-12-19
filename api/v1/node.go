package v1

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Role is a function an Eridian process performs. One executable runs one or
// more roles.
type Role string

const (
	RoleController Role = "controller" // control plane, console, state; never serves content
	RoleAgent      Role = "agent"      // indexes and replicates share roots on a node
	RoleLookup     Role = "lookup"     // answers zone requests with a redirect to a healthy edge
	RoleEdge       Role = "edge"       // serves explicitly published content
)

// AllRoles lists roles in canonical start order.
var AllRoles = []Role{RoleController, RoleAgent, RoleLookup, RoleEdge}

// Valid reports whether r is a known role.
func (r Role) Valid() bool {
	for _, k := range AllRoles {
		if r == k {
			return true
		}
	}
	return false
}

// ParseRole converts a string to a Role.
func ParseRole(s string) (Role, error) {
	r := Role(strings.ToLower(strings.TrimSpace(s)))
	if !r.Valid() {
		return "", Errorf(CodeInvalidArgument, "unknown role %q (want controller, agent, lookup or edge)", s)
	}
	return r, nil
}

// MembershipState tracks a node's trust relationship with the controller.
type MembershipState string

const (
	MembershipPending        MembershipState = "pending"        // identity presented, awaiting approval
	MembershipApproved       MembershipState = "approved"       // trusted, receives cluster state
	MembershipRevoked        MembershipState = "revoked"        // certificate revoked, must re-enroll
	MembershipDecommissioned MembershipState = "decommissioned" // permanently removed; ID never reused
)

// DeliveryState controls whether a node may serve published content. It is
// independent of replication: a held node still stores and syncs shares.
type DeliveryState string

const (
	DeliveryHeld     DeliveryState = "held"     // default for every newly enrolled node
	DeliveryActive   DeliveryState = "active"   // eligible for lookup selection
	DeliveryDraining DeliveryState = "draining" // finishing in-flight requests, not selected
)

// Platform identifies the operating system and CPU architecture.
type Platform struct {
	OS   string `json:"os"`   // GOOS: linux, windows
	Arch string `json:"arch"` // GOARCH: amd64, arm64
}

var supportedPlatforms = map[Platform]bool{
	{"linux", "amd64"}:   true,
	{"linux", "arm64"}:   true,
	{"windows", "amd64"}: true,
}

// Supported reports whether p is a supported node platform.
func (p Platform) Supported() bool { return supportedPlatforms[p] }

// NodeIdentity describes an enrolled node. The controller is the only writer;
// agents receive it read-only.
type NodeIdentity struct {
	Schema      string          `json:"schema"`
	ID          string          `json:"id"`          // node_..., assigned at enrollment, stable across certificate rotation
	Name        string          `json:"name"`        // operator-facing label, defaults to hostname
	Hostname    string          `json:"hostname"`    // as reported by the node
	Fingerprint string          `json:"fingerprint"` // "sha256:<hex>" of the node certificate's public key
	Platform    Platform        `json:"platform"`
	Roles       []Role          `json:"roles"`
	SiteID      string          `json:"site_id,omitempty"`
	GroupIDs    []string        `json:"group_ids,omitempty"`
	Membership  MembershipState `json:"membership"`
	Delivery    DeliveryState   `json:"delivery"`
	Maintenance bool            `json:"maintenance"`
	Version     string          `json:"version"` // Eridian build version on the node
	EnrolledAt  time.Time       `json:"enrolled_at"`
	Revision    uint64          `json:"revision"` // see Revision; bumps on every controller write
	// PeerAddress is where share peers reach the node's peer-transfer
	// listener (card 10), as last reported in a heartbeat.
	PeerAddress string `json:"peer_address,omitempty"`
	// Listeners are the node's client-facing listeners (lookup, edge) as
	// last reported in a heartbeat (card 17).
	Listeners []NodeListener `json:"listeners,omitempty"`
	// EnrollmentDirection records how the node joined (v25 console);
	// empty for nodes enrolled before it was recorded.
	EnrollmentDirection EnrollmentDirection `json:"enrollment_direction,omitempty"`
}

var (
	fingerprintRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	hostnameRe    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

// Validate checks NodeIdentity invariants.
func (n *NodeIdentity) Validate() error {
	if err := CheckSchema(n.Schema, SchemaNode); err != nil {
		return err
	}
	if err := ValidateID(n.ID, PrefixNode); err != nil {
		return err.(*Error).WithField("id")
	}
	if strings.TrimSpace(n.Name) == "" || len(n.Name) > 128 {
		return NewError(CodeInvalidArgument, "name must be 1-128 characters").WithField("name")
	}
	if len(n.Hostname) > 253 || !hostnameRe.MatchString(n.Hostname) {
		return Errorf(CodeInvalidArgument, "invalid hostname %q", n.Hostname).WithField("hostname")
	}
	if !fingerprintRe.MatchString(n.Fingerprint) {
		return NewError(CodeInvalidArgument, "fingerprint must be sha256:<64 lowercase hex>").WithField("fingerprint")
	}
	if !n.Platform.Supported() {
		return Errorf(CodeInvalidArgument, "unsupported platform %s/%s", n.Platform.OS, n.Platform.Arch).WithField("platform")
	}
	if len(n.Roles) == 0 {
		return NewError(CodeInvalidArgument, "at least one role required").WithField("roles")
	}
	seen := map[Role]bool{}
	for i, r := range n.Roles {
		if !r.Valid() || seen[r] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate role %q", r).WithField(fmt.Sprintf("roles[%d]", i))
		}
		if r == RoleController {
			return NewError(CodeInvalidArgument, "controller is not a node role").WithField(fmt.Sprintf("roles[%d]", i))
		}
		seen[r] = true
	}
	if n.SiteID != "" {
		if err := ValidateID(n.SiteID, PrefixSite); err != nil {
			return err.(*Error).WithField("site_id")
		}
	}
	for i, g := range n.GroupIDs {
		if err := ValidateID(g, PrefixGroup); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("group_ids[%d]", i))
		}
	}
	switch n.Membership {
	case MembershipPending, MembershipApproved, MembershipRevoked, MembershipDecommissioned:
	default:
		return Errorf(CodeInvalidArgument, "unknown membership %q", n.Membership).WithField("membership")
	}
	switch n.Delivery {
	case DeliveryHeld, DeliveryActive, DeliveryDraining:
	default:
		return Errorf(CodeInvalidArgument, "unknown delivery %q", n.Delivery).WithField("delivery")
	}
	if n.Delivery != DeliveryHeld && n.Membership != MembershipApproved {
		return NewError(CodeInvalidArgument, "only approved nodes may leave delivery hold").WithField("delivery")
	}
	if n.PeerAddress != "" {
		if err := ValidatePeerAddress(n.PeerAddress, false); err != nil {
			return err.(*Error).WithField("peer_address")
		}
	}
	if err := validateListeners(n.Listeners, "listeners", false); err != nil {
		return err
	}
	if n.EnrolledAt.IsZero() {
		return NewError(CodeInvalidArgument, "enrolled_at required").WithField("enrolled_at")
	}
	return nil
}

// Serving reports whether lookups may route traffic to this node.
func (n *NodeIdentity) Serving() bool {
	return n.Membership == MembershipApproved && n.Delivery == DeliveryActive && !n.Maintenance
}
