package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/store"
)

// permanentError marks failures retrying cannot fix: host identity
// mismatch, untrusted package, rejected credentials, wrong platform.
type permanentError struct{ err error }

func (p *permanentError) Error() string { return p.err.Error() }
func (p *permanentError) Unwrap() error { return p.err }

func permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err}
}

func isPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// session is the input of one attempt for a driver.
type session struct {
	Target      *config.RemoteTarget
	Cred        *config.RemoteCredential
	Token       string // invitation token: never logged, never stored
	Name        string // node name ("" = host name)
	CallbackURL string
	Roles       []apiv1.Role
	Package     *signedPackage
	Now         func() time.Time
	Log         *slog.Logger
	// Progress reports a step; it fails once the enrollment was canceled.
	Progress func(state apiv1.RemoteState, step string) error
	// Verified records the host identity that matched the pin.
	Verified func(hostKey string)
}

// outcome is what a driver reports after delivering the invitation.
type outcome struct {
	// Fingerprint is the node key the host reported ("" if unknown).
	Fingerprint string
	// Cleanup is "done" or "failed" for files placed on the host, "" if
	// nothing was placed.
	Cleanup string
}

// driver connects to one kind of target, verifies its identity against
// Target.HostKey before sending anything secret, installs when needed and
// has the agent enroll with Token. It must remove anything it placed on the
// host before returning, also when ctx is canceled.
type driver interface {
	run(ctx context.Context, s *session) (outcome, error)
}

func (s *Service) worker(ctx context.Context, n int) {
	owner := fmt.Sprintf("remote_enroll/%d", n)
	for {
		st := s.src.Store()
		// Workers above the live concurrency idle (card ST2 pool resize).
		if st != nil && n < s.concurrency() {
			job, err := st.Claim(ctx, owner, s.opts.Lease, JobType)
			if err != nil && ctx.Err() == nil {
				s.log.Warn("claim remote enrollment job", "err", err)
			}
			if job != nil {
				s.process(ctx, st, owner, *job)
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

// process runs one attempt of a claimed job and records its result on the
// job and the enrollment.
func (s *Service) process(parent context.Context, st *store.Store, owner string, job store.Job) {
	var p struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(job.Payload, &p)
	bg := context.WithoutCancel(parent)
	e, err := s.Get(bg, p.ID)
	if err != nil || e.JobID != job.ID || e.State.Terminal() {
		// Stale job (enrollment gone, retried under a new job, or done).
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "skipped"}))
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	s.mu.Lock()
	s.running[e.ID] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, e.ID)
		s.mu.Unlock()
	}()
	// Heartbeat; a lost lease (job canceled or recovered) stops the attempt.
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		t := time.NewTicker(s.opts.Lease / 3)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := st.Heartbeat(bg, job.ID, owner, s.opts.Lease); err != nil {
					s.log.Info("remote enrollment lost its job lease; stopping attempt", "id", e.ID, "err", err)
					cancel()
					return
				}
			}
		}
	}()
	res := s.attempt(ctx, e, job)
	cancel()
	<-hbDone

	switch {
	case res.canceled || errors.Is(res.err, errCanceled):
		s.cleanupCanceled(bg, e.ID, res.cleanup)
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "canceled"}))
	case res.err == nil:
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "enrolled", "node_id": res.nodeID}))
	case isPermanent(res.err) || parent.Err() == nil && job.Attempts >= job.MaxAttempts:
		s.finishFailed(bg, e.ID, res)
		_ = st.Complete(bg, job.ID, owner, mustJSON(map[string]string{"outcome": "failed", "code": string(apiv1.CodeOf(res.err))}))
	default:
		if parent.Err() != nil {
			// Controller shutdown: leave the job leased; lease expiry or
			// RecoverJobs on the next start runs it again.
			_, _ = s.mutate(bg, e.ID, systemActor, 0, "remote enrollment interrupted by shutdown", func(d *apiv1.RemoteEnrollment) error {
				d.State, d.Step, d.Cleanup = apiv1.RemoteQueued, "interrupted by controller shutdown; will resume", res.cleanup
				return nil
			})
			return
		}
		msg := errorMessage(res.err)
		j, ferr := st.Fail(bg, job.ID, owner, msg, s.opts.Retry)
		if ferr != nil {
			s.log.Warn("record remote enrollment failure", "id", e.ID, "err", ferr)
			return
		}
		_, _ = s.mutate(bg, e.ID, systemActor, 0, "remote enrollment attempt failed", func(d *apiv1.RemoteEnrollment) error {
			d.State = apiv1.RemoteQueued
			d.Step = fmt.Sprintf("attempt %d of %d failed; retrying", j.Attempts, j.MaxAttempts)
			d.ErrorCode, d.Error, d.Cleanup = apiv1.CodeOf(res.err), msg, res.cleanup
			return nil
		})
		s.nudge()
	}
}

type attemptResult struct {
	err      error
	canceled bool
	nodeID   string
	cleanup  string
}

func errorMessage(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error()
}

func (s *Service) finishFailed(ctx context.Context, id string, res attemptResult) {
	msg := errorMessage(res.err)
	code := apiv1.CodeOf(res.err)
	_, err := s.mutate(ctx, id, systemActor, 0, "remote enrollment failed", func(d *apiv1.RemoteEnrollment) error {
		d.State, d.Step = apiv1.RemoteFailed, "failed"
		d.ErrorCode, d.Error, d.Cleanup = code, msg, res.cleanup
		return nil
	}, apiv1.Event{Type: "remote_enroll.failed", Data: mustJSON(map[string]any{"code": code, "permanent": isPermanent(res.err)})})
	if err != nil && !errors.Is(err, errCanceled) {
		s.log.Warn("record remote enrollment failure", "id", id, "err", err)
	}
}

// attempt runs one try: verify the package, issue a fresh invitation, let
// the driver deliver it, then confirm the callback.
func (s *Service) attempt(ctx context.Context, e apiv1.RemoteEnrollment, job store.Job) (res attemptResult) {
	t, cred, ok, cerr := s.target(ctx, e.Target)
	if !ok {
		return attemptResult{err: permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "target %q is no longer configured", e.Target))}
	}
	if cerr != nil {
		return attemptResult{err: cerr}
	}
	live := s.conf()
	log := s.log.With("remote_enrollment", e.ID, "target", t.Name, "transport", t.Transport)
	progress := func(state apiv1.RemoteState, step string, events ...apiv1.Event) error {
		_, err := s.mutate(context.WithoutCancel(ctx), e.ID, systemActor, 0, "remote enrollment: "+step, func(d *apiv1.RemoteEnrollment) error {
			d.State, d.Step = state, step
			return nil
		}, events...)
		return err
	}
	if _, err := s.mutate(context.WithoutCancel(ctx), e.ID, systemActor, 0, "remote enrollment attempt started", func(d *apiv1.RemoteEnrollment) error {
		d.State, d.Step = apiv1.RemoteConnecting, fmt.Sprintf("attempt %d of %d", job.Attempts, job.MaxAttempts)
		d.Attempts++
		d.ErrorCode, d.Error = "", ""
		return nil
	}); err != nil {
		return attemptResult{err: err}
	}

	var pkg *signedPackage
	if t.Transport != apiv1.RemoteAgent {
		var err error
		if pkg, err = verifyPackage(live.PackageDir, t.Package, s.trustedKeys()); err != nil {
			return attemptResult{err: err}
		}
		if _, err := s.mutate(context.WithoutCancel(ctx), e.ID, systemActor, 0, "package signature verified", func(d *apiv1.RemoteEnrollment) error {
			d.Package = pkg.doc()
			return nil
		}); err != nil {
			return attemptResult{err: err}
		}
	}
	if cred != nil {
		if err := checkCredentialFiles(cred); err != nil {
			return attemptResult{err: err}
		}
	}

	// A fresh single-use invitation per attempt; the previous one, if
	// unused, is withdrawn first.
	s.revokeInvitation(ctx, e.InvitationID)
	inv, err := s.en.CreateInvitation(ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: e.CreatedBy}, apiv1.InvitationRequest{
		Schema: apiv1.SchemaInvitationRequest, Label: "remote:" + t.Name, ExpiresIn: int64(invitationTTL / time.Second),
	})
	if err != nil {
		return attemptResult{err: err}
	}
	if _, err := s.mutate(context.WithoutCancel(ctx), e.ID, systemActor, 0, "invitation issued", func(d *apiv1.RemoteEnrollment) error {
		d.InvitationID = inv.ID
		return nil
	}); err != nil {
		s.revokeInvitation(context.WithoutCancel(ctx), inv.ID)
		return attemptResult{err: err}
	}

	sess := &session{
		Target: t, Cred: cred, Token: inv.Token, Name: e.Name, CallbackURL: live.CallbackURL,
		Roles: targetRoles(t), Package: pkg, Now: s.opts.Now, Log: log,
		Progress: func(state apiv1.RemoteState, step string) error { return progress(state, step) },
		Verified: func(hostKey string) {
			_, _ = s.mutate(context.WithoutCancel(ctx), e.ID, systemActor, 0, "host identity verified", func(d *apiv1.RemoteEnrollment) error {
				d.HostKey = hostKey
				return nil
			}, apiv1.Event{Type: "remote_enroll.host_verified", Data: mustJSON(map[string]any{"host_key": hostKey})})
		},
	}
	out, derr := s.drivers[t.Transport].run(ctx, sess)
	res.cleanup = out.Cleanup
	if derr != nil {
		log.Info("remote enrollment attempt failed", "err", derr)
		if isHostKeyMismatch(derr) {
			s.audit(ctx, e.ID, "remote_enroll.host_key_mismatch", map[string]any{"target": t.Name, "pinned": t.HostKey})
		}
	}

	// The host may have enrolled even if the driver saw an error (lost
	// response, already-enrolled retry): the invitation tells.
	nodeID := ""
	if derr == nil {
		if err := progress(apiv1.RemoteEnrolling, "waiting for the agent to call back"); err != nil {
			s.revokeInvitation(context.WithoutCancel(ctx), inv.ID)
			return attemptResult{err: err, cleanup: res.cleanup}
		}
		nodeID, err = s.waitCallback(ctx, inv.ID, s.opts.CallbackWait)
	} else {
		nodeID, err = s.waitCallback(context.WithoutCancel(ctx), inv.ID, 0)
	}
	if nodeID == "" {
		s.revokeInvitation(context.WithoutCancel(ctx), inv.ID)
		if derr == nil {
			derr = err
			if derr == nil {
				derr = apiv1.NewError(apiv1.CodeUnavailable, "the host reported success but the agent did not call back with its invitation")
			}
		}
		if ctx.Err() != nil && !isPermanent(derr) {
			// Distinguish operator cancel from shutdown in process.
			if cur, gerr := s.Get(context.WithoutCancel(ctx), e.ID); gerr == nil && cur.State == apiv1.RemoteCanceled {
				return attemptResult{canceled: true, cleanup: res.cleanup}
			}
		}
		if res.cleanup == "" {
			res.cleanup = "done"
		}
		return attemptResult{err: derr, cleanup: res.cleanup}
	}

	// Callback received: confirm the identity that enrolled.
	node, err := s.en.GetNode(context.WithoutCancel(ctx), nodeID)
	if err != nil {
		return attemptResult{err: err, cleanup: res.cleanup}
	}
	var mismatch string
	switch {
	case out.Fingerprint != "" && out.Fingerprint != node.Fingerprint:
		mismatch = "the node key that enrolled differs from the key the host reported"
	case t.Transport == apiv1.RemoteAgent && apiv1.NormalizeFingerprint(t.HostKey) != node.Fingerprint:
		mismatch = "the node key that enrolled differs from the pinned agent key"
	}
	if mismatch != "" {
		if node.Membership == apiv1.MembershipPending {
			_, _ = s.en.Revoke(context.WithoutCancel(ctx), systemActor, node.ID, node.Revision)
		}
		s.audit(ctx, e.ID, "remote_enroll.identity_mismatch", map[string]any{"node_id": node.ID, "target": t.Name})
		return attemptResult{err: permanent(apiv1.Errorf(apiv1.CodePermissionDenied, "%s; node %s was revoked", mismatch, node.ID)), cleanup: res.cleanup}
	}
	if res.cleanup == "" {
		res.cleanup = "done"
	}
	_, err = s.mutate(context.WithoutCancel(ctx), e.ID, systemActor, 0, "agent enrolled; awaiting approval", func(d *apiv1.RemoteEnrollment) error {
		d.State, d.Step = apiv1.RemoteAwaitingApproval, "agent enrolled; approve the node with its fingerprint"
		d.NodeID, d.Fingerprint, d.Cleanup = node.ID, node.Fingerprint, res.cleanup
		d.ErrorCode, d.Error = "", ""
		return nil
	}, apiv1.Event{Type: "remote_enroll.callback", Data: mustJSON(map[string]any{"node_id": node.ID, "fingerprint": node.Fingerprint})})
	if errors.Is(err, errCanceled) {
		return attemptResult{canceled: true, cleanup: res.cleanup}
	}
	return attemptResult{err: err, nodeID: node.ID, cleanup: res.cleanup}
}

// waitCallback polls the invitation until a node used it or wait elapses
// (0: check once).
func (s *Service) waitCallback(ctx context.Context, invID string, wait time.Duration) (string, error) {
	deadline := time.Now().Add(wait)
	for {
		inv, err := s.en.Invitation(context.WithoutCancel(ctx), invID)
		if err == nil && inv.NodeID != "" {
			return inv.NodeID, nil
		}
		if wait <= 0 || time.Now().After(deadline) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (s *Service) revokeInvitation(ctx context.Context, id string) {
	if id == "" {
		return
	}
	if _, err := s.en.RevokeInvitation(context.WithoutCancel(ctx), systemActor, id); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		s.log.Warn("revoke remote enrollment invitation", "invitation", id, "err", err)
	}
}

// cleanupCanceled withdraws what a canceled enrollment left behind: the
// unused invitation, or the pending node if the agent already called back.
// remote is the driver's cleanup result for files on the host ("" if none).
func (s *Service) cleanupCanceled(ctx context.Context, id, remote string) {
	e, err := s.Get(ctx, id)
	if err != nil || e.State != apiv1.RemoteCanceled {
		return
	}
	cleanup := "done"
	if remote == "failed" {
		cleanup = "failed"
	}
	if e.InvitationID != "" {
		inv, err := s.en.Invitation(ctx, e.InvitationID)
		switch {
		case err != nil:
			cleanup = "failed"
		case inv.NodeID != "":
			if n, err := s.en.GetNode(ctx, inv.NodeID); err == nil && n.Membership == apiv1.MembershipPending {
				if _, err := s.en.Revoke(ctx, systemActor, n.ID, n.Revision); err != nil {
					cleanup = "failed"
				}
			}
		case inv.State == apiv1.InvitationActive:
			if _, err := s.en.RevokeInvitation(ctx, systemActor, inv.ID); err != nil {
				cleanup = "failed"
			}
		}
	}
	st, err := s.store()
	if err != nil {
		return
	}
	_ = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceRemoteEnrollment, id)
		if err != nil {
			return err
		}
		cur, err := decode(res)
		if err != nil || cur.State != apiv1.RemoteCanceled || cur.Cleanup == cleanup {
			return err
		}
		cur.Cleanup, cur.UpdatedAt, cur.Revision = cleanup, tx.Now(), 0
		_, err = tx.Update(apiv1.ResourceRemoteEnrollment, id, res.Revision, mustJSON(cur), store.Change{
			Actor: systemActor, Summary: "canceled enrollment cleaned up", EventData: mustJSON(map[string]any{"cleanup": cleanup}),
		})
		return err
	})
}

func (s *Service) audit(ctx context.Context, id, typ string, data map[string]any) {
	st, err := s.store()
	if err != nil {
		return
	}
	ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: systemActor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceRemoteEnrollment, ID: id}, Data: mustJSON(data)}
	if _, err := st.Append(context.WithoutCancel(ctx), ev); err != nil {
		s.log.Error("audit write failed", "type", typ, "err", err)
	}
}

// hostKeyMismatch is returned by drivers when the host identity differs
// from the pin. It is permanent and audited.
type hostKeyMismatch struct{ got string }

func (h *hostKeyMismatch) Error() string {
	return "host identity does not match the pinned host_key (got " + h.got + "); not sending credentials or invitation"
}

func isHostKeyMismatch(err error) bool {
	var h *hostKeyMismatch
	return errors.As(err, &h)
}

func mismatchError(got string) error {
	return permanent(apiv1.Wrap(apiv1.CodePermissionDenied, &hostKeyMismatch{got: got}, (&hostKeyMismatch{got: got}).Error()))
}
