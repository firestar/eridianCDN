package v1

import (
	"strconv"
	"time"
)

// ResourceKind names a controller-managed resource type. Kinds are used in
// revisions, events and audit subjects.
type ResourceKind string

const (
	ResourceCluster  ResourceKind = "cluster"
	ResourceNode     ResourceKind = "node"
	ResourceSite     ResourceKind = "site"
	ResourceGroup    ResourceKind = "group"
	ResourceShare    ResourceKind = "share"
	ResourceService  ResourceKind = "service"
	ResourceZone     ResourceKind = "zone"
	ResourceCustomer ResourceKind = "customer"
	ResourceUser     ResourceKind = "user"
	ResourceJob      ResourceKind = "job"
	ResourceSession  ResourceKind = "session" // audit subject only; sessions are not versioned resources
	ResourceSetup    ResourceKind = "setup"   // audit subject for first-boot bootstrap (ID "owner")
	// ResourceInvitation is the audit subject for node enrollment invitations
	// (inv_...); invitations are not versioned resources.
	ResourceInvitation ResourceKind = "invitation"
	// ResourceRemoteEnrollment is a Meridian-initiated enrollment (renr_...).
	ResourceRemoteEnrollment ResourceKind = "remote_enrollment"
	// ResourceShareMember is one share membership (card 09); its ID is
	// ShareMemberID(node, share).
	ResourceShareMember ResourceKind = "share_member"
	// ResourceTeamInvitation is the audit subject for team member
	// invitations (tinv_...); they are not versioned resources.
	ResourceTeamInvitation ResourceKind = "team_invitation"
)

// Revision records one committed change to a resource. Numbers start at 1 for
// a new resource and increase by exactly 1 per write, so Parent is always
// Number-1 (0 on create). Writers send the revision they read as an
// optimistic-concurrency precondition (HTTP If-Match, see ETag).
type Revision struct {
	Schema     string       `json:"schema"`
	Kind       ResourceKind `json:"kind"`
	ResourceID string       `json:"resource_id"`
	Number     uint64       `json:"number"`
	Parent     uint64       `json:"parent"`
	CreatedAt  time.Time    `json:"created_at"`
	Actor      Actor        `json:"actor"`
	Summary    string       `json:"summary,omitempty"` // human-readable, non-secret
}

// Validate checks Revision invariants.
func (r *Revision) Validate() error {
	if err := CheckSchema(r.Schema, SchemaRevision); err != nil {
		return err
	}
	if r.Kind == "" {
		return NewError(CodeInvalidArgument, "kind required").WithField("kind")
	}
	if r.ResourceID == "" {
		return NewError(CodeInvalidArgument, "resource_id required").WithField("resource_id")
	}
	if r.Number == 0 || r.Parent != r.Number-1 {
		return NewError(CodeInvalidArgument, "number must be >= 1 and parent must equal number-1").WithField("number")
	}
	if r.CreatedAt.IsZero() {
		return NewError(CodeInvalidArgument, "created_at required").WithField("created_at")
	}
	if err := r.Actor.Validate(); err != nil {
		return err.(*Error).WithField("actor." + err.(*Error).Field)
	}
	return nil
}

// ETag renders a revision number as a strong HTTP entity tag.
func ETag(number uint64) string { return `"` + strconv.FormatUint(number, 10) + `"` }

// ParseETag parses an entity tag produced by ETag.
func ParseETag(tag string) (uint64, error) {
	if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return 0, Errorf(CodeInvalidArgument, "malformed entity tag %q", tag).WithField("If-Match")
	}
	n, err := strconv.ParseUint(tag[1:len(tag)-1], 10, 64)
	if err != nil || n == 0 {
		return 0, Errorf(CodeInvalidArgument, "malformed entity tag %q", tag).WithField("If-Match")
	}
	return n, nil
}

// CheckRevision returns a CodeRevisionMismatch error when the caller's
// expected revision differs from the stored one. expected == 0 means the
// caller did not send a precondition and is rejected as well: every update to
// a versioned resource must be conditional.
func CheckRevision(kind ResourceKind, id string, expected, current uint64) error {
	if expected == 0 {
		return NewError(CodeFailedPrecondition, "update requires the current revision (If-Match)").
			WithDetail("kind", string(kind)).WithDetail("resource_id", id)
	}
	if expected != current {
		return Errorf(CodeRevisionMismatch, "%s %s changed: expected revision %d, current %d", kind, id, expected, current).
			WithDetail("expected", strconv.FormatUint(expected, 10)).
			WithDetail("current", strconv.FormatUint(current, 10))
	}
	return nil
}
