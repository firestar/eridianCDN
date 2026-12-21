package enroll

import (
	"context"
	"crypto/x509"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Invitation label prefixes of controller-initiated enrollments: remote
// targets (internal/enroll/remote), cloud provisions (internal/cloud) and
// controller-dialed enrollments (internal/reach, card PD1).
const (
	RemoteLabelPrefix = "remote:"
	CloudLabelPrefix  = "cloud:"
	ReachLabelPrefix  = "reach:"
)

// directionOf tells how a node joined from its invitation's label (v25
// console "Server -> Eridian"): the controller issues remote:, reach: and
// cloud: invitations itself; every other invitation was handed to the
// server.
func directionOf(label string) apiv1.EnrollmentDirection {
	switch {
	case strings.HasPrefix(label, RemoteLabelPrefix), strings.HasPrefix(label, ReachLabelPrefix):
		return apiv1.EnrollOutgoing
	case strings.HasPrefix(label, CloudLabelPrefix):
		return apiv1.EnrollCloud
	}
	return apiv1.EnrollIncoming
}

// IdentifyKey returns the node a presented certificate belongs to (by
// valid certificate or enrolled key), whatever its membership (card PD1:
// the controller checks the node it dialed).
func (s *Service) IdentifyKey(ctx context.Context, leaf *x509.Certificate) (string, error) {
	st, ca, err := s.store()
	if err != nil {
		return "", err
	}
	var p Peer
	err = st.View(ctx, func(r *store.ReadTx) error {
		p, err = s.identify(r, ca, leaf)
		return err
	})
	if err != nil {
		return "", err
	}
	return p.Node.ID, nil
}
