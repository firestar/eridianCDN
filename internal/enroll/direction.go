package enroll

import (
	"strings"

	apiv1 "eridian/api/v1"
)

// Invitation label prefixes of controller-initiated enrollments: remote
// targets (internal/enroll/remote) and cloud provisions (internal/cloud).
const (
	RemoteLabelPrefix = "remote:"
	CloudLabelPrefix  = "cloud:"
)

// directionOf tells how a node joined from its invitation's label (v25
// console "Server -> Eridian"): the controller issues remote: and cloud:
// invitations itself; every other invitation was handed to the server.
func directionOf(label string) apiv1.EnrollmentDirection {
	switch {
	case strings.HasPrefix(label, RemoteLabelPrefix):
		return apiv1.EnrollOutgoing
	case strings.HasPrefix(label, CloudLabelPrefix):
		return apiv1.EnrollCloud
	}
	return apiv1.EnrollIncoming
}
