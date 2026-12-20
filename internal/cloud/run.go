package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

func (s *Service) worker(ctx context.Context, n int) {
	owner := fmt.Sprintf("cloud/%d", n)
	for {
		// Workers above the live concurrency idle (card ST2 pool resize).
		if st := s.src.Store(); st != nil && n < s.concurrency() {
			job, err := st.Claim(ctx, owner, s.opts.Lease, JobProvision, JobCleanup)
			if err != nil && ctx.Err() == nil {
				s.log.Warn("claim cloud job", "err", err)
			}
			if job != nil {
				switch job.Type {
				case JobProvision:
					s.processProvision(ctx, st, owner, *job)
				case JobCleanup:
					s.processCleanup(ctx, st, owner, *job)
				}
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(s.opts.Poll):
		}
	}
}

func payloadID(j store.Job) string {
	var p struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(j.Payload, &p)
	return p.ID
}

// heartbeat extends the job lease until ctx ends; a lost lease (job
// canceled or recovered) cancels the attempt.
func (s *Service) heartbeat(ctx context.Context, cancel context.CancelFunc, st *store.Store, job store.Job, owner string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(s.opts.Lease / 3)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := st.Heartbeat(context.WithoutCancel(ctx), job.ID, owner, s.opts.Lease); err != nil {
					s.log.Info("cloud job lost its lease; stopping", "job", job.ID, "err", err)
					cancel()
					return
				}
			}
		}
	}()
	return done
}

// processProvision runs one attempt of a provisioning job.
func (s *Service) processProvision(parent context.Context, st *store.Store, owner string, job store.Job) {
	bg := context.WithoutCancel(parent)
	id := payloadID(job)
	p, err := s.GetProvision(bg, id)
	if err != nil || p.JobID != job.ID || p.State.Terminal() {
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "skipped"}))
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	s.mu.Lock()
	s.running[id] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, id)
		s.idle.Broadcast()
		s.mu.Unlock()
	}()
	hb := s.heartbeat(ctx, cancel, st, job, owner)
	err = s.attempt(ctx, p, job)
	cancel()
	<-hb

	switch {
	case errors.Is(err, errCanceled) || s.isCanceled(bg, id):
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "canceled"}))
	case err == nil:
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "enrolled"}))
	case IsPermanent(err) || parent.Err() == nil && job.Attempts >= job.MaxAttempts:
		s.finishFailed(bg, id, err)
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "failed", "code": string(apiv1.CodeOf(err))}))
		s.nudge()
	case parent.Err() != nil:
		// Controller shutdown: leave the job leased; lease expiry or
		// RecoverJobs on the next start resumes it.
		_, _ = s.mutate(bg, id, systemActor, 0, true, "provisioning interrupted by shutdown", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
			d.State, d.Step = apiv1.CloudQueued, "interrupted by controller shutdown; will resume"
			return nil, nil
		})
	default:
		msg := errorMessage(err)
		j, ferr := st.Fail(bg, job.ID, owner, msg, s.opts.Retry)
		if ferr != nil {
			s.log.Warn("record provision failure", "id", id, "err", ferr)
			return
		}
		_, _ = s.mutate(bg, id, systemActor, 0, true, "provisioning attempt failed", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
			d.State = apiv1.CloudQueued
			d.Step = fmt.Sprintf("attempt %d of %d failed; retrying", j.Attempts, j.MaxAttempts)
			d.ErrorCode, d.Error = apiv1.CodeOf(err), msg
			return nil, nil
		})
		s.nudge()
	}
}

func (s *Service) isCanceled(ctx context.Context, id string) bool {
	p, err := s.GetProvision(ctx, id)
	return err == nil && p.State == apiv1.CloudCanceled
}

// finishFailed marks the provision failed and queues deletion of every
// server that did not enroll. Enrolled servers are kept for approval.
func (s *Service) finishFailed(ctx context.Context, id string, cause error) {
	code, msg := apiv1.CodeOf(cause), errorMessage(cause)
	_, err := s.mutate(ctx, id, systemActor, 0, true, "provisioning failed", func(tx *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		d.State, d.Step, d.ErrorCode, d.Error = apiv1.CloudFailed, "failed", code, msg
		n, err := queueCleanup(tx, d, systemActor, func(sv apiv1.CloudServer) bool {
			return sv.State != apiv1.CloudServerEnrolled
		})
		return []apiv1.Event{{Type: "cloud_provision.failed", Data: mustJSON(map[string]any{
			"code": code, "permanent": IsPermanent(cause), "servers_to_delete": n})}}, err
	})
	if err != nil && !errors.Is(err, errCanceled) {
		s.log.Warn("record provision failure", "id", id, "err", err)
	}
}

func (s *Service) account(ctx context.Context, id string) (apiv1.CloudAccount, error) {
	a, err := s.GetAccount(ctx, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return a, Permanent(precondition("account_missing", "cloud account %s no longer exists", id))
	}
	return a, err
}

// attempt creates every server not created yet, then waits until each
// enrolled, failed or timed out.
func (s *Service) attempt(ctx context.Context, p apiv1.CloudProvision, job store.Job) error {
	bg := context.WithoutCancel(ctx)
	if _, err := s.mutate(bg, p.ID, systemActor, 0, true, "provisioning attempt started", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		d.State, d.Step = apiv1.CloudRunning, fmt.Sprintf("attempt %d of %d", job.Attempts, job.MaxAttempts)
		d.Attempts++
		d.ErrorCode, d.Error = "", ""
		return nil, nil
	}); err != nil {
		return err
	}
	a, err := s.account(bg, p.AccountID)
	if err != nil {
		return err
	}
	pr, err := s.provider(a.Provider)
	if err != nil {
		return err
	}
	cred, err := s.readCredential(a)
	if err != nil {
		return err
	}
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerPending && sv.State != apiv1.CloudServerCreating {
			continue
		}
		if err := s.createServer(ctx, p, sv, pr, cred); err != nil {
			return err
		}
	}
	return s.waitEnrolled(ctx, p.ID, pr, cred)
}

// createServer issues the server's invitation and creates its instance.
// The invitation ID is stored before the create call, so a retry after a
// crash finds the instance by its idempotency token and keeps it.
func (s *Service) createServer(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential) error {
	bg := context.WithoutCancel(ctx)
	token := serverToken(p.ID, sv)
	if sv.State == apiv1.CloudServerCreating {
		cctx, cancel := s.call(ctx)
		inst, err := pr.Find(cctx, cred, p.Region, token)
		cancel()
		if err != nil {
			return err
		}
		if inst != nil {
			return s.recordInstance(bg, p.ID, sv.Index, *inst)
		}
	}
	// Re-check the account right before spending: disconnecting stops
	// provisioning between servers.
	a, err := s.account(bg, p.AccountID)
	if err != nil {
		return err
	}
	if err := requireConnected(a); err != nil {
		return Permanent(err)
	}
	s.revokeInvitation(bg, sv.InvitationID)
	ttl := s.enrollTimeout() + 10*time.Minute
	inv, err := s.en.CreateInvitation(bg, apiv1.Actor{Kind: apiv1.ActorUser, ID: p.CreatedBy}, apiv1.InvitationRequest{
		Schema: apiv1.SchemaInvitationRequest, Label: fmt.Sprintf("cloud:%s:%d", p.ID, sv.Index),
		ExpiresIn: int64(min(ttl, apiv1.MaxInvitationTTL) / time.Second)})
	if err != nil {
		return err
	}
	if _, err := s.mutate(bg, p.ID, systemActor, 0, true, "server invitation issued", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		x := &d.Servers[sv.Index-1]
		x.State, x.InvitationID, x.ErrorCode, x.Error = apiv1.CloudServerCreating, inv.ID, "", ""
		return nil, nil
	}); err != nil {
		s.revokeInvitation(bg, inv.ID)
		return err
	}
	cctx, cancel := s.call(ctx)
	inst, err := pr.Create(cctx, cred, CreateRequest{
		Token: token, Name: sv.Name, Region: p.Region, Image: p.Image, Size: p.Size, Network: p.Network, DiskGiB: p.DiskGiB,
		Tags:      map[string]string{"eridian-provision": p.ID, "eridian-server": sv.Name, "eridian-account": p.AccountID},
		Bootstrap: Bootstrap{CallbackURL: s.conf().CallbackURL, Token: inv.Token, NodeName: sv.Name, Roles: p.Roles, Packages: s.packages()},
	})
	cancel()
	if err != nil {
		s.log.Info("create cloud server failed", "provision", p.ID, "server", sv.Name, "err", errorMessage(err))
		_, _ = s.mutate(bg, p.ID, systemActor, 0, true, "server create failed", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
			x := &d.Servers[sv.Index-1]
			x.ErrorCode, x.Error = apiv1.CodeOf(err), errorMessage(err)
			return nil, nil
		})
		return err
	}
	return s.recordInstance(bg, p.ID, sv.Index, inst)
}

// recordInstance stores a created instance. It is written even after a
// cancel (the cleanup job then deletes it).
func (s *Service) recordInstance(ctx context.Context, id string, index int, inst Instance) error {
	_, err := s.mutate(ctx, id, systemActor, 0, false, "server created", func(tx *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		x := &d.Servers[index-1]
		x.InstanceID, x.Address = inst.ID, inst.Address
		if x.BootStartedAt == nil {
			now := tx.Now()
			x.BootStartedAt = &now
		}
		if x.State == apiv1.CloudServerCreating {
			x.State = apiv1.CloudServerBooting
		}
		return []apiv1.Event{{Type: "cloud_provision.server_created", Actor: systemActor,
			Data: mustJSON(map[string]any{"index": index, "instance_id": inst.ID})}}, nil
	})
	if err == nil && s.isCanceled(ctx, id) {
		return errCanceled
	}
	return err
}

// waitEnrolled polls booting servers: the invitation tells when the agent
// enrolled; the provider tells when the instance died. A server that did
// not enroll within the enroll timeout fails.
func (s *Service) waitEnrolled(ctx context.Context, id string, pr Provider, cred Credential) error {
	bg := context.WithoutCancel(ctx)
	for {
		p, err := s.GetProvision(bg, id)
		if err != nil {
			return err
		}
		if p.State == apiv1.CloudCanceled {
			return errCanceled
		}
		booting, failed := 0, 0
		for _, sv := range p.Servers {
			switch sv.State {
			case apiv1.CloudServerFailed:
				failed++
			case apiv1.CloudServerBooting:
				booting++
				if err := s.checkBooting(ctx, p, sv, pr, cred); err != nil {
					return err
				}
			case apiv1.CloudServerEnrolled, apiv1.CloudServerApproved:
				if sv.Setup == "" && sv.NodeID != "" && needsSetup(p.Placement, p.Shares) {
					s.applySetup(bg, p, sv)
				}
			}
		}
		if booting == 0 {
			if failed > 0 {
				return Permanent(apiv1.Errorf(apiv1.CodeUnavailable, "%d of %d servers did not enroll", failed, p.Quantity))
			}
			_, err := s.mutate(bg, id, systemActor, 0, true, "every server enrolled", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
				d.State, d.Step = apiv1.CloudAwaitingApproval, "servers enrolled; approve each node with its fingerprint"
				return nil, nil
			})
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.opts.BootPoll):
		}
	}
}

// applySetup writes the provision's placement and share assignments to an
// enrolled server's node and records the outcome on the server. A failure
// (say, an overlapping share folder) does not fail the provision: the node
// stays pending and held, and the operator fixes it on the server's page.
func (s *Service) applySetup(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer) {
	err := s.opts.Setup.ApplyNodeSetup(ctx, systemActor, sv.NodeID, p.Placement, p.Shares)
	if err != nil {
		s.log.Info("cloud server setup failed", "provision", p.ID, "server", sv.Name, "node", sv.NodeID, "err", errorMessage(err))
	}
	_, merr := s.mutate(ctx, p.ID, systemActor, 0, false, "server setup recorded", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		x := &d.Servers[sv.Index-1]
		if x.NodeID != sv.NodeID {
			return nil, nil
		}
		x.Setup, x.SetupError = "applied", ""
		data := map[string]any{"index": sv.Index, "node_id": sv.NodeID, "ok": err == nil}
		if err != nil {
			x.Setup, x.SetupError = "failed", errorMessage(err)
			data["error"] = x.SetupError
		}
		return []apiv1.Event{{Type: "cloud_provision.server_setup", Data: mustJSON(data)}}, nil
	})
	if merr != nil {
		s.log.Warn("record cloud server setup", "provision", p.ID, "server", sv.Name, "err", merr)
	}
}

func (s *Service) checkBooting(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential) error {
	bg := context.WithoutCancel(ctx)
	if sv.InvitationID != "" {
		inv, err := s.en.Invitation(bg, sv.InvitationID)
		if err == nil && inv.NodeID != "" {
			n, err := s.en.GetNode(bg, inv.NodeID)
			if err != nil {
				return err
			}
			_, err = s.mutate(bg, p.ID, systemActor, 0, true, "server enrolled", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
				x := &d.Servers[sv.Index-1]
				x.State, x.NodeID, x.Fingerprint, x.ErrorCode, x.Error = apiv1.CloudServerEnrolled, n.ID, n.Fingerprint, "", ""
				return []apiv1.Event{{Type: "cloud_provision.server_enrolled",
					Data: mustJSON(map[string]any{"index": sv.Index, "node_id": n.ID, "fingerprint": n.Fingerprint})}}, nil
			})
			return err
		}
	}
	fail := func(msg string) error {
		_, err := s.mutate(bg, p.ID, systemActor, 0, true, "server failed", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
			x := &d.Servers[sv.Index-1]
			x.State, x.ErrorCode, x.Error = apiv1.CloudServerFailed, apiv1.CodeDeadlineExceeded, msg
			return nil, nil
		})
		return err
	}
	if sv.BootStartedAt != nil && time.Since(*sv.BootStartedAt) > s.enrollTimeout() {
		return fail(fmt.Sprintf("server did not enroll within %s", s.enrollTimeout()))
	}
	cctx, cancel := s.call(ctx)
	inst, err := pr.Get(cctx, cred, p.Region, sv.InstanceID)
	cancel()
	if err != nil {
		// Status reads are best effort; the timeout still bounds the wait.
		s.log.Debug("read cloud instance", "provision", p.ID, "instance", sv.InstanceID, "err", errorMessage(err))
		return nil
	}
	if inst == nil || inst.State == InstanceTerminated || inst.State == InstanceFailed {
		return fail("instance stopped before its agent enrolled")
	}
	return nil
}

func (s *Service) revokeInvitation(ctx context.Context, id string) {
	if id == "" {
		return
	}
	if _, err := s.en.RevokeInvitation(context.WithoutCancel(ctx), systemActor, id); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		s.log.Warn("revoke cloud invitation", "invitation", id, "err", err)
	}
}

// ---- cleanup ----

// processCleanup deletes the instances of servers marked deleting. It
// waits for a running attempt of the same provision to stop first, so an
// instance created at the last moment is recorded before cleanup looks.
func (s *Service) processCleanup(parent context.Context, st *store.Store, owner string, job store.Job) {
	bg := context.WithoutCancel(parent)
	id := payloadID(job)
	ctx, cancel := context.WithCancel(parent)
	hb := s.heartbeat(ctx, cancel, st, job, owner)
	finish := func() { cancel(); <-hb }
	for s.attempting(id) {
		select {
		case <-ctx.Done():
			finish()
			return // shutdown or lost lease: resumes after lease expiry
		case <-time.After(20 * time.Millisecond):
		}
	}
	if p, err := s.GetProvision(bg, id); err != nil || p.CleanupJobID != job.ID {
		finish()
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "skipped"}))
		return
	}
	failures, cerr := s.cleanup(ctx, id)
	finish()
	if cerr == nil && failures == 0 {
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "cleaned"}))
		_, _ = s.mutate(bg, id, systemActor, 0, false, "cleanup finished", func(tx *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
			if d.CleanupJobID != job.ID {
				return nil, nil
			}
			// A removal that joined after the last round gets a new job.
			if _, err := queueCleanup(tx, d, systemActor, func(sv apiv1.CloudServer) bool { return sv.State == apiv1.CloudServerDeleting }); err != nil || d.CleanupJobID != job.ID {
				return nil, err
			}
			d.Cleanup = "done"
			return nil, nil
		})
		s.nudge()
		return
	}
	if parent.Err() != nil {
		return // shutdown: resumes after lease expiry
	}
	msg := fmt.Sprintf("%d servers could not be deleted", failures)
	if cerr != nil {
		msg = errorMessage(cerr)
	}
	final := IsPermanent(cerr)
	if final {
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "failed", "code": string(apiv1.CodeOf(cerr))}))
	} else {
		j, ferr := st.Fail(bg, job.ID, owner, msg, s.opts.Retry)
		if ferr != nil {
			return
		}
		final = j.State == store.JobFailed
	}
	if final {
		_, _ = s.mutate(bg, id, systemActor, 0, false, "cleanup failed", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
			if d.CleanupJobID == job.ID {
				d.Cleanup = "failed"
			}
			return []apiv1.Event{{Type: "cloud_provision.cleanup_failed", Actor: systemActor, Data: mustJSON(map[string]any{"error": msg})}}, nil
		})
		return
	}
	s.nudge()
}

func (s *Service) attempting(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[id] != nil
}

// cleanup handles every deleting server once and returns how many failed.
func (s *Service) cleanup(ctx context.Context, id string) (int, error) {
	bg := context.WithoutCancel(ctx)
	p, err := s.GetProvision(bg, id)
	if err != nil {
		return 0, err
	}
	a, err := s.account(bg, p.AccountID)
	if err != nil {
		return 0, err
	}
	pr, err := s.provider(a.Provider)
	if err != nil {
		return 0, err
	}
	cred, err := s.readCredential(a)
	if err != nil {
		return 0, err
	}
	failures, tried := 0, map[int]bool{}
	// Re-read each round: removals requested while this job runs join it.
	for {
		var next *apiv1.CloudServer
		for i := range p.Servers {
			if sv := p.Servers[i]; sv.State == apiv1.CloudServerDeleting && !tried[sv.Index] {
				next = &sv
				break
			}
		}
		if next == nil || ctx.Err() != nil {
			return failures, ctx.Err()
		}
		sv := *next
		tried[sv.Index] = true
		if err := s.deleteServer(ctx, p, sv, pr, cred); err != nil {
			failures++
			s.log.Info("delete cloud server failed", "provision", p.ID, "server", sv.Name, "err", errorMessage(err))
			_, _ = s.mutate(bg, p.ID, systemActor, 0, false, "server delete failed", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
				x := &d.Servers[sv.Index-1]
				x.ErrorCode, x.Error = apiv1.CodeOf(err), "delete failed: "+errorMessage(err)
				return nil, nil
			})
		}
		if p, err = s.GetProvision(bg, id); err != nil {
			return failures, err
		}
	}
}

// deleteServer revokes the server's pending node or unused invitation and
// deletes its instance. A node approved since the removal was requested
// keeps its server.
func (s *Service) deleteServer(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential) error {
	bg := context.WithoutCancel(ctx)
	nodeID := sv.NodeID
	if nodeID == "" && sv.InvitationID != "" {
		if inv, err := s.en.Invitation(bg, sv.InvitationID); err == nil {
			nodeID = inv.NodeID
			if inv.State == apiv1.InvitationActive {
				s.revokeInvitation(bg, inv.ID)
			}
		}
	}
	if nodeID != "" {
		n, err := s.en.GetNode(bg, nodeID)
		if err != nil && apiv1.CodeOf(err) != apiv1.CodeNotFound {
			return err
		}
		if err == nil {
			switch n.Membership {
			case apiv1.MembershipApproved:
				_, err := s.mutate(bg, p.ID, systemActor, 0, false, "server kept: node approved", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
					x := &d.Servers[sv.Index-1]
					x.State, x.NodeID, x.Fingerprint = apiv1.CloudServerEnrolled, n.ID, n.Fingerprint
					x.Error = "kept: the node was approved before cleanup ran"
					return nil, nil
				})
				return err
			case apiv1.MembershipPending:
				if _, err := s.en.Revoke(bg, systemActor, n.ID, n.Revision); err != nil {
					return err
				}
			}
		}
	}
	instanceID := sv.InstanceID
	if instanceID == "" {
		cctx, cancel := s.call(ctx)
		inst, err := pr.Find(cctx, cred, p.Region, serverToken(p.ID, sv))
		cancel()
		if err != nil {
			return err
		}
		if inst != nil {
			instanceID = inst.ID
		}
	}
	if instanceID != "" {
		cctx, cancel := s.call(ctx)
		err := pr.Delete(cctx, cred, p.Region, instanceID)
		cancel()
		if err != nil {
			return err
		}
	}
	_, err := s.mutate(bg, p.ID, systemActor, 0, false, "server deleted", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		x := &d.Servers[sv.Index-1]
		if x.State != apiv1.CloudServerDeleting {
			return nil, nil
		}
		x.State, x.InstanceID, x.ErrorCode, x.Error = apiv1.CloudServerDeleted, instanceID, "", ""
		return []apiv1.Event{{Type: "cloud_provision.server_deleted", Actor: systemActor,
			Data: mustJSON(map[string]any{"index": sv.Index, "instance_id": instanceID, "node_id": nodeID})}}, nil
	})
	return err
}
