package remote

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// JobType is the durable job that runs remote enrollment attempts.
const JobType = "enroll.remote"

// Defaults for Options.
const (
	DefaultLease        = 2 * time.Minute
	DefaultPoll         = 2 * time.Second
	DefaultCallbackWait = 2 * time.Minute
	invitationTTL       = 15 * time.Minute
)

// systemActor performs worker-side writes.
var systemActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "remote_enroll"}

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Live returns the current controller.remote_enroll from the runtime
	// settings (card ST2). nil: the cfg given to New.
	Live func() *config.RemoteEnroll
	// Secrets decrypts stored credentials (kinds remote.*) targets name by
	// scred_ ID (card ST2). nil: only file credentials.
	Secrets SecretReader
	// Lease is the job lease; workers heartbeat at a third of it.
	Lease time.Duration
	// Poll is how often idle workers look for queued jobs (they are also
	// woken when an enrollment is created or retried).
	Poll time.Duration
	// CallbackWait bounds how long an attempt waits for the node to enroll
	// after the host reported success (over the controller's connection,
	// or with the invitation pushed to a LAN agent).
	CallbackWait time.Duration
	// Retry is the delay before a failed attempt runs again (0: the
	// store's exponential backoff, 1s doubling).
	Retry time.Duration
	// Now is the clock for TLS verification (tests).
	Now func() time.Time
}

// Reach is the controller-dialed enrollment API (reach.Service, card PD1)
// remote enrollment uses for ssh, winrm and remote agent targets (card
// PD4): the controller dials the installed node's control listener and
// the node enrolls over that connection.
type Reach interface {
	CreateEnrollment(ctx context.Context, actor apiv1.Actor, req apiv1.ReachEnroll) (apiv1.ReachEnrollment, error)
	Enrollment(ctx context.Context, id string) (apiv1.ReachEnrollment, error)
	CancelEnrollment(ctx context.Context, actor apiv1.Actor, id string) (apiv1.ReachEnrollment, error)
}

// Service runs Eridian-initiated enrollment on the controller
// (lifecycle "controller.remote_enroll"): the operator API and a pool of
// workers that execute enroll.remote jobs.
type Service struct {
	src  auth.StoreSource
	en   *enroll.Service
	cfg  config.RemoteEnroll
	opts Options
	log  *slog.Logger
	keys []ed25519.PublicKey

	drivers map[apiv1.RemoteTransport]driver
	wake    chan struct{}

	mu      sync.Mutex
	running map[string]context.CancelFunc // enrollment ID -> attempt cancel
	reach   Reach
}

// SetReach attaches controller-dialed enrollment (the reach service is
// built after this one).
func (s *Service) SetReach(r Reach) {
	s.mu.Lock()
	s.reach = r
	s.mu.Unlock()
}

func (s *Service) reachService() Reach {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reach
}

// New returns a Service. cfg may be nil (no targets configured).
func New(src auth.StoreSource, en *enroll.Service, cfg *config.RemoteEnroll, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Lease <= 0 {
		opts.Lease = DefaultLease
	}
	if opts.Poll <= 0 {
		opts.Poll = DefaultPoll
	}
	if opts.CallbackWait <= 0 {
		opts.CallbackWait = DefaultCallbackWait
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Service{src: src, en: en, opts: opts, log: opts.Logger, wake: make(chan struct{}, 1), running: map[string]context.CancelFunc{}}
	if cfg != nil {
		s.cfg = *cfg
	}
	for _, k := range s.cfg.TrustedKeys {
		if pub, err := config.ParseTrustedKey(k); err == nil {
			s.keys = append(s.keys, pub)
		}
	}
	s.drivers = map[apiv1.RemoteTransport]driver{
		apiv1.RemoteAgent: &agentDriver{cert: en.ControllerCertificate, now: opts.Now},
		apiv1.RemoteSSH:   &sshDriver{},
		apiv1.RemoteWinRM: &winrmDriver{},
	}
	return s
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.remote_enroll" }

// SecretReader decrypts a stored credential of kind.
type SecretReader interface {
	Read(ctx context.Context, id, kind string) ([]byte, error)
}

// conf is the live controller.remote_enroll.
func (s *Service) conf() *config.RemoteEnroll {
	if s.opts.Live != nil {
		if c := s.opts.Live(); c != nil {
			return c
		}
	}
	return &s.cfg
}

// trustedKeys are the live package-signing keys.
func (s *Service) trustedKeys() []ed25519.PublicKey {
	if s.opts.Live == nil {
		return s.keys
	}
	var out []ed25519.PublicKey
	for _, k := range s.conf().TrustedKeys {
		if pub, err := config.ParseTrustedKey(k); err == nil {
			out = append(out, pub)
		}
	}
	return out
}

func (s *Service) concurrency() int {
	if c := s.conf().Concurrency; c > 0 {
		return min(c, config.MaxRemoteConcurrency)
	}
	return config.DefaultRemoteConcurrency
}

// target resolves a target and its credential: a file credential by name,
// or a stored credential (scred_...) decrypted now. Target.User overrides
// the credential's user.
func (s *Service) target(ctx context.Context, name string) (*config.RemoteTarget, *config.RemoteCredential, bool, error) {
	t, cred, ok := s.conf().Target(name)
	if !ok {
		return nil, nil, false, nil
	}
	if cred == nil && strings.HasPrefix(t.Credential, apiv1.PrefixStoredCredential+"_") {
		c, err := s.storedCredential(ctx, t)
		if err != nil {
			return t, nil, true, err
		}
		cred = c
	}
	if cred != nil && t.User != "" {
		c := *cred
		c.User = t.User
		cred = &c
	}
	return t, cred, true, nil
}

func (s *Service) storedCredential(ctx context.Context, t *config.RemoteTarget) (*config.RemoteCredential, error) {
	if s.opts.Secrets == nil {
		return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "stored credential %s cannot be read on this controller", t.Credential))
	}
	kinds := map[string]string{apiv1.CredentialKindRemoteSSHKey: config.CredSSHKey, apiv1.CredentialKindRemoteSSHPass: config.CredSSHPassword,
		apiv1.CredentialKindRemoteWinRMBasic: config.CredWinRMBasic}
	var lastErr error
	for _, kind := range apiv1.RemoteTargetCredentialKinds[string(t.Transport)] {
		b, err := s.opts.Secrets.Read(ctx, t.Credential, kind)
		if err != nil {
			lastErr = err
			continue
		}
		var m map[string]string
		if json.Unmarshal(b, &m) != nil {
			return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "stored credential %s is unreadable", t.Credential))
		}
		return &config.RemoteCredential{Name: t.Credential, Kind: kinds[kind], User: m["username"],
			KeyPEM: m["private_key"], Passphrase: m["passphrase"], Password: m["password"]}, nil
	}
	if lastErr == nil {
		lastErr = apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s targets cannot use stored credentials", t.Transport)
	}
	return nil, permanent(lastErr)
}

// Run waits for the store and the cluster CA, then runs workers until ctx
// ends. Attempts in flight are canceled on shutdown; their jobs are
// requeued by lease expiry (or store.RecoverJobs on the next start) and the
// next attempt cleans up and starts over.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	select {
	case <-s.en.Ready():
	case <-ctx.Done():
		return nil
	}
	// Sized for the maximum when settings are live: workers above the
	// current concurrency idle (card ST2 pool resize).
	n := config.MaxRemoteConcurrency
	if s.opts.Live == nil {
		n = s.concurrency()
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.worker(ctx, i)
		}()
	}
	wg.Wait()
	return nil
}

func (s *Service) nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) store() (*store.Store, error) {
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

// ---- documents ----

func decode(res store.Resource) (apiv1.RemoteEnrollment, error) {
	var e apiv1.RemoteEnrollment
	if err := json.Unmarshal(res.Data, &e); err != nil {
		return e, apiv1.Wrap(apiv1.CodeInternal, err, "decode remote enrollment")
	}
	e.Revision = res.Revision
	return e, nil
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// present derives approved/rejected from the node once the agent called
// back, so the document reflects the operator's approval decision.
func (s *Service) present(r *store.ReadTx, e apiv1.RemoteEnrollment) apiv1.RemoteEnrollment {
	if e.State != apiv1.RemoteAwaitingApproval || e.NodeID == "" {
		return e
	}
	res, err := r.Get(apiv1.ResourceNode, e.NodeID)
	if err != nil {
		return e
	}
	var n apiv1.NodeIdentity
	if json.Unmarshal(res.Data, &n) != nil {
		return e
	}
	switch n.Membership {
	case apiv1.MembershipApproved:
		e.State, e.Step = apiv1.RemoteApproved, "node approved"
	case apiv1.MembershipRevoked, apiv1.MembershipDecommissioned:
		e.State, e.Step = apiv1.RemoteRejected, "node "+string(n.Membership)
	}
	return e
}

// Targets lists the configured targets (no credentials).
func (s *Service) Targets() []apiv1.RemoteTarget {
	targets := s.conf().Targets
	out := make([]apiv1.RemoteTarget, 0, len(targets))
	for _, t := range targets {
		d := apiv1.RemoteTarget{
			Schema: apiv1.SchemaRemoteTarget, Name: t.Name, Transport: t.Transport, Address: t.Address,
			HostKey: t.HostKey, Credential: t.Credential, Package: t.Package, Roles: targetRoles(&t),
			Network: apiv1.RemoteLAN, ControlListen: t.ControlAddress(),
		}
		if t.Remote() {
			d.Network = apiv1.RemoteElsewhere
		}
		if t.Transport == apiv1.RemoteAgent {
			d.Roles = nil
		}
		if t.OS != "" {
			d.Platform = &apiv1.Platform{OS: t.OS, Arch: t.Arch}
		}
		out = append(out, d)
	}
	return out
}

func targetRoles(t *config.RemoteTarget) []apiv1.Role {
	if len(t.Roles) == 0 {
		return []apiv1.Role{apiv1.RoleAgent}
	}
	return t.Roles
}

func targetKey(name string) string { return "remote_enroll.target:" + name }

// Create starts an enrollment against a configured target. Only one
// enrollment per target runs at a time (conflict otherwise).
func (s *Service) Create(ctx context.Context, actor apiv1.Actor, req apiv1.RemoteEnrollmentRequest) (apiv1.RemoteEnrollment, error) {
	if err := req.Validate(); err != nil {
		return apiv1.RemoteEnrollment{}, err
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.RemoteEnrollment{}, apiv1.NewError(apiv1.CodePermissionDenied, "remote enrollments are started by users")
	}
	t, _, ok := s.conf().Target(req.Target)
	if !ok {
		return apiv1.RemoteEnrollment{}, apiv1.Errorf(apiv1.CodeNotFound, "no configured target %q (targets are listed in Settings > Remote enrollment, setting remote.targets)", req.Target).WithField("target")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.RemoteEnrollment{}, err
	}
	id := apiv1.NewID(apiv1.PrefixRemoteEnroll)
	var e apiv1.RemoteEnrollment
	err = st.Update(ctx, func(tx *store.Tx) error {
		now := tx.Now()
		job, err := tx.Enqueue(store.JobSpec{
			Type: JobType, Payload: mustJSON(map[string]string{"id": id}), MaxAttempts: req.Attempts(),
			DedupeKey: targetKey(t.Name), Actor: actor,
		})
		if err != nil {
			return err
		}
		if !jobFor(job, id) {
			return apiv1.Errorf(apiv1.CodeConflict, "an enrollment for target %s is already running", t.Name).
				WithDetail("job_id", job.ID)
		}
		e = apiv1.RemoteEnrollment{
			Schema: apiv1.SchemaRemoteEnrollment, ID: id, Target: t.Name, Transport: t.Transport, Address: t.Address,
			Name: req.Name, State: apiv1.RemoteQueued, Step: "queued", MaxAttempts: req.Attempts(), JobID: job.ID,
			CreatedBy: actor.ID, CreatedAt: now, UpdatedAt: now,
		}
		rev, err := tx.Create(apiv1.ResourceRemoteEnrollment, id, mustJSON(e), store.Change{
			Actor: actor, Summary: "remote enrollment started",
			EventData: mustJSON(map[string]any{"target": t.Name, "transport": t.Transport}),
		})
		e.Revision = rev.Number
		return err
	})
	if err != nil {
		return apiv1.RemoteEnrollment{}, err
	}
	s.nudge()
	return e, nil
}

func jobFor(j store.Job, id string) bool {
	var p struct {
		ID string `json:"id"`
	}
	return json.Unmarshal(j.Payload, &p) == nil && p.ID == id
}

// Get returns one enrollment.
func (s *Service) Get(ctx context.Context, id string) (e apiv1.RemoteEnrollment, err error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixRemoteEnroll); err != nil {
		return e, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return e, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceRemoteEnrollment, id)
		if err != nil {
			return err
		}
		if e, err = decode(res); err == nil {
			e = s.present(r, e)
		}
		return err
	})
	return e, err
}

// List pages enrollments by ID.
func (s *Service) List(ctx context.Context, after string, limit int) ([]apiv1.RemoteEnrollment, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.RemoteEnrollment
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.List(apiv1.ResourceRemoteEnrollment, after, limit)
		if err != nil {
			return err
		}
		for _, x := range res {
			e, err := decode(x)
			if err != nil {
				return err
			}
			out = append(out, s.present(r, e))
		}
		return nil
	})
	return out, err
}

// errCanceled stops worker writes once an operator canceled.
var errCanceled = errors.New("remote enrollment canceled")

// mutate applies fn to the current document and writes it. Worker writes
// (actor system) never overwrite a cancellation: they get errCanceled.
func (s *Service) mutate(ctx context.Context, id string, actor apiv1.Actor, expected uint64, summary string,
	fn func(e *apiv1.RemoteEnrollment) error, events ...apiv1.Event) (apiv1.RemoteEnrollment, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.RemoteEnrollment{}, err
	}
	var e apiv1.RemoteEnrollment
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceRemoteEnrollment, id)
		if err != nil {
			return err
		}
		if e, err = decode(res); err != nil {
			return err
		}
		if actor == systemActor && e.State == apiv1.RemoteCanceled {
			return errCanceled
		}
		if expected == 0 {
			expected = res.Revision
		} else if err := apiv1.CheckRevision(apiv1.ResourceRemoteEnrollment, id, expected, res.Revision); err != nil {
			return err
		}
		if err := fn(&e); err != nil {
			return err
		}
		e.UpdatedAt = tx.Now()
		e.Revision = 0
		rev, err := tx.Update(apiv1.ResourceRemoteEnrollment, id, expected, mustJSON(e), store.Change{
			Actor: actor, Summary: summary,
			EventData: mustJSON(map[string]any{"state": e.State, "target": e.Target}),
		})
		if err != nil {
			return err
		}
		e.Revision = rev.Number
		for _, ev := range events {
			ev.Source = apiv1.Source{Role: apiv1.RoleController}
			if ev.Actor.Kind == "" {
				ev.Actor = actor
			}
			ev.Subject = apiv1.Subject{Kind: apiv1.ResourceRemoteEnrollment, ID: id}
			if _, err := tx.Append(ev); err != nil {
				return err
			}
		}
		return nil
	})
	return e, err
}

// Cancel stops a running or queued enrollment. The worker removes uploaded
// files, revokes the unused invitation and, if the agent already called
// back, revokes the pending node so it can never be approved.
func (s *Service) Cancel(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.RemoteEnrollment, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixRemoteEnroll); err != nil {
		return apiv1.RemoteEnrollment{}, err.(*apiv1.Error).WithField("id")
	}
	e, err := s.mutate(ctx, id, actor, expected, "remote enrollment canceled", func(e *apiv1.RemoteEnrollment) error {
		if e.State.Terminal() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "enrollment is already %s", e.State).WithDetail("state", string(e.State))
		}
		e.State, e.Step = apiv1.RemoteCanceled, "canceled"
		return nil
	})
	if err != nil {
		return e, err
	}
	if st, err := s.store(); err == nil && e.JobID != "" {
		if err := st.Cancel(ctx, e.JobID, actor); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			s.log.Warn("cancel remote enrollment job", "id", id, "job", e.JobID, "err", err)
		}
	}
	s.mu.Lock()
	cancel := s.running[id]
	s.mu.Unlock()
	if cancel != nil {
		cancel() // the running attempt cleans up
	} else {
		// Nothing is running: clean up here.
		s.cleanupCanceled(context.WithoutCancel(ctx), id, "")
	}
	return s.Get(ctx, id)
}

// Retry starts a new run of attempts for a failed or canceled enrollment.
func (s *Service) Retry(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.RemoteEnrollment, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixRemoteEnroll); err != nil {
		return apiv1.RemoteEnrollment{}, err.(*apiv1.Error).WithField("id")
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.RemoteEnrollment{}, apiv1.NewError(apiv1.CodePermissionDenied, "remote enrollments are retried by users")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.RemoteEnrollment{}, err
	}
	var e apiv1.RemoteEnrollment
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceRemoteEnrollment, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceRemoteEnrollment, id, expected, res.Revision); err != nil {
			return err
		}
		if e, err = decode(res); err != nil {
			return err
		}
		if e.State != apiv1.RemoteFailed && e.State != apiv1.RemoteCanceled {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "only failed or canceled enrollments can be retried (state %s)", e.State).
				WithDetail("state", string(e.State))
		}
		if _, _, ok := s.conf().Target(e.Target); !ok {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "target %q is no longer configured", e.Target)
		}
		job, err := tx.Enqueue(store.JobSpec{
			Type: JobType, Payload: mustJSON(map[string]string{"id": id}), MaxAttempts: e.MaxAttempts,
			DedupeKey: targetKey(e.Target), Actor: actor,
		})
		if err != nil {
			return err
		}
		if !jobFor(job, id) {
			return apiv1.Errorf(apiv1.CodeConflict, "another enrollment for target %s is running", e.Target).WithDetail("job_id", job.ID)
		}
		e.State, e.Step, e.JobID = apiv1.RemoteQueued, "queued for retry", job.ID
		e.ErrorCode, e.Error, e.Cleanup = "", "", ""
		e.NodeID, e.Fingerprint = "", ""
		e.UpdatedAt = tx.Now()
		e.Revision = 0
		rev, err := tx.Update(apiv1.ResourceRemoteEnrollment, id, res.Revision, mustJSON(e), store.Change{
			Actor: actor, Summary: "remote enrollment retried", EventData: mustJSON(map[string]any{"target": e.Target}),
		})
		e.Revision = rev.Number
		return err
	})
	if err != nil {
		return apiv1.RemoteEnrollment{}, err
	}
	s.nudge()
	return e, nil
}
