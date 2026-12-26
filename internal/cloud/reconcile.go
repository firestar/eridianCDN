package cloud

import (
	"context"
	"errors"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// reconcileEnded fails provisions that still look active while their job
// already failed for good (card B7): a crash during the last attempt
// counts that attempt, and store.RecoverJobs then fails the job without
// the provision learning of it, which left it "queued … will resume" with
// its servers in place. finishFailed queues the cleanup of every server
// that did not enroll (enrolled ones stay for approval).
func (s *Service) reconcileEnded(ctx context.Context) int {
	st, err := s.store()
	if err != nil {
		return 0
	}
	n, after := 0, ""
	for {
		ps, err := s.ListProvisions(ctx, "", after, 200)
		if err != nil || len(ps) == 0 {
			return n
		}
		for _, p := range ps {
			if p.State.Terminal() || p.JobID == "" || s.attempting(p.ID) {
				continue
			}
			j, err := st.Job(ctx, p.JobID)
			if err != nil || j.State != store.JobFailed {
				continue
			}
			s.finishFailed(ctx, p.ID, apiv1.Errorf(apiv1.CodeUnavailable,
				"provisioning stopped while the controller was down (%s); servers that did not enroll are deleted", j.LastError))
			n++
		}
		if len(ps) < 200 {
			return n
		}
		after = ps[len(ps)-1].ID
	}
}

// errSettled aborts settleStuck's write when the record changed meanwhile.
var errSettled = errors.New("provision no longer stuck")

// settleStuck cancels provisions an older controller left
// awaiting_approval after every server was removed (B9; settleRemoved).
// It runs once at start and returns how many it settled.
func (s *Service) settleStuck(ctx context.Context) int {
	n, after := 0, ""
	for {
		ps, err := s.ListProvisions(ctx, "", after, 200)
		if err != nil || len(ps) == 0 {
			return n
		}
		for _, p := range ps {
			if p.State != apiv1.CloudAwaitingApproval || !slices.ContainsFunc(p.Servers, func(sv apiv1.CloudServer) bool { return sv.State == apiv1.CloudServerDeleted }) {
				continue
			}
			_, err := s.mutate(ctx, p.ID, systemActor, 0, false, "every server removed", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
				if !settleRemoved(d) {
					return nil, errSettled
				}
				return []apiv1.Event{{Type: "cloud_provision.canceled", Actor: systemActor,
					Data: mustJSON(map[string]any{"reason": "every server removed", "found_at_start": true})}}, nil
			})
			if err == nil {
				n++
			} else if !errors.Is(err, errSettled) {
				s.log.Warn("settle provision without servers", "id", p.ID, "err", errorMessage(err))
			}
		}
		if len(ps) < 200 {
			return n
		}
		after = ps[len(ps)-1].ID
	}
}
