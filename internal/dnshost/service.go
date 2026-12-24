// Package dnshost is the controller side of DNS domains (contract v48,
// docs/dns-contract.md): hosted domains (backend eridian) with their record
// sets, change sets with preview and apply, history and undo, zone file
// import and export, nameserver assignment, the registrar instructions and
// delegation check, the move check, domain and nameserver status and the
// DNS alerts. Domains are revisioned resources (dns_domain); records,
// history, content and checks live in the migration 15 tables. The zone
// content nameservers fetch (dns_zone_content) is rebuilt in the same
// transaction as every change; delivery is internal/control/dns.go.
//
// Provider domains (backend provider) are read and edited through
// Options.Providers (card D3); Eridian keeps no copy of their records.
//
// The controller is private: every DNS query here is outbound (UDP/TCP 53)
// and nothing listens.
package dnshost

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/store"
)

// Nodes is the control service's view of servers (control.Service).
type Nodes interface {
	Nameserver(id string) control.NameserverView
}

// Alerts is the ops inbox (ops.Service).
type Alerts interface {
	RaiseAlert(ctx context.Context, a apiv1.Alert) error
	ResolveAlert(ctx context.Context, key, reason string) error
}

// Providers reads and writes the record sets of provider domains (card D3,
// acmedns). Sets carry a Version; ApplyRecordChange re-reads the set and
// fails with revision_mismatch when ch.Version is set and stale.
type Providers interface {
	ListRecordSets(ctx context.Context, providerID, zone string) ([]apiv1.DNSRecordSet, error)
	ApplyRecordChange(ctx context.Context, providerID, zone string, ch apiv1.DNSChange) ([]apiv1.DNSWarning, error)
}

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time
	// Nodes reports nameservers and liveness (control.Service); nil: every
	// server unsupported.
	Nodes Nodes
	// Changed is called after every committed change (control.Notify) so
	// the nameservers' snapshots are rebuilt at once.
	Changed func()
	// Alerts receives the DNS alerts (nil: none).
	Alerts Alerts
	// Reach reads the reachability records (reach.Read): the public
	// addresses of role dns (else other roles) are the glue addresses.
	Reach func(r *store.ReadTx) (map[string]apiv1.NodeReach, error)
	// AgentSettings reads every group's and node's settings record
	// (agentsettings.Read): nameserver.* resolve like other node keys.
	AgentSettings func(r *store.ReadTx) (map[string]apiv1.AgentSettings, error)
	// Providers edits provider domains (card D3); nil: their records are
	// unavailable.
	Providers Providers
	// PortProblems are the port 53 check results of a server (card D5,
	// internal/dnsports); nil: none.
	PortProblems func(nodeID string) []string
	// Resolver makes the outbound DNS queries of the delegation and move
	// checks (nil: the system's).
	Resolver *Resolver
	// CheckEvery is the delegation check period (default 6h); CheckAfter
	// the delay after a nameserver change (default 10 minutes).
	CheckEvery, CheckAfter time.Duration
	// Tick is the period of alert evaluation and content refresh (default
	// one minute).
	Tick time.Duration
	// DownGrace, StaleGrace and DelegationGrace are how long a condition
	// lasts before its alert is raised (defaults 5 minutes, 10 minutes
	// and one hour); AddressGrace for a changed nameserver address (10
	// minutes).
	DownGrace, StaleGrace, DelegationGrace, AddressGrace time.Duration
}

// Service manages DNS domains.
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger
	kick chan struct{}

	writeMu sync.Mutex // serializes content refreshes with each other

	mu        sync.Mutex
	nextCheck map[string]time.Time // delegation checks due, by domain
	since     map[string]time.Time // alert key -> condition first seen
	raised    map[string]bool      // alert keys raised by this process
	resolved  map[string]bool      // alert keys resolved once since start
	addrs     map[string]string    // node -> last seen glue addresses
	addrMoved map[string]time.Time // node -> when its addresses changed
}

// New returns a Service.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&opts.CheckEvery, 6*time.Hour)
	def(&opts.CheckAfter, 10*time.Minute)
	def(&opts.Tick, time.Minute)
	def(&opts.DownGrace, 5*time.Minute)
	def(&opts.StaleGrace, 10*time.Minute)
	def(&opts.DelegationGrace, time.Hour)
	def(&opts.AddressGrace, 10*time.Minute)
	if opts.Resolver == nil {
		opts.Resolver = &Resolver{}
	}
	return &Service{src: src, opts: opts, log: opts.Logger, kick: make(chan struct{}, 1),
		nextCheck: map[string]time.Time{}, since: map[string]time.Time{}, raised: map[string]bool{},
		resolved: map[string]bool{}, addrs: map[string]string{}, addrMoved: map[string]time.Time{}}
}

// Name is the lifecycle service name.
func (s *Service) Name() string { return "controller.dns" }

// Kick asks Run for a refresh soon (control.Options.Rebuilt); never blocks.
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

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

func (s *Service) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

// Run refreshes derived content (nameserver names and glue addresses),
// evaluates alerts and runs due delegation checks every Tick and on Kick,
// until ctx ends.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	t := time.NewTicker(s.opts.Tick)
	defer t.Stop()
	for {
		s.Step(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-s.kick:
		}
	}
}

// Step is one pass of Run (tests call it directly).
func (s *Service) Step(ctx context.Context) {
	if err := s.Refresh(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("DNS content refresh failed; retrying", "err", err)
	}
	s.runDueChecks(ctx)
	if err := s.EvaluateAlerts(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("DNS alert evaluation failed; retrying", "err", err)
	}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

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

// dnsEvent is an audit event about domain id.
func dnsEvent(typ string, actor apiv1.Actor, id string, rev uint64, data any) apiv1.Event {
	return apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceDNSDomain, ID: id}, Revision: rev, Data: mustJSON(data)}
}
