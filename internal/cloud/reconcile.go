package cloud

import (
	"context"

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
