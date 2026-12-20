package ops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/store"
)

// Job types this package owns.
const (
	JobAction = "ops.action" // run one automated node action
	JobEmail  = "ops.email"  // send one notification email to one user
)

// Control is the part of control.Service the evaluator and the action
// worker use.
type Control interface {
	HealthFor(nodes []apiv1.NodeIdentity) []apiv1.NodeHealth
	SetMaintenance(ctx context.Context, actor apiv1.Actor, id string, expected uint64, m apiv1.NodeMaintenance) (apiv1.NodeIdentity, error)
	SetDelivery(ctx context.Context, actor apiv1.Actor, id string, expected uint64, d apiv1.NodeDelivery) (apiv1.NodeIdentity, error)
	// RequestNodeAction queues an agent-side action (card 37b) for node id;
	// CodeFailedPrecondition when the node cannot run it.
	RequestNodeAction(ctx context.Context, actor apiv1.Actor, id, ruleID string, a apiv1.NodeAction) (apiv1.NodeActionRecord, error)
}

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Control provides node health and node actions (required to run).
	Control Control
	// Links returns every directional link's current health (telemetry).
	// nil: link conditions never match.
	Links func() ([]apiv1.LinkHealth, error)
	// SMTP enables email (controller.smtp); Mailer overrides it (tests).
	SMTP   *config.SMTP
	Mailer Mailer
	// LiveSMTP returns the current controller.smtp from the runtime
	// settings (card ST2; nil result: email off). It replaces SMTP.
	LiveSMTP func() *config.SMTP
	// Secrets decrypts the smtp.password stored credential.
	Secrets SecretReader
	// ConsoleURL is the console's base URL put into emails ("" = none).
	ConsoleURL string
	// LiveConsoleURL, when set, replaces ConsoleURL (card ST5: the public
	// URL may change at run time).
	LiveConsoleURL func() string
	// Interval is the evaluation period (default 30s).
	Interval time.Duration
	// Poll is how often idle workers look for jobs (default 1s).
	Poll time.Duration
	Now  func() time.Time
	// Changed is called after automation changed nodes, so snapshots are
	// rebuilt (control.Service.Notify). Optional.
	Changed func()
}

// Defaults.
const (
	DefaultInterval = 30 * time.Second
	// Retention of resolved alerts, decided approvals and notifications.
	Retention = 90 * 24 * time.Hour
	maxRules  = 200
	jobLease  = 6 * time.Minute
)

var automationActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "automation"}

// track is one rule target's evaluation state.
type track struct {
	n, clear int // consecutive matching / clear samples
	open     bool
	alertID  string
	tries    int       // actions since the alert opened
	until    time.Time // cooldown end
}

// Service is the controller's operations service (lifecycle
// "controller.ops").
type Service struct {
	src    auth.StoreSource
	opts   Options
	log    *slog.Logger
	mailer Mailer
	owner  string

	evalMu sync.Mutex // serializes Evaluate and dry runs against tracks
	mu     sync.Mutex // guards the fields below
	// started is when the service began evaluating: overdue heartbeats
	// are measured from no earlier than this (restart grace).
	started     time.Time
	loaded      bool
	tracks      map[string]map[string]*track // rule ID -> target key -> state
	ruleActs    map[string][]time.Time       // rule ID -> actions in the last hour
	clusterActs []time.Time
	emails      []time.Time
	rateNoted   map[string]time.Time // rule ID -> last automation.rate_limited event
	lastPrune   time.Time

	wake chan struct{}
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.Poll <= 0 {
		opts.Poll = time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Service{src: src, opts: opts, log: opts.Logger, mailer: opts.Mailer, wake: make(chan struct{}, 1)}
	if s.mailer == nil && opts.SMTP != nil && opts.LiveSMTP == nil {
		s.mailer = &SMTPMailer{Config: *opts.SMTP}
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	s.owner = "ops-" + hex.EncodeToString(b[:])
	return s
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.ops" }

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func (s *Service) store() (*store.Store, error) {
	select {
	case <-s.src.Ready():
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

// EmailConfigured reports whether email delivery is possible.
func (s *Service) EmailConfigured() bool { return s.mail() != nil }

// SecretReader decrypts a stored credential of kind (internal/secrets).
type SecretReader interface {
	Read(ctx context.Context, id, kind string) ([]byte, error)
}

// mail returns the mailer for the current settings (nil: email off).
func (s *Service) mail() Mailer {
	if s.mailer != nil {
		return s.mailer
	}
	if s.opts.LiveSMTP != nil {
		if c := s.opts.LiveSMTP(); c != nil {
			return &SMTPMailer{Config: *c, Secrets: s.opts.Secrets}
		}
	}
	return nil
}

// Start marks the evaluation start (restart grace for overdue
// heartbeats). Run calls it; tests driving Evaluate directly may too.
func (s *Service) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started.IsZero() {
		s.started = s.now()
	}
}

// Run evaluates every Interval and works ops jobs until ctx ends.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	s.Start()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); s.work(ctx) }()
	t := time.NewTicker(s.opts.Interval)
	defer t.Stop()
	for {
		if err := s.Evaluate(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("automation evaluation failed; will retry", "err", err)
		}
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case <-t.C:
		}
	}
}

// poke wakes the job worker.
func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// work claims and runs ops jobs one at a time.
func (s *Service) work(ctx context.Context) {
	for ctx.Err() == nil {
		ran, err := s.WorkOnce(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Warn("ops job worker", "err", err)
		}
		if ran {
			continue
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-time.After(s.opts.Poll):
		}
	}
}

// WorkOnce runs at most one runnable ops job and reports whether it did.
func (s *Service) WorkOnce(ctx context.Context) (bool, error) {
	st, err := s.store()
	if err != nil {
		return false, err
	}
	j, err := st.Claim(ctx, s.owner, jobLease, JobAction, JobEmail)
	if err != nil || j == nil {
		return false, err
	}
	switch j.Type {
	case JobAction:
		s.runAction(ctx, st, *j)
	case JobEmail:
		s.runEmail(ctx, st, *j)
	}
	return true, nil
}

// event builds an audit event emitted by this package.
func event(typ string, actor apiv1.Actor, subject apiv1.Subject, data map[string]any) apiv1.Event {
	ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor, Subject: subject}
	if data != nil {
		ev.Data, _ = json.Marshal(data)
	}
	return ev
}

func appendEvent(tx *store.Tx, typ string, actor apiv1.Actor, subject apiv1.Subject, data map[string]any) error {
	_, err := tx.Append(event(typ, actor, subject, data))
	return err
}

// clip shortens s to at most n bytes on a rune boundary and drops control
// characters (texts end up in emails and audit data).
func clip(s string, n int) string { return clipText(s, n, false) }

// clipBody is clip keeping line breaks (notification and email bodies).
func clipBody(s string, n int) string { return clipText(s, n, true) }

func clipText(s string, n int, newlines bool) string {
	s = strings.Map(func(r rune) rune {
		if (r < 0x20 && !(newlines && r == '\n')) || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n]
}

func utf8Start(b byte) bool { return b&0xc0 != 0x80 }

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// listAll visits every live resource of kind in ID order.
func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) error) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			if err := fn(res); err != nil {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// pruneWindow drops times older than an hour.
func pruneWindow(ts []time.Time, now time.Time) []time.Time {
	cut := now.Add(-time.Hour)
	i := 0
	for i < len(ts) && !ts[i].After(cut) {
		i++
	}
	return ts[i:]
}
