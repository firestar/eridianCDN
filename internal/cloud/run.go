package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

func (s *Service) worker(ctx context.Context, n int) {
	owner := fmt.Sprintf("cloud/%d", n)
	for {
		// Shutting down: claim nothing more (a job released by an
		// interrupted attempt must stay queued for the next start).
		if ctx.Err() != nil {
			return
		}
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
		// Controller shutdown: hand the job back without spending the
		// attempt (card B7: with the last attempt in flight, recovery used
		// to fail the job while the provision still said "will resume").
		// If the release fails, lease expiry / RecoverJobs resumes it.
		if err := st.Release(bg, job.ID, owner, "interrupted by controller shutdown"); err != nil {
			s.log.Warn("release interrupted provisioning job", "id", id, "err", err)
		}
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

// attempt creates every server not created yet, then brings each up
// (card PD2): waits until it runs, dials it over SSH/WinRM, installs
// Eridian, enrolls it over its control listener, approves it per the
// provision's policy and revokes its bootstrap credential. Nothing on the
// new servers ever connects to the controller.
func (s *Service) attempt(ctx context.Context, p apiv1.CloudProvision, job store.Job) error {
	bg := context.WithoutCancel(ctx)
	if _, err := s.mutate(bg, p.ID, systemActor, 0, true, "provisioning attempt started", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		d.State, d.Step = apiv1.CloudRunning, "creating servers; the controller dials each to install and enroll it"
		d.Attempts++
		d.ErrorCode, d.Error = "", ""
		return nil, nil
	}); err != nil {
		return err
	}
	if err := s.requireInstaller(); err != nil {
		return Permanent(err)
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
	var sources []string
	for _, sv := range p.Servers {
		if sv.State != apiv1.CloudServerPending && sv.State != apiv1.CloudServerCreating {
			continue
		}
		if sources == nil {
			if sources, err = s.egressSources(ctx); err != nil {
				return err
			}
		}
		if err := s.createServer(ctx, p, sv, pr, cred, sources); err != nil {
			return err
		}
	}
	return s.bringUpAll(ctx, p.ID, pr, cred)
}

// requireInstaller refuses provisioning on a controller that cannot dial
// servers (no installer or reach service wired).
func (s *Service) requireInstaller() error {
	if s.opts.Installer == nil || s.opts.Reach == nil || s.opts.ControllerCA == nil {
		return precondition("no_installer", "this controller cannot install new servers (no SSH/WinRM installer or reach service)")
	}
	return nil
}

// createServer makes the server's one-time bootstrap credential and
// creates its instance. The credential is kept (BootstrapDir) before the
// create call, so a retry after a crash finds the instance by its
// idempotency token and can still log in.
func (s *Service) createServer(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential, sources []string) error {
	bg := context.WithoutCancel(ctx)
	token := serverToken(p.ID, sv)
	if sv.State == apiv1.CloudServerCreating {
		if _, ok := s.vault.get(token); ok {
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
	sec, ok := s.vault.get(token)
	if !ok {
		if sec, err = newBootSecret(sv.Name); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "make the bootstrap credential")
		}
		if err := s.vault.put(token, sec); err != nil {
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "keep the bootstrap credential")
		}
	}
	boot, err := sec.bootstrap(sv.Name, p.Roles, sources, hostKeyMode(pr) == apiv1.HostKeyGenerated)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "bootstrap credential")
	}
	if _, err := s.mutate(bg, p.ID, systemActor, 0, true, "server bootstrap credential made", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		x := &d.Servers[sv.Index-1]
		x.State, x.Bootstrap, x.Step, x.ErrorCode, x.Error = apiv1.CloudServerCreating, apiv1.BootstrapActive, "creating the instance", "", ""
		return nil, nil
	}); err != nil {
		return err
	}
	cctx, cancel := s.call(ctx)
	inst, err := pr.Create(cctx, cred, CreateRequest{
		Token: token, Name: sv.Name, Region: p.Region, Image: p.Image, Size: p.Size, Network: p.Network, DiskGiB: p.DiskGiB,
		Tags:      map[string]string{"eridian-provision": p.ID, "eridian-server": sv.Name, "eridian-account": p.AccountID},
		Bootstrap: boot, Control: ControlAccess{Sources: sources, ControlPort: s.controlPort()}, Web: p.OpenWeb,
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
		x.InstanceID = inst.ID
		if inst.Address != "" {
			x.Address = inst.Address
		}
		x.Transport = TransportSSH
		if inst.OS == "windows" {
			x.Transport = TransportWinRM
		}
		if x.BootStartedAt == nil {
			now := tx.Now()
			x.BootStartedAt = &now
		}
		if x.State == apiv1.CloudServerCreating {
			x.State, x.Step = apiv1.CloudServerBooting, "waiting for the instance to run"
		}
		return []apiv1.Event{{Type: "cloud_provision.server_created", Actor: systemActor,
			Data: mustJSON(map[string]any{"index": index, "instance_id": inst.ID})}}, nil
	})
	if err == nil && s.isCanceled(ctx, id) {
		return errCanceled
	}
	return err
}

// maxBringUps bounds servers of one provision brought up at once.
const maxBringUps = 8

// bringUpAll brings every server that is on its way up the rest of the
// way, at most maxBringUps at once. A server that fails is marked failed
// with the reason; the provision then fails (its servers that did not
// enroll are deleted by finishFailed's cleanup).
func (s *Service) bringUpAll(ctx context.Context, id string, pr Provider, cred Credential) error {
	bg := context.WithoutCancel(ctx)
	p, err := s.GetProvision(bg, id)
	if err != nil {
		return err
	}
	if p.State == apiv1.CloudCanceled {
		return errCanceled
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxBringUps)
	for _, sv := range p.Servers {
		switch {
		case sv.State.InFlight():
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-sem }()
				if err := s.bringUp(ctx, p, sv, pr, cred); err != nil && ctx.Err() == nil && !errors.Is(err, errCanceled) {
					s.failServer(bg, p, sv, err)
				}
			}()
		case sv.State == apiv1.CloudServerEnrolled || sv.State == apiv1.CloudServerApproved:
			if sv.Bootstrap == apiv1.BootstrapActive {
				s.revokeBootstrap(ctx, p, sv, pr, cred)
			}
			if sv.Setup == "" && sv.NodeID != "" && needsSetup(p.Placement, p.Shares) {
				s.applySetup(bg, p, sv)
			}
		}
	}
	wg.Wait()
	if s.isCanceled(bg, id) {
		return errCanceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if p, err = s.GetProvision(bg, id); err != nil {
		return err
	}
	failed, first := 0, ""
	for _, sv := range p.Servers {
		switch {
		case sv.State == apiv1.CloudServerFailed:
			failed++
			if first == "" {
				first = sv.Name + ": " + sv.Error
			}
		case sv.State.InFlight():
			// Interrupted (lost lease): the next attempt resumes it.
			return apiv1.Errorf(apiv1.CodeUnavailable, "server %s is still being brought up", sv.Name)
		}
	}
	if failed > 0 {
		return Permanent(apiv1.Errorf(apiv1.CodeUnavailable, "%d of %d servers did not enroll (%s)", failed, p.Quantity, first))
	}
	step := "servers enrolled; approve each node with its fingerprint"
	if p.Approval == apiv1.CloudApprovalAuto {
		step = "servers enrolled and approved; release delivery when ready"
	}
	_, err = s.mutate(bg, id, systemActor, 0, true, "every server enrolled", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		d.State, d.Step = apiv1.CloudAwaitingApproval, step
		return nil, nil
	})
	return err
}

// setServer updates server index of provision id and returns it.
func (s *Service) setServer(ctx context.Context, id string, index int, summary string, fn func(x *apiv1.CloudServer) []apiv1.Event) (apiv1.CloudServer, error) {
	var out apiv1.CloudServer
	_, err := s.mutate(context.WithoutCancel(ctx), id, systemActor, 0, true, summary, func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		x := &d.Servers[index-1]
		evs := fn(x)
		out = *x
		return evs, nil
	})
	return out, err
}

// step records what the controller does with a server now.
func (s *Service) step(ctx context.Context, id string, index int, text string) {
	_, _ = s.setServer(ctx, id, index, "server step", func(x *apiv1.CloudServer) []apiv1.Event {
		x.Step = text
		return nil
	})
}

// failServer marks a server failed with the reason (and audits a host
// identity mismatch).
func (s *Service) failServer(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, cause error) {
	msg := errorMessage(cause)
	code := apiv1.CodeOf(cause)
	if code == apiv1.CodeInternal && !IsPermanent(cause) {
		code = apiv1.CodeUnavailable
	}
	s.log.Info("cloud server failed", "provision", p.ID, "server", sv.Name, "err", msg)
	_, err := s.setServer(ctx, p.ID, sv.Index, "server failed", func(x *apiv1.CloudServer) []apiv1.Event {
		x.State, x.ErrorCode, x.Error = apiv1.CloudServerFailed, code, msg
		data := map[string]any{"index": sv.Index, "code": code, "error": msg}
		typ := "cloud_provision.server_failed"
		if IsHostKeyMismatch(cause) {
			typ = "cloud_provision.host_key_mismatch"
		}
		return []apiv1.Event{{Type: typ, Data: mustJSON(data)}}
	})
	if err != nil && !errors.Is(err, errCanceled) {
		s.log.Warn("record cloud server failure", "provision", p.ID, "server", sv.Name, "err", err)
	}
}

// deadline is when sv must have enrolled (controller.cloud.enroll_timeout
// from its creation).
func (s *Service) deadline(sv apiv1.CloudServer) time.Time {
	if sv.BootStartedAt == nil {
		return s.now().Add(s.enrollTimeout())
	}
	return sv.BootStartedAt.Add(s.enrollTimeout())
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// bringUp takes one server from booting to enrolled, resuming at its
// recorded state.
func (s *Service) bringUp(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential) error {
	token := serverToken(p.ID, sv)
	sec, ok := s.vault.get(token)
	if !ok && sv.State != apiv1.CloudServerEnrolling {
		return Permanent(precondition("bootstrap_lost",
			"the server's one-time bootstrap credential is gone (controller data directory lost); retry the provision to replace the server"))
	}
	var err error
	if sv.State == apiv1.CloudServerBooting {
		if sv, err = s.waitRunning(ctx, p, sv, pr, cred); err != nil {
			return err
		}
	}
	if sv.State == apiv1.CloudServerConnecting {
		if sv, err = s.connect(ctx, p, sv, pr, cred, sec); err != nil {
			return err
		}
	}
	if sv.State == apiv1.CloudServerInstalling {
		if sv, err = s.install(ctx, p, sv, sec); err != nil {
			return err
		}
	}
	if sv.State == apiv1.CloudServerEnrolling {
		if sv, err = s.enrollServer(ctx, p, sv); err != nil {
			return err
		}
	}
	if sv.State != apiv1.CloudServerEnrolled {
		return nil
	}
	s.advertise(ctx, p, sv)
	if p.OpenWeb && slices.Contains(p.Roles, apiv1.RoleEdge) && s.opts.WebListeners != nil {
		// open_web redirects 443 to 7443: turn that HTTPS listener on and
		// make redirects and Alt-Svc name the public port.
		actor := apiv1.Actor{Kind: apiv1.ActorUser, ID: p.CreatedBy}
		if err := s.opts.WebListeners(context.WithoutCancel(ctx), actor, sv.NodeID); err != nil {
			s.log.Warn("turn on the new server's HTTPS listener", "provision", p.ID, "node", sv.NodeID, "err", errorMessage(err))
		}
	}
	if needsSetup(p.Placement, p.Shares) && s.opts.Setup != nil {
		s.applySetup(context.WithoutCancel(ctx), p, sv)
	}
	if p.Approval == apiv1.CloudApprovalAuto {
		s.autoApprove(ctx, p, sv)
	}
	s.revokeBootstrap(ctx, p, sv, pr, cred)
	return nil
}

// adminTarget is how the controller reaches sv with its bootstrap
// credential.
func adminTarget(sv apiv1.CloudServer, sec *bootSecret) InstallTarget {
	port := SSHPort
	if sv.Transport == TransportWinRM {
		port = WinRMPort
	}
	t := InstallTarget{Transport: sv.Transport, Address: net.JoinHostPort(sv.Address, strconv.Itoa(port)), HostKey: sv.HostKey, User: BootstrapUser}
	if t.Transport == "" {
		t.Transport = TransportSSH
	}
	if sec != nil {
		t.SSHKey, t.Password = sec.SSHKey, sec.WinRMPassword
	}
	return t
}

// waitRunning polls the provider until the instance runs with an address.
func (s *Service) waitRunning(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential) (apiv1.CloudServer, error) {
	for {
		if s.now().After(s.deadline(sv)) {
			return sv, Permanent(apiv1.Errorf(apiv1.CodeDeadlineExceeded, "the instance did not start within %s", s.enrollTimeout()))
		}
		cctx, cancel := s.call(ctx)
		inst, err := pr.Get(cctx, cred, p.Region, sv.InstanceID)
		cancel()
		switch {
		case err != nil:
			// Status reads are best effort; the deadline bounds the wait.
			s.log.Debug("read cloud instance", "provision", p.ID, "instance", sv.InstanceID, "err", errorMessage(err))
		case inst == nil || inst.State == InstanceTerminated || inst.State == InstanceFailed:
			return sv, Permanent(apiv1.NewError(apiv1.CodeUnavailable, "the instance stopped before the controller could install it"))
		case inst.State == InstanceRunning && inst.Address != "":
			public := "private"
			if ip, err := netip.ParseAddr(inst.Address); err == nil && apiv1.PublicPrefix(netip.PrefixFrom(ip, ip.BitLen())) {
				public = "public"
			}
			return s.setServer(ctx, p.ID, sv.Index, "server running", func(x *apiv1.CloudServer) []apiv1.Event {
				x.Address, x.State = inst.Address, apiv1.CloudServerConnecting
				x.Step = fmt.Sprintf("running at %s (%s); the controller dials it", inst.Address, public)
				if inst.OS == "windows" {
					x.Transport = TransportWinRM
				}
				return nil
			})
		}
		if err := sleep(ctx, s.opts.BootPoll); err != nil {
			return sv, err
		}
	}
}

// connect is the dial test and host identity pin (card PD2 guardrail):
// the controller opens SSH/WinRM to the server until it answers or
// cloud.reach_timeout passes, then pins the identity the server
// presented: the controller-made WinRM certificate, the SSH host key the
// server printed on its console (adapters with HostKeyReader), else the
// key seen first (recorded as first_use).
func (s *Service) connect(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential, sec *bootSecret) (apiv1.CloudServer, error) {
	t := adminTarget(sv, sec)
	t.HostKey = ""
	limit := s.reachTimeout()
	deadline := s.now().Add(limit)
	// v49: with a controller-made host key (generated mode) the pin is
	// known before the first connection. sshd may answer with the image's
	// own key until the first-boot script replaced it, so another key is
	// waited out (credentials are never sent to it) and only reported as
	// a mismatch when the deadline passes.
	want := ""
	if t.Transport != TransportWinRM && hostKeyMode(pr) == apiv1.HostKeyGenerated {
		if sec == nil || sec.HostKeyFP == "" {
			return sv, Permanent(precondition("bootstrap_lost", "the server's controller-made host key is gone; retry the provision to replace the server"))
		}
		want = sec.HostKeyFP
	}
	var seen, other string
	var last error
	for {
		pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		seen, last = s.opts.Installer.Probe(pctx, t)
		cancel()
		if last == nil && seen != "" && (want == "" || seen == want) {
			break
		}
		if last == nil && seen != "" {
			other = seen
		}
		if ctx.Err() != nil {
			return sv, ctx.Err()
		}
		if s.now().After(deadline) {
			if other != "" {
				s.log.Warn("server presented another SSH host key than the controller-made one; not connecting",
					"provision", p.ID, "server", sv.Name, "host_key", other, "want", want)
				return sv, Permanent(&HostKeyMismatch{Got: other, Want: want})
			}
			why := "no answer"
			if last != nil {
				why = errorMessage(last)
			}
			if t.Transport != TransportWinRM && s.neverBooted(ctx, p, sv, pr, cred) {
				return sv, Permanent(precondition("not_booted",
					"the server did not finish booting within %s: the controller could not reach %s (%s) (%s) and the server's console shows no host keys "+
						"from its first-boot script. The image may not start on this size (too little memory: try one with at least 1 GiB) "+
						"or its cloud-init failed. The server is deleted", limit, t.Address, t.Transport, why))
			}
			return sv, Permanent(precondition("unreachable",
				"the controller could not reach %s (%s) within %s: %s. The managed firewall opens it only to the controller's egress address %s; "+
					"check that address (Settings > Cloud provisioning) and that the network gives the server an address the controller can route to. "+
					"The server is deleted", t.Address, t.Transport, limit, why, strings.Join(s.Egress().Addresses, ", ")))
		}
		if err := sleep(ctx, s.opts.BootPoll); err != nil {
			return sv, err
		}
	}
	pin, source := seen, apiv1.HostKeyFirstUse
	switch {
	case t.Transport == TransportWinRM:
		pin, source = sec.winrmPin(), apiv1.HostKeyGenerated
		if seen != pin {
			return sv, Permanent(&HostKeyMismatch{Got: seen, Want: pin})
		}
	case want != "":
		pin, source = want, apiv1.HostKeyGenerated
	default:
		if hr, ok := pr.(HostKeyReader); ok {
			s.step(ctx, p.ID, sv.Index, "reading the host keys the server printed on its console")
			for {
				cctx, cancel := s.call(ctx)
				keys, err := hr.HostKeys(cctx, cred, p.Region, sv.InstanceID)
				cancel()
				if err == nil && len(keys) > 0 {
					if !slices.Contains(keys, seen) {
						return sv, Permanent(&HostKeyMismatch{Got: seen, Want: strings.Join(keys, " or ")})
					}
					source = apiv1.HostKeyConsole
					break
				}
				if err != nil {
					s.log.Debug("read console host keys", "provision", p.ID, "instance", sv.InstanceID, "err", errorMessage(err))
				}
				if s.now().After(deadline) {
					s.log.Warn("server did not publish its host keys on the console; trusting the first key seen",
						"provision", p.ID, "server", sv.Name, "host_key", seen)
					break
				}
				if err := sleep(ctx, s.opts.BootPoll); err != nil {
					return sv, err
				}
			}
		}
	}
	return s.setServer(ctx, p.ID, sv.Index, "server host identity pinned", func(x *apiv1.CloudServer) []apiv1.Event {
		x.HostKey, x.HostKeySource, x.State = pin, source, apiv1.CloudServerInstalling
		x.Step = "connected; installing Eridian"
		return []apiv1.Event{{Type: "cloud_provision.host_key_pinned",
			Data: mustJSON(map[string]any{"index": sv.Index, "host_key": pin, "source": source, "transport": t.Transport})}}
	})
}

// neverBooted reports whether the adapter can read the server's console
// neverBooted reports whether the adapter can read the server's console
// and its first-boot script has not printed host keys there: the OS did
// not come up (an image that cannot boot on the size, a boot loop), so
// an unreachable SSH port is not a firewall problem. False when the
// console cannot be read.
func (s *Service) neverBooted(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential) bool {
	hr, ok := pr.(HostKeyReader)
	if !ok {
		return false
	}
	cctx, cancel := s.call(ctx)
	defer cancel()
	keys, err := hr.HostKeys(cctx, cred, p.Region, sv.InstanceID)
	return err == nil && len(keys) == 0
}

// installAttempts bounds install retries of one server per attempt.
const installAttempts = 3

// install copies the package, installs it with a control listener and
// records the node key the installed node reports.
func (s *Service) install(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, sec *bootSecret) (apiv1.CloudServer, error) {
	ca, err := s.opts.ControllerCA()
	if err != nil {
		return sv, err
	}
	ictx, cancel := context.WithDeadline(ctx, s.deadline(sv))
	defer cancel()
	req := InstallRequest{Target: adminTarget(sv, sec), Name: sv.Name, Roles: p.Roles,
		ControlListen: ":" + strconv.Itoa(s.controlPort()), ControllerCA: ca, Package: s.packageResolver(),
		Progress: func(step string) { s.step(ctx, p.ID, sv.Index, step) }}
	if p.OpenWeb && slices.Contains(p.Roles, apiv1.RoleEdge) {
		// Card PD5: the firewall opens 80/443; the server redirects them
		// to the unprivileged edge listeners.
		req.WebRedirect = &WebRedirect{HTTPPort: EdgeHTTPPort, HTTPSPort: EdgeHTTPSPort}
	}
	var res InstallResult
	for n := 1; ; n++ {
		res, err = s.opts.Installer.Install(ictx, req)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return sv, ctx.Err()
		}
		if ictx.Err() != nil {
			return sv, Permanent(apiv1.Errorf(apiv1.CodeDeadlineExceeded, "installing did not finish within %s: %s", s.enrollTimeout(), errorMessage(err)))
		}
		if IsPermanent(err) || IsHostKeyMismatch(err) || n >= installAttempts {
			return sv, Permanent(err)
		}
		s.step(ctx, p.ID, sv.Index, fmt.Sprintf("install attempt %d failed (%s); retrying", n, errorMessage(err)))
		if err := sleep(ictx, s.opts.BootPoll); err != nil {
			return sv, err
		}
	}
	fp := apiv1.NormalizeFingerprint(res.Fingerprint)
	if fp == "" {
		return sv, Permanent(apiv1.NewError(apiv1.CodeUnavailable, "the installed node did not report its key fingerprint"))
	}
	addr := res.ControlAddress
	if addr == "" {
		addr = net.JoinHostPort(sv.Address, strconv.Itoa(s.controlPort()))
	}
	return s.setServer(ctx, p.ID, sv.Index, "server installed", func(x *apiv1.CloudServer) []apiv1.Event {
		x.Fingerprint, x.ControlAddress, x.State = fp, addr, apiv1.CloudServerEnrolling
		x.HostFirewall = res.HostFirewall
		x.Step = "installed; the controller dials the control listener at " + addr
		return []apiv1.Event{{Type: "cloud_provision.server_installed",
			Data: mustJSON(map[string]any{"index": sv.Index, "fingerprint": fp, "os": res.Platform.OS, "arch": res.Platform.Arch})}}
	})
}

// enrollServer has the reach service dial the server's control listener,
// pinned to the node key the install reported, until the node enrolled
// over that connection (card PD1).
func (s *Service) enrollServer(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer) (apiv1.CloudServer, error) {
	actor := apiv1.Actor{Kind: apiv1.ActorUser, ID: p.CreatedBy}
	id := sv.ReachEnrollmentID
	if id == "" {
		host, _, _ := net.SplitHostPort(sv.ControlAddress)
		public := false
		if ip, err := netip.ParseAddr(host); err == nil {
			public = apiv1.PublicPrefix(netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()))
		}
		e, err := s.opts.Reach.CreateEnrollment(context.WithoutCancel(ctx), actor, apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll,
			Address: sv.ControlAddress, Public: public, HostKey: sv.Fingerprint, Name: sv.Name})
		var ae *apiv1.Error
		switch {
		case err == nil:
			id = e.ID
		case apiv1.CodeOf(err) == apiv1.CodeAlreadyExists && errors.As(err, &ae) && ae.Details["id"] != "":
			id = ae.Details["id"]
		default:
			return sv, err
		}
		if sv, err = s.setServer(ctx, p.ID, sv.Index, "server enrollment started", func(x *apiv1.CloudServer) []apiv1.Event {
			x.ReachEnrollmentID = id
			return nil
		}); err != nil {
			return sv, err
		}
	}
	for {
		e, err := s.opts.Reach.Enrollment(context.WithoutCancel(ctx), id)
		if err != nil {
			return sv, err
		}
		switch e.State {
		case apiv1.ReachEnrollEnrolled:
			if e.Fingerprint != sv.Fingerprint {
				return sv, Permanent(apiv1.Errorf(apiv1.CodePermissionDenied, "the node that enrolled has key %s, not the installed %s", e.Fingerprint, sv.Fingerprint))
			}
			return s.setServer(ctx, p.ID, sv.Index, "server enrolled", func(x *apiv1.CloudServer) []apiv1.Event {
				x.State, x.NodeID, x.InvitationID, x.ErrorCode, x.Error = apiv1.CloudServerEnrolled, e.NodeID, e.InvitationID, "", ""
				x.Step = "enrolled over the controller's connection"
				return []apiv1.Event{{Type: "cloud_provision.server_enrolled",
					Data: mustJSON(map[string]any{"index": sv.Index, "node_id": e.NodeID, "fingerprint": e.Fingerprint})}}
			})
		case apiv1.ReachEnrollCancelled, apiv1.ReachEnrollExpired:
			return sv, Permanent(apiv1.Errorf(apiv1.CodeCanceled, "the enrollment %s was %s", id, e.State))
		}
		if s.now().After(s.deadline(sv)) {
			_, _ = s.opts.Reach.CancelEnrollment(context.WithoutCancel(ctx), actor, id)
			why := e.Dial.LastError
			if why == "" {
				why = "no answer"
			}
			return sv, Permanent(apiv1.Errorf(apiv1.CodeDeadlineExceeded, "the node at %s did not enroll within %s: %s", sv.ControlAddress, s.enrollTimeout(), why))
		}
		if err := sleep(ctx, s.opts.BootPoll); err != nil {
			return sv, err
		}
	}
}

// rolePorts are the role listeners new servers advertise publicly. The
// peer listener (7401) runs on agents and, card PD3 gap 2, on lookups
// without the agent role (reversed links from LAN edges).
var rolePorts = []struct {
	roles []apiv1.Role
	reach apiv1.ReachRole
	port  int
}{
	{[]apiv1.Role{apiv1.RoleAgent, apiv1.RoleLookup}, apiv1.ReachRolePeer, 7401},
	{[]apiv1.Role{apiv1.RoleLookup}, apiv1.ReachRoleLookupHTTP, 7402},
	{[]apiv1.Role{apiv1.RoleEdge}, apiv1.ReachRoleEdgeHTTP, 7403},
}

// advertise records the node's reach: controller_dials at the control
// address, plus its role ports at the same address, public when the
// address is. A server whose nameserver switch is on through its
// placement or the cluster default also gets reach role dns at port 53
// (contract v48 section 12.1): the glue address and the port checks then
// come from an explicit entry, not from the edge/lookup fallback.
func (s *Service) advertise(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer) {
	if sv.NodeID == "" {
		return
	}
	addrs, ok := reachAddresses(p.Roles, p.OpenWeb, s.nameserverPlanned(ctx, p.Placement), sv.ControlAddress)
	if !ok {
		return
	}
	actor := apiv1.Actor{Kind: apiv1.ActorUser, ID: p.CreatedBy}
	if err := s.opts.Reach.SetAddresses(context.WithoutCancel(ctx), actor, sv.NodeID, addrs); err != nil {
		s.log.Warn("record the new server's addresses", "provision", p.ID, "node", sv.NodeID, "err", errorMessage(err))
	}
}

// reachAddresses is the reach record of a new server with roles at
// control (host:port): the control address and each role listener on the
// same host, public when the host is. open_web servers are reached on
// public 80 and 443, which the VM redirects to the edge listeners.
// nameserver adds role dns at port 53 on the same host.
func reachAddresses(roles []apiv1.Role, openWeb, nameserver bool, control string) ([]apiv1.ReachAddress, bool) {
	host, _, err := net.SplitHostPort(control)
	if err != nil {
		return nil, false
	}
	public := false
	if ip, err := netip.ParseAddr(host); err == nil {
		public = apiv1.PublicPrefix(netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()))
	}
	set := func(role apiv1.ReachRole, addr string) apiv1.ReachAddress {
		if public {
			return apiv1.ReachAddress{Role: role, Public: addr}
		}
		return apiv1.ReachAddress{Role: role, LAN: addr}
	}
	addrs := []apiv1.ReachAddress{set(apiv1.ReachRoleControl, control)}
	for _, rp := range rolePorts {
		if slices.ContainsFunc(rp.roles, func(r apiv1.Role) bool { return slices.Contains(roles, r) }) {
			port := rp.port
			if rp.reach == apiv1.ReachRoleEdgeHTTP && openWeb && public {
				port = 80 // card PD5: open_web redirects public 80 to edge.listen
			}
			addrs = append(addrs, set(rp.reach, net.JoinHostPort(host, strconv.Itoa(port))))
		}
	}
	// open_web also redirects public 443 to the HTTPS listener
	// (CloudWebListeners). Without this the node's guess names the
	// internal port, which the firewall never opens, so route tests and
	// previews dialled it and timed out.
	if openWeb && public && slices.Contains(roles, apiv1.RoleEdge) {
		addrs = append(addrs, set(apiv1.ReachRoleEdgeHTTPS, net.JoinHostPort(host, "443")))
	}
	if nameserver {
		addrs = append(addrs, set(apiv1.ReachRoleDNS, net.JoinHostPort(host, strconv.Itoa(apiv1.NameserverPort))))
	}
	return addrs, true
}

// autoApprove approves the node with the fingerprint the controller
// verified end to end (approval policy auto). Delivery stays held.
func (s *Service) autoApprove(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer) {
	bg := context.WithoutCancel(ctx)
	n, err := s.en.GetNode(bg, sv.NodeID)
	if err != nil || n.Membership != apiv1.MembershipPending {
		return
	}
	if n.Fingerprint != sv.Fingerprint {
		s.log.Warn("not approving: the node key differs from the installed one", "provision", p.ID, "node", n.ID)
		return
	}
	if _, err := s.en.Approve(bg, apiv1.Actor{Kind: apiv1.ActorUser, ID: p.CreatedBy}, n.ID, n.Revision, n.Fingerprint); err != nil {
		s.log.Warn("auto-approve cloud server", "provision", p.ID, "node", n.ID, "err", errorMessage(err))
		return
	}
	_, _ = s.setServer(ctx, p.ID, sv.Index, "server approved by policy", func(x *apiv1.CloudServer) []apiv1.Event {
		return []apiv1.Event{{Type: "cloud_provision.server_approved",
			Data: mustJSON(map[string]any{"index": sv.Index, "node_id": n.ID, "fingerprint": n.Fingerprint, "policy": apiv1.CloudApprovalAuto})}}
	})
}

// revokeBootstrap removes the bootstrap access from an enrolled server
// and forgets its credential; providers that can also clear the
// first-boot data from the instance metadata do.
func (s *Service) revokeBootstrap(ctx context.Context, p apiv1.CloudProvision, sv apiv1.CloudServer, pr Provider, cred Credential) {
	token := serverToken(p.ID, sv)
	sec, ok := s.vault.get(token)
	state, msg := apiv1.BootstrapRevoked, ""
	if ok {
		// v49: a controller-made host key was in the first-boot data; the
		// server makes its own before the bootstrap access goes.
		if sv.HostKeySource == apiv1.HostKeyGenerated && sv.Transport != TransportWinRM && sv.HostKeyRotation != apiv1.HostKeyReplaced {
			old := sv.HostKey
			fp, rerr := s.rotateHostKey(ctx, sv, sec)
			if ctx.Err() != nil {
				return
			}
			if rerr == nil {
				sv.HostKey, sv.HostKeyRotation = fp, apiv1.HostKeyReplaced
				_, _ = s.setServer(ctx, p.ID, sv.Index, "server host key replaced", func(x *apiv1.CloudServer) []apiv1.Event {
					x.HostKey, x.HostKeyRotation = fp, apiv1.HostKeyReplaced
					return []apiv1.Event{{Type: "cloud_provision.host_key_replaced",
						Data: mustJSON(map[string]any{"index": sv.Index, "host_key": fp, "previous": old})}}
				})
			} else {
				why := "replacing the controller-made SSH host key failed: " + errorMessage(rerr)
				s.log.Warn("replace cloud server host key", "provision", p.ID, "server", sv.Name, "err", errorMessage(rerr))
				_, _ = s.setServer(ctx, p.ID, sv.Index, "server host key replacement failed", func(x *apiv1.CloudServer) []apiv1.Event {
					x.HostKeyRotation, x.Error = apiv1.HostKeyReplaceFailed, why
					return []apiv1.Event{{Type: "cloud_provision.host_key_replace_failed", Data: mustJSON(map[string]any{"index": sv.Index})}}
				})
			}
		}
		rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err := s.opts.Installer.Revoke(rctx, adminTarget(sv, sec))
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			state, msg = apiv1.BootstrapRevokeFailed, "removing the bootstrap access failed: "+errorMessage(err)
		}
	}
	if bc, ok := pr.(BootstrapClearer); ok && state == apiv1.BootstrapRevoked {
		cctx, cancel := s.call(ctx)
		if err := bc.ClearBootstrap(cctx, cred, p.Region, sv.InstanceID); err != nil {
			s.log.Info("clear first-boot data", "provision", p.ID, "instance", sv.InstanceID, "err", errorMessage(err))
		}
		cancel()
	}
	if state == apiv1.BootstrapRevoked {
		s.vault.drop(token)
	}
	_, _ = s.setServer(ctx, p.ID, sv.Index, "server bootstrap "+state, func(x *apiv1.CloudServer) []apiv1.Event {
		x.Bootstrap = state
		if msg != "" {
			x.Error = msg
		}
		return []apiv1.Event{{Type: "cloud_provision.bootstrap_" + state, Data: mustJSON(map[string]any{"index": sv.Index})}}
	})
}

// rotateHostKey has the server replace its controller-made SSH host key
// with one it makes itself (v49), then verifies the new key: the server
// reports it over the connection pinned to the old key, and a fresh
// probe must present exactly that key. Anything else (another key: a
// man in the middle or a failed reload) is an error and nothing is
// pinned.
func (s *Service) rotateHostKey(ctx context.Context, sv apiv1.CloudServer, sec *bootSecret) (string, error) {
	rot, ok := s.opts.Installer.(HostKeyRotator)
	if !ok {
		return "", apiv1.NewError(apiv1.CodeFailedPrecondition, "this controller's installer cannot replace SSH host keys")
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	fp, err := rot.RotateHostKey(rctx, adminTarget(sv, sec))
	if err != nil {
		return "", err
	}
	if !hostKeyRe.MatchString(fp) || fp == sv.HostKey {
		return "", apiv1.NewError(apiv1.CodeUnavailable, "the server reported no new host key")
	}
	t := adminTarget(sv, sec)
	t.HostKey = ""
	var seen string
	for i := 0; i < 5; i++ {
		pctx, pcancel := context.WithTimeout(rctx, 20*time.Second)
		seen, err = s.opts.Installer.Probe(pctx, t)
		pcancel()
		if err == nil && seen == fp {
			return fp, nil
		}
		if err == nil && seen != sv.HostKey {
			break // neither the old nor the reported key: do not wait
		}
		if serr := sleep(rctx, s.opts.BootPoll); serr != nil {
			return "", serr
		}
	}
	if err != nil {
		return "", err
	}
	return "", &HostKeyMismatch{Got: seen, Want: fp}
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
			if parent.Err() != nil {
				_ = st.Release(bg, job.ID, owner, "interrupted by controller shutdown")
			}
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
		// Shutdown: back to the queue without spending the attempt (B7).
		_ = st.Release(bg, job.ID, owner, "interrupted by controller shutdown")
		return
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
	// A reach enrollment still dialing is cancelled (its invitation is
	// revoked with it); one that enrolled names the node.
	if nodeID == "" && sv.ReachEnrollmentID != "" && s.opts.Reach != nil {
		if e, err := s.opts.Reach.Enrollment(bg, sv.ReachEnrollmentID); err == nil {
			nodeID = e.NodeID
			if e.State == apiv1.ReachEnrollDialing {
				if _, err := s.opts.Reach.CancelEnrollment(bg, apiv1.Actor{Kind: apiv1.ActorUser, ID: p.CreatedBy}, e.ID); err != nil &&
					apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
					return err
				}
			}
		}
	}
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
	s.vault.drop(serverToken(p.ID, sv))
	_, err := s.mutate(bg, p.ID, systemActor, 0, false, "server deleted", func(_ *store.Tx, d *apiv1.CloudProvision) ([]apiv1.Event, error) {
		x := &d.Servers[sv.Index-1]
		if x.State != apiv1.CloudServerDeleting {
			return nil, nil
		}
		x.State, x.InstanceID, x.ErrorCode, x.Error = apiv1.CloudServerDeleted, instanceID, "", ""
		ev := []apiv1.Event{{Type: "cloud_provision.server_deleted", Actor: systemActor,
			Data: mustJSON(map[string]any{"index": sv.Index, "instance_id": instanceID, "node_id": nodeID})}}
		if settleRemoved(d) {
			ev = append(ev, apiv1.Event{Type: "cloud_provision.canceled", Actor: systemActor,
				Data: mustJSON(map[string]any{"reason": "every server removed"})})
		}
		return ev, nil
	})
	return err
}

// settleRemoved ends a provision that waited for approval once its last
// server is gone (B8 follow-up, B9): with no server enrolled (stored
// enrolled covers pending, approved and rejected nodes) or still being
// deleted nothing is left to approve, so the provision is canceled (an
// operator removed every server) and may be retried. With servers left
// it stays awaiting_approval while a node waits for approval and reads
// completed (present) once every server left is approved. It runs when a
// server's delete finished (removal through the API, the console and MCP
// all end in deleteServer) and once at start for records an older
// controller left stuck (settleStuck).
func settleRemoved(d *apiv1.CloudProvision) bool {
	if d.State != apiv1.CloudAwaitingApproval {
		return false
	}
	for _, sv := range d.Servers {
		if sv.State == apiv1.CloudServerEnrolled || sv.State == apiv1.CloudServerDeleting {
			return false
		}
	}
	d.State, d.Step = apiv1.CloudCanceled, "every server removed"
	return true
}
