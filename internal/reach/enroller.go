package reach

import (
	"context"
	"log/slog"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
)

// Enroller enrolls a node that is not enrolled yet over a connection the
// controller opened ("node.reach_enroll", card PD1): it asks for the
// invitation of the enrollment that dialed it (GET
// /node/v1/reach/invitation), checks the token names the CA pinned in
// control_listener.controller_ca and enrolls with it. The node never
// dials the controller.
type Enroller struct {
	Client       *enroll.Client
	Pool         *Pool
	ControllerCA string
	Info         func() (enroll.EnrollInfo, error)
	Logger       *slog.Logger
	// Poll is the idle re-check interval (default 2s).
	Poll time.Duration
}

// Name implements lifecycle.Service.
func (e *Enroller) Name() string { return "node.reach_enroll" }

// Run enrolls once a controller connects, then idles until ctx ends
// (a revoked node waits for the next enrollment).
func (e *Enroller) Run(ctx context.Context) error {
	log := e.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	poll := e.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	pin := apiv1.NormalizeFingerprint(e.ControllerCA)
	said := ""
	for {
		if st, ok := e.Client.State(); !ok || st.Membership == apiv1.MembershipRevoked || st.Membership == apiv1.MembershipDecommissioned {
			if pin == "" {
				if said != "nopin" {
					said = "nopin"
					log.Warn("control_listener.controller_ca is not set: the controller cannot enroll this node over its control listener")
				}
			} else if e.Pool.Ready() {
				if err := e.once(ctx, pin, log); err != nil {
					if said != err.Error() {
						said = err.Error()
						log.Warn("enrollment over the controller connection failed; waiting for the next one", "err", err)
					}
				} else {
					said = ""
				}
			}
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

func (e *Enroller) once(ctx context.Context, pin string, log *slog.Logger) error {
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	inv, err := e.Client.ReachInvitation(rctx)
	if err != nil {
		return err
	}
	tok, err := enroll.ParseToken(inv.Token)
	if err != nil {
		return err
	}
	if tok.CAPin != pin {
		return apiv1.NewError(apiv1.CodePermissionDenied, "invitation is for a different cluster than control_listener.controller_ca")
	}
	info, err := e.Info()
	if err != nil {
		return err
	}
	if inv.Name != "" {
		info.Name = inv.Name
	}
	en, err := e.Client.EnrollReverse(rctx, inv.Token, info)
	if err != nil {
		return err
	}
	log.Info("enrolled over the controller's connection; awaiting operator approval", "node_id", en.NodeID, "fingerprint", en.Fingerprint)
	return nil
}
