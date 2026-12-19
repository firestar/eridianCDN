package agent

import (
	"log/slog"
	"os"
	"runtime"

	apiv1 "meridian/api/v1"
	"meridian/internal/buildinfo"
	"meridian/internal/config"
	"meridian/internal/enroll"
	"meridian/internal/enroll/remote"
)

// Acceptor returns the enrollment listener of a preinstalled node
// ("node.accept_enroll", config accept_enrollment): the controller pushes
// an invitation, the node enrolls through controller_url with the shared
// enrollment client ec (card 22).
func Acceptor(cfg *config.Config, ec *enroll.Client, log *slog.Logger) *remote.Acceptor {
	return &remote.Acceptor{
		Client: ec,
		Listen: cfg.AcceptEnrollment.Listen,
		CAPin:  cfg.AcceptEnrollment.ControllerCA,
		Info:   func() (enroll.EnrollInfo, error) { return NodeInfo(cfg, "") },
		Logger: log.With("component", "accept_enroll"),
	}
}

// NodeInfo describes this node for an enrollment request.
func NodeInfo(cfg *config.Config, hostname string) (enroll.EnrollInfo, error) {
	if hostname == "" {
		var err error
		if hostname, err = os.Hostname(); err != nil {
			return enroll.EnrollInfo{}, err
		}
	}
	var roles []apiv1.Role
	for _, r := range cfg.Roles {
		if r != apiv1.RoleController {
			roles = append(roles, r)
		}
	}
	return enroll.EnrollInfo{
		Hostname: hostname, Roles: roles, Version: buildinfo.Version(),
		Platform: apiv1.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
	}, nil
}
