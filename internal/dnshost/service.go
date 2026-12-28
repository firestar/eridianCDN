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
// Automatic nameserver names (contract v50: autonames.go, autorecords.go)
// give servers ns1, ns2, ... in the domain of setting
// dns.nameserver_domain and keep the names' addresses there.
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
// acmedns.Service): the provider-specific rules (TTL rounding, proxied,
// read-only sets, version checks before each write) live there.
type Providers interface {
	// ListRecordSets reads every set of zone (sorted, with versions).
	ListRecordSets(ctx context.Context, providerID, zone string) ([]apiv1.DNSRecordSet, error)
	// PreviewChanges checks a change set against the zone (never writes).
	PreviewChanges(ctx context.Context, providerID, zone string, cs apiv1.DNSChangeSet) (apiv1.DNSChangePreview, error)
	// ApplyChanges applies it in order; the first failure stops (its item
	// carries the error, later ones "aborted").
	ApplyChanges(ctx context.Context, providerID, zone string, cs apiv1.DNSChangeSet) (apiv1.DNSChangeResult, error)
	// ImportFromProvider reads the provider zone named domain converted
	// for a hosted domain (contract 5.1 warnings).
	ImportFromProvider(ctx context.Context, providerID, domain string) (sets []apiv1.DNSRecordSet, skipped, warnings []apiv1.DNSWarning, err error)
	// ReadRecordSet reads one set of zone with its owner and version (nil:
	// absent).
	ReadRecordSet(ctx context.Context, providerID, zone, name string, typ apiv1.RecordType) (*apiv1.DNSRecordSet, error)
	// WriteNameserverSet makes the A or AAAA set of a nameserver name
	// values (none: delete it) if it still has version ("": is absent).
	WriteNameserverSet(ctx context.Context, providerID, zone, name string, typ apiv1.RecordType, values []string, ttl int, version string) error
}

// ProviderFuncs adapts functions to Providers (controller wiring).
type ProviderFuncs struct {
	List    func(ctx context.Context, providerID, zone string) ([]apiv1.DNSRecordSet, error)
	Preview func(ctx context.Context, providerID, zone string, cs apiv1.DNSChangeSet) (apiv1.DNSChangePreview, error)
	Apply   func(ctx context.Context, providerID, zone string, cs apiv1.DNSChangeSet) (apiv1.DNSChangeResult, error)
	Import  func(ctx context.Context, providerID, domain string) ([]apiv1.DNSRecordSet, []apiv1.DNSWarning, []apiv1.DNSWarning, error)
	// Read and WriteNameserver keep nameserver names (contract v50); nil:
	// unavailable.
	Read            func(ctx context.Context, providerID, zone, name string, typ apiv1.RecordType) (*apiv1.DNSRecordSet, error)
	WriteNameserver func(ctx context.Context, providerID, zone, name string, typ apiv1.RecordType, values []string, ttl int, version string) error
}

func (p ProviderFuncs) ListRecordSets(ctx context.Context, id, zone string) ([]apiv1.DNSRecordSet, error) {
	return p.List(ctx, id, zone)
}

func (p ProviderFuncs) PreviewChanges(ctx context.Context, id, zone string, cs apiv1.DNSChangeSet) (apiv1.DNSChangePreview, error) {
	return p.Preview(ctx, id, zone, cs)
}

func (p ProviderFuncs) ApplyChanges(ctx context.Context, id, zone string, cs apiv1.DNSChangeSet) (apiv1.DNSChangeResult, error) {
	return p.Apply(ctx, id, zone, cs)
}

func (p ProviderFuncs) ImportFromProvider(ctx context.Context, id, domain string) ([]apiv1.DNSRecordSet, []apiv1.DNSWarning, []apiv1.DNSWarning, error) {
	return p.Import(ctx, id, domain)
}

var errNoNameserverRecords = apiv1.NewError(apiv1.CodeUnavailable, "nameserver records at DNS providers are not available in this build")

func (p ProviderFuncs) ReadRecordSet(ctx context.Context, id, zone, name string, typ apiv1.RecordType) (*apiv1.DNSRecordSet, error) {
	if p.Read == nil {
		return nil, errNoNameserverRecords
	}
	return p.Read(ctx, id, zone, name, typ)
}

func (p ProviderFuncs) WriteNameserverSet(ctx context.Context, id, zone, name string, typ apiv1.RecordType, values []string, ttl int, version string) error {
	if p.WriteNameserver == nil {
		return errNoNameserverRecords
	}
	return p.WriteNameserver(ctx, id, zone, name, typ, values, ttl, version)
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
	// AgentSettingsHistory reads the earlier versions of one settings
	// record (agentsettings.ReadHistory), so a rollback is checked like a
	// PUT of the version it restores; nil: rollbacks are not checked.
	AgentSettingsHistory func(r *store.ReadTx, id string) ([]apiv1.AgentSettings, error)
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
	// minutes); RecordGrace for a nameserver name's address records in
	// clash or error (5 minutes).
	DownGrace, StaleGrace, DelegationGrace, AddressGrace, RecordGrace time.Duration
}

// Service manages DNS domains.
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger
	kick chan struct{}
	// nameKick asks Run to check the automatic names (KickNames).
	nameKick chan struct{}

	writeMu  sync.Mutex // serializes content refreshes with each other
	recordMu sync.Mutex // one pass over nameserver records at a time

	mu        sync.Mutex
	nextCheck map[string]time.Time // delegation checks due, by domain
	since     map[string]time.Time // alert key -> condition first seen
	raised    map[string]bool      // alert keys raised by this process
	resolved  map[string]bool      // alert keys resolved once since start
	addrs     map[string]string    // node -> last seen glue addresses
	addrMoved map[string]time.Time // node -> when its addresses changed
	// Automatic names: what the last check and record pass saw, and the
	// backoff of names a provider refused.
	namesFP, recordsFP string
	recordsAt          time.Time
	nameRetries        map[string]nameRetry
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
	def(&opts.RecordGrace, 5*time.Minute)
	if opts.Resolver == nil {
		opts.Resolver = DefaultResolver()
	}
	return &Service{src: src, opts: opts, log: opts.Logger, kick: make(chan struct{}, 1), nameKick: make(chan struct{}, 1),
		nameRetries: map[string]nameRetry{},
		nextCheck:   map[string]time.Time{}, since: map[string]time.Time{}, raised: map[string]bool{},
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
// and checks the automatic nameserver names on KickNames, until ctx ends.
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
		for again := true; again; {
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
				again = false
			case <-s.kick:
				again = false
			case <-s.nameKick:
				if err := s.syncNames(ctx); err != nil && ctx.Err() == nil {
					s.log.Warn("nameserver names not brought up to date; retrying", "err", err)
				}
			}
		}
	}
}

// Step is one pass of Run (tests call it directly).
func (s *Service) Step(ctx context.Context) {
	if err := s.Refresh(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("DNS content refresh failed; retrying", "err", err)
	}
	if err := s.SyncNameRecords(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("nameserver address records not brought up to date; retrying", "err", err)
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
