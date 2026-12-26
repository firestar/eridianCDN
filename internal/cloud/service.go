package cloud

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Job types.
const (
	JobProvision = "cloud.provision"
	JobCleanup   = "cloud.cleanup"
)

// Defaults for Options.
const (
	DefaultLease       = 2 * time.Minute
	DefaultPoll        = 2 * time.Second
	DefaultBootPoll    = 5 * time.Second
	DefaultCallTimeout = time.Minute
	cleanupAttempts    = 10
	maxSecretFile      = 64 << 10
)

// systemActor performs worker-side writes.
var systemActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "cloud"}

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Live returns the current controller.cloud from the runtime settings
	// (card ST2; clustersettings.Service.Cloud). nil: the cfg given to New.
	Live func() *config.Cloud
	// Feed offers packages from the signed release feed (card ST2; nil:
	// custom packages only).
	Feed *ReleaseFeed
	// Providers are the compiled-in adapters (cards 31-33; fakes in
	// tests and fixtures).
	Providers []Provider
	// Lease is the job lease; workers heartbeat at a third of it.
	Lease time.Duration
	// Poll is how often idle workers look for queued jobs.
	Poll time.Duration
	// BootPoll is how often a running provision checks whether its
	// servers enrolled.
	BootPoll time.Duration
	// CallTimeout bounds one provider call.
	CallTimeout time.Duration
	// EnrollTimeout overrides controller.cloud.enroll_timeout (tests).
	EnrollTimeout time.Duration
	// Retry is the delay before a failed attempt runs again (0: the
	// store's exponential backoff).
	Retry time.Duration
	// Setup writes a provision's placement and share assignments to each
	// node when its server enrolls (card 34; nil: provisions asking for
	// either are refused).
	Setup NodeSetup
	// WebListeners turns on the HTTPS listener of an enrolled open_web
	// edge (node settings listen.edge_tls :7443 and
	// edge.public_https_port 443, keys already set are kept). Called on
	// every pass over the enrolled server: it must be idempotent. nil:
	// the operator sets them per server.
	WebListeners func(ctx context.Context, actor apiv1.Actor, nodeID string) error
	// Secrets stores credentials entered in the console (kinds
	// cloud.aws|azure|gcp are registered by New; nil: only config refs).
	Secrets *secrets.Service
	// Now is the clock for catalog and price caches (tests; nil: time.Now).
	Now func() time.Time
	// PriceTimeout bounds one background price fetch (default 5 minutes).
	PriceTimeout time.Duration
	// EstimatePriceWait is how long an estimate waits for prices that are
	// still loading before it reports price_loading (default 20 seconds).
	EstimatePriceWait time.Duration

	// Card PD2: the controller dials new servers itself.
	// Installer reaches them over SSH/WinRM (internal/enroll/remote);
	// Reach enrolls them over their control listener (internal/reach).
	// Without both, provisioning is refused (reason no_installer).
	Installer Installer
	Reach     Reach
	// ControllerCA returns the cluster CA pin (sha256:<hex>) installed
	// nodes accept the controller by (enroll.Service.CAPin).
	ControllerCA func() (string, error)
	// PackageDir is the controller's package store
	// (<data_dir>/controller/cloud/packages); BootstrapDir keeps the
	// one-time bootstrap credentials of servers being installed (0700;
	// "": memory only).
	PackageDir   string
	BootstrapDir string
	// HTTPClient fetches packages and probes the egress address (nil: a
	// default client).
	HTTPClient *http.Client
	// ReachTimeout overrides cloud.reach_timeout (tests) and ControlPort
	// the node control listener port (default 7405).
	ReachTimeout time.Duration
	ControlPort  int
	// NameserverPoll is how often the engine follows the nameserver
	// switch of cloud servers (card D5; default 30 s).
	NameserverPoll time.Duration
}

// NodeSetup applies placement and share assignments to a newly enrolled
// node. The node is pending with delivery held; Apply never approves or
// releases it. Apply must be idempotent: a crash may repeat it.
type NodeSetup interface {
	ApplyNodeSetup(ctx context.Context, actor apiv1.Actor, nodeID string, placement *apiv1.CloudPlacement, shares []apiv1.CloudShareAssignment) error
}

// Service is the provisioning engine on the controller (lifecycle
// "controller.cloud"): account references, cost review, durable
// provisioning and cleanup jobs, and the operator API.
type Service struct {
	src       auth.StoreSource
	en        *enroll.Service
	cfg       config.Cloud
	opts      Options
	log       *slog.Logger
	providers map[apiv1.CloudProvider]Provider
	wake      chan struct{}
	cat       *catalogCache // catalog v2 regions, offers, prices
	egress    egressCache
	pkgs      packageStore
	vault     *bootVault
	ns        nsTracker // card D5: port 53 per cloud server

	mu      sync.Mutex
	running map[string]context.CancelFunc // provision ID -> attempt cancel
	idle    *sync.Cond                    // signaled when an attempt ends
}

// New returns a Service. cfg may be nil (no credentials configured).
func New(src auth.StoreSource, en *enroll.Service, cfg *config.Cloud, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Lease <= 0 {
		opts.Lease = DefaultLease
	}
	if opts.Poll <= 0 {
		opts.Poll = DefaultPoll
	}
	if opts.BootPoll <= 0 {
		opts.BootPoll = DefaultBootPoll
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = DefaultCallTimeout
	}
	s := &Service{src: src, en: en, opts: opts, log: opts.Logger, wake: make(chan struct{}, 1), cat: newCatalogCache(),
		providers: map[apiv1.CloudProvider]Provider{}, running: map[string]context.CancelFunc{}, vault: &bootVault{dir: opts.BootstrapDir},
		ns: nsTracker{nodes: map[string]nsState{}}}
	s.idle = sync.NewCond(&s.mu)
	if cfg != nil {
		s.cfg = *cfg
	}
	for _, p := range opts.Providers {
		s.providers[p.Name()] = p
	}
	if opts.Secrets != nil {
		s.registerKinds(opts.Secrets)
	}
	return s
}

// SetReach attaches the reach service (created after the engine on the
// controller). Call before Run.
func (s *Service) SetReach(r Reach) { s.opts.Reach = r }

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.cloud" }

// conf is the live controller.cloud.
func (s *Service) conf() *config.Cloud {
	if s.opts.Live != nil {
		if c := s.opts.Live(); c != nil {
			return c
		}
	}
	return &s.cfg
}

func (s *Service) concurrency() int {
	if c := s.conf().Concurrency; c > 0 {
		return min(c, config.MaxCloudConcurrency)
	}
	return config.DefaultCloudConcurrency
}

func (s *Service) enrollTimeout() time.Duration {
	switch {
	case s.opts.EnrollTimeout > 0:
		return s.opts.EnrollTimeout
	case s.conf().EnrollTimeout > 0:
		return time.Duration(s.conf().EnrollTimeout)
	}
	return config.DefaultCloudEnrollTimeout
}

// DefaultReachTimeout bounds dialing a new server (cloud.reach_timeout).
const DefaultReachTimeout = 5 * time.Minute

func (s *Service) reachTimeout() time.Duration {
	switch {
	case s.opts.ReachTimeout > 0:
		return s.opts.ReachTimeout
	case s.conf().ReachTimeout > 0:
		return time.Duration(s.conf().ReachTimeout)
	}
	return DefaultReachTimeout
}

func (s *Service) controlPort() int {
	if s.opts.ControlPort > 0 {
		return s.opts.ControlPort
	}
	return apiv1.DefaultNodeControlPort
}

// Run waits for the store and the cluster CA, then runs workers until ctx
// ends. Attempts in flight are canceled on shutdown; their jobs resume
// after lease expiry (or store.RecoverJobs on the next start).
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	// One-time move of credential allow-lists into account settings.
	if n, err := s.MigrateLegacyAllowLists(ctx); err != nil {
		s.log.Warn("move cloud allow-lists out of credentials failed", "err", err)
	} else if n > 0 {
		s.log.Info("moved cloud allow-lists out of credentials", "accounts", n)
	}
	// One-time release of allowed_regions copied from a credential's region
	// list by an older controller (every region is offered by default).
	if n, err := s.ReleaseLegacyRegions(ctx); err != nil {
		s.log.Warn("release cloud regions copied from credentials failed", "err", err)
	} else if n > 0 {
		s.log.Info("cleared allowed regions copied from credentials", "accounts", n)
	}
	// Card B7: provisions whose job ended for good while the controller
	// was down (a crash in the last attempt) are failed and cleaned up.
	if n := s.reconcileEnded(ctx); n > 0 {
		s.log.Warn("failed provisions whose job ended while the controller was down", "provisions", n)
	}
	// Card B9: provisions an older controller left awaiting approval after
	// every server was removed are canceled (retryable).
	if n := s.settleStuck(ctx); n > 0 {
		s.log.Info("canceled provisions whose servers were all removed", "provisions", n)
	}
	select {
	case <-s.en.Ready():
	case <-ctx.Done():
		return nil
	}
	// The pool is sized for the maximum; workers above the live
	// concurrency idle, so a settings change resizes it at once (running
	// attempts finish).
	var wg sync.WaitGroup
	n := config.MaxCloudConcurrency
	if s.opts.Live == nil {
		n = s.concurrency()
	}
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.worker(ctx, i)
		}()
	}
	// Card D5: port 53 follows each cloud server's nameserver switch.
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.nameserverLoop(ctx)
	}()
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

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func controllerEvent(typ string, actor apiv1.Actor, subject apiv1.Subject, data map[string]any) apiv1.Event {
	if data == nil {
		data = map[string]any{}
	}
	return apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor, Subject: subject, Data: mustJSON(data)}
}

func precondition(reason, format string, a ...any) *apiv1.Error {
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, format, a...).WithDetail("reason", reason)
}

// ---- credentials and providers ----

// readCredential reads the account's credential for the adapter, without
// the legacy region and size allow-lists (regions/instance_types,
// locations/vm_sizes, zones/machine_types): the account's allowed_regions
// and allowed_sizes are the allow-lists, so adapters read every region
// (ST2 gap; sizes moved by MigrateLegacyAllowLists).
func (s *Service) readCredential(a apiv1.CloudAccount) (Credential, error) {
	c, err := s.readRawCredential(a)
	if err == nil {
		c.Data = withoutLegacyLists(a.Provider, c.Data)
	}
	return c, err
}

// readRawCredential reads the account's credential file: the config-declared
// one when controller.cloud.credentials has the ref, else the one stored
// from the console. On Unix it must not be accessible by group or others.
func (s *Service) readRawCredential(a apiv1.CloudAccount) (Credential, error) {
	name, provider, file := a.CredentialRef, apiv1.CloudProvider(""), ""
	if c, ok := s.conf().Credential(a.CredentialRef); ok {
		provider, file = c.Provider, c.File
	} else if s.opts.Secrets != nil && apiv1.ValidateID(name, apiv1.PrefixStoredCredential) == nil {
		// Stored credential (internal/secrets): decrypted per call.
		kind := apiv1.CloudCredentialKind(a.Provider)
		if kind == "" {
			return Credential{}, Permanent(precondition("credential_provider", "provider %s has no stored-credential kind", a.Provider))
		}
		b, err := s.opts.Secrets.Read(context.Background(), name, kind)
		if err != nil {
			return Credential{}, Permanent(err)
		}
		return Credential{Ref: name, Data: b}, nil
	}
	if file == "" {
		return Credential{}, Permanent(precondition("credential_missing",
			"credential_ref %q is not configured (controller.cloud.credentials) or stored from the console", a.CredentialRef))
	}
	if provider != a.Provider {
		return Credential{}, Permanent(precondition("credential_provider",
			"credential_ref %q is for provider %s, not %s", name, provider, a.Provider))
	}
	fi, err := os.Stat(file)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxSecretFile {
		return Credential{}, Permanent(precondition("credential_unreadable",
			"credential file for %q is missing or not a regular file under 64 KiB", name))
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return Credential{}, Permanent(precondition("credential_permissions",
			"credential file for %q must be accessible only by its owner (chmod 600)", name))
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return Credential{}, Permanent(precondition("credential_unreadable", "credential file for %q is not readable", name))
	}
	return Credential{Ref: name, Data: b}, nil
}

func (s *Service) provider(p apiv1.CloudProvider) (Provider, error) {
	pr, ok := s.providers[p]
	if !ok {
		return nil, Permanent(precondition("provider_unavailable", "provider %s is not available in this build", p))
	}
	return pr, nil
}

func (s *Service) call(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.opts.CallTimeout)
}

// Providers lists adapters and configured credential references.
func (s *Service) Providers() []apiv1.CloudProviderInfo {
	byName := map[apiv1.CloudProvider]*apiv1.CloudProviderInfo{}
	get := func(p apiv1.CloudProvider) *apiv1.CloudProviderInfo {
		if byName[p] == nil {
			info := &apiv1.CloudProviderInfo{Schema: apiv1.SchemaCloudProvider, Provider: p, CredentialRefs: []string{}}
			// v49: label, region word and capabilities from the registry.
			if spec, ok := apiv1.CloudProviderSpecOf(p); ok {
				caps := spec.Caps
				info.Label, info.RegionWord, info.Capabilities = spec.Label, spec.Region, &caps
			}
			byName[p] = info
		}
		return byName[p]
	}
	for p := range s.providers {
		get(p).Available = true
	}
	for _, c := range s.conf().Credentials {
		info := get(c.Provider)
		info.CredentialRefs = append(info.CredentialRefs, c.Name)
	}
	out := make([]apiv1.CloudProviderInfo, 0, len(byName))
	for _, v := range byName {
		sort.Strings(v.CredentialRefs)
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

// check runs the provider access check (no writes).
func (s *Service) check(ctx context.Context, a apiv1.CloudAccount) apiv1.CloudAccessCheck {
	cred, err := s.readCredential(a)
	if err != nil {
		if _, perr := s.provider(a.Provider); perr != nil {
			err = perr
		}
		return failedCheck(err)
	}
	return s.checkWith(ctx, a.Provider, cred)
}

func failedCheck(err error) apiv1.CloudAccessCheck {
	res := apiv1.CloudAccessCheck{CheckedAt: time.Now().UTC()}
	res.ErrorCode, res.Error, res.Field = apiv1.CodeOf(err), errorMessage(err), errorField(err)
	if res.ErrorCode == apiv1.CodeInternal {
		res.ErrorCode = apiv1.CodeUnavailable
	}
	return res
}

// checkWith runs the provider access check with cred (no writes).
func (s *Service) checkWith(ctx context.Context, provider apiv1.CloudProvider, cred Credential) apiv1.CloudAccessCheck {
	pr, err := s.provider(provider)
	if err != nil {
		return failedCheck(err)
	}
	cctx, cancel := s.call(ctx)
	defer cancel()
	acc, err := pr.Validate(cctx, cred)
	if err != nil {
		return failedCheck(err)
	}
	res := apiv1.CloudAccessCheck{CheckedAt: time.Now().UTC()}
	res.ProviderAccount, res.Missing, res.Help, res.Unverified = acc.ProviderAccount, acc.Missing, acc.Help, acc.Unverified
	if len(acc.Missing) > 0 {
		// Authentication worked; the list itself is in Missing (shown
		// once by clients, not repeated in the message).
		res.ErrorCode = apiv1.CodePermissionDenied
		res.Error = fmt.Sprintf("the credentials reach %s but lack %d required permission(s)", cmp.Or(acc.ProviderAccount, "the provider"), len(acc.Missing))
		return res
	}
	res.OK = true
	return res
}

// checkError is the API error for a failed check (connect, reconnect).
// It names the missing permissions so API and MCP callers see them.
func checkError(c apiv1.CloudAccessCheck) error {
	msg := c.Error
	if len(c.Missing) > 0 {
		msg += ": " + strings.Join(c.Missing, ", ")
	}
	e := apiv1.Errorf(apiv1.CodeFailedPrecondition, "access check failed: %s", msg).
		WithDetail("reason", "access_denied").WithDetail("check_code", string(c.ErrorCode))
	if c.Field != "" {
		e = e.WithField(c.Field)
	}
	return e
}

// ---- accounts ----

func decodeAccount(res store.Resource) (apiv1.CloudAccount, error) {
	var a apiv1.CloudAccount
	if err := json.Unmarshal(res.Data, &a); err != nil {
		return a, apiv1.Wrap(apiv1.CodeInternal, err, "decode cloud account")
	}
	a.Revision = res.Revision
	return a, nil
}

func accountDoc(a apiv1.CloudAccount) json.RawMessage {
	a.Revision, a.DependentServers, a.ActiveProvisions, a.CredentialSource = 0, 0, 0, ""
	return mustJSON(a)
}

func listAll(r *store.ReadTx, kind apiv1.ResourceKind) ([]store.Resource, error) {
	var out []store.Resource
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// usage counts, per account, servers that may exist and active provisions.
func usage(r *store.ReadTx) (servers, active map[string]int, err error) {
	servers, active = map[string]int{}, map[string]int{}
	list, err := listAll(r, apiv1.ResourceCloudProvision)
	if err != nil {
		return nil, nil, err
	}
	for _, res := range list {
		p, err := decodeProvision(res)
		if err != nil {
			return nil, nil, err
		}
		if !p.State.Terminal() {
			active[p.AccountID]++
		}
		for _, sv := range p.Servers {
			if sv.State.MayExist() {
				servers[p.AccountID]++
			}
		}
	}
	return servers, active, nil
}

func (s *Service) accountsByName(r *store.ReadTx, provider apiv1.CloudProvider, name, exceptID string) (bool, error) {
	list, err := listAll(r, apiv1.ResourceCloudAccount)
	if err != nil {
		return false, err
	}
	for _, res := range list {
		a, err := decodeAccount(res)
		if err != nil {
			return false, err
		}
		if a.ID != exceptID && a.Provider == provider && strings.EqualFold(a.Name, name) {
			return true, nil
		}
	}
	return false, nil
}

// CreateAccount connects an account after its access check passes. Nothing
// is stored when the check fails.
func (s *Service) CreateAccount(ctx context.Context, actor apiv1.Actor, req apiv1.CloudAccountRequest) (apiv1.CloudAccount, error) {
	if err := req.Validate(); err != nil {
		return apiv1.CloudAccount{}, err
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.CloudAccount{}, apiv1.NewError(apiv1.CodePermissionDenied, "cloud accounts are connected by users")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.CloudAccount{}, err
	}
	var (
		provider apiv1.CloudProvider
		source   apiv1.CloudCredentialSource
		found    bool
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		provider, source, found, err = s.credentialSource(r, req.CredentialRef)
		return err
	}); err != nil {
		return apiv1.CloudAccount{}, err
	}
	if !found {
		return apiv1.CloudAccount{}, apiv1.Errorf(apiv1.CodeNotFound,
			"credential_ref %q is not configured (controller.cloud.credentials) or stored from the console", req.CredentialRef).WithField("credential_ref")
	}
	if provider != req.Provider {
		return apiv1.CloudAccount{}, apiv1.Errorf(apiv1.CodeInvalidArgument,
			"credential_ref %q is for provider %s", req.CredentialRef, provider).WithField("credential_ref")
	}
	a := apiv1.CloudAccount{Schema: apiv1.SchemaCloudAccount, ID: apiv1.NewID(apiv1.PrefixCloudAccount),
		Provider: req.Provider, Name: req.Name, CredentialRef: req.CredentialRef, CreatedBy: actor.ID}
	if err := st.View(ctx, func(r *store.ReadTx) error {
		dup, err := s.accountsByName(r, a.Provider, a.Name, "")
		if err == nil && dup {
			err = apiv1.Errorf(apiv1.CodeAlreadyExists, "a %s account named %q already exists", a.Provider, a.Name).WithField("name")
		}
		return err
	}); err != nil {
		return apiv1.CloudAccount{}, err
	}
	chk := s.check(ctx, a)
	if !chk.OK {
		s.audit(ctx, actor, apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: a.ID}, "cloud_account.check_failed",
			map[string]any{"provider": a.Provider, "credential_ref": a.CredentialRef, "code": chk.ErrorCode, "missing": chk.Missing})
		return apiv1.CloudAccount{}, checkError(chk)
	}
	a.Status, a.LastCheck = apiv1.CloudConnected, &chk
	err = st.Update(ctx, func(tx *store.Tx) error {
		dup, err := s.accountsByName(&tx.ReadTx, a.Provider, a.Name, "")
		if err != nil {
			return err
		}
		if dup {
			return apiv1.Errorf(apiv1.CodeAlreadyExists, "a %s account named %q already exists", a.Provider, a.Name).WithField("name")
		}
		now := tx.Now()
		a.CreatedAt, a.UpdatedAt = now, now
		rev, err := tx.Create(apiv1.ResourceCloudAccount, a.ID, accountDoc(a), store.Change{Actor: actor, Summary: "cloud account connected",
			EventData: mustJSON(map[string]any{"provider": a.Provider, "credential_ref": a.CredentialRef, "provider_account": chk.ProviderAccount})})
		a.Revision = rev.Number
		return err
	})
	if err != nil {
		return apiv1.CloudAccount{}, err
	}
	// A credential file still holding allow-lists: move them now.
	if s.migrateAccount(ctx, a) {
		if m, err := s.GetAccount(ctx, a.ID); err == nil {
			return m, nil
		}
	}
	a.CredentialSource = source
	return a, nil
}

func (s *Service) presentAccounts(r *store.ReadTx, list []apiv1.CloudAccount) error {
	servers, active, err := usage(r)
	if err != nil {
		return err
	}
	for i := range list {
		list[i].DependentServers, list[i].ActiveProvisions = servers[list[i].ID], active[list[i].ID]
		_, src, _, err := s.credentialSource(r, list[i].CredentialRef)
		if err != nil {
			return err
		}
		list[i].CredentialSource = src
	}
	return nil
}

// GetAccount returns one account with its dependency counts.
func (s *Service) GetAccount(ctx context.Context, id string) (a apiv1.CloudAccount, err error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixCloudAccount); err != nil {
		return a, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return a, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceCloudAccount, id)
		if err != nil {
			return err
		}
		if a, err = decodeAccount(res); err != nil {
			return err
		}
		l := []apiv1.CloudAccount{a}
		err = s.presentAccounts(r, l)
		a = l[0]
		return err
	})
	return a, err
}

// ListAccounts lists every account (accounts are few), sorted by provider
// and name.
func (s *Service) ListAccounts(ctx context.Context) ([]apiv1.CloudAccount, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	out := []apiv1.CloudAccount{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		list, err := listAll(r, apiv1.ResourceCloudAccount)
		if err != nil {
			return err
		}
		for _, res := range list {
			a, err := decodeAccount(res)
			if err != nil {
				return err
			}
			out = append(out, a)
		}
		return s.presentAccounts(r, out)
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, err
}

// updateAccount applies fn to the current account under a revision check
// (expected 0: current) and appends events.
func (s *Service) updateAccount(ctx context.Context, actor apiv1.Actor, id string, expected uint64, summary string,
	fn func(r *store.Tx, a *apiv1.CloudAccount) ([]apiv1.Event, error)) (apiv1.CloudAccount, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixCloudAccount); err != nil {
		return apiv1.CloudAccount{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.CloudAccount{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceCloudAccount, id)
		if err != nil {
			return err
		}
		if expected == 0 {
			expected = res.Revision
		} else if err := apiv1.CheckRevision(apiv1.ResourceCloudAccount, id, expected, res.Revision); err != nil {
			return err
		}
		a, err := decodeAccount(res)
		if err != nil {
			return err
		}
		events, err := fn(tx, &a)
		if err != nil {
			return err
		}
		a.UpdatedAt = tx.Now()
		if _, err := tx.Update(apiv1.ResourceCloudAccount, id, expected, accountDoc(a), store.Change{Actor: actor, Summary: summary,
			EventData: mustJSON(map[string]any{"status": a.Status})}); err != nil {
			return err
		}
		for _, ev := range events {
			if _, err := tx.Append(ev); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return apiv1.CloudAccount{}, err
	}
	return s.GetAccount(ctx, id)
}

// CheckAccount re-runs the access check. A connected account whose check
// fails moves to error (provisioning blocked) and back on success; a
// disconnected account only records the result.
func (s *Service) CheckAccount(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.CloudAccount, error) {
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		return a, err
	}
	if expected != 0 {
		if err := apiv1.CheckRevision(apiv1.ResourceCloudAccount, id, expected, a.Revision); err != nil {
			return apiv1.CloudAccount{}, err
		}
	}
	chk := s.check(ctx, a)
	return s.updateAccount(ctx, actor, id, a.Revision, "cloud account access checked", func(_ *store.Tx, a *apiv1.CloudAccount) ([]apiv1.Event, error) {
		a.LastCheck = &chk
		if a.Status != apiv1.CloudDisconnected {
			a.Status = apiv1.CloudConnected
			if !chk.OK {
				a.Status = apiv1.CloudAccessError
			}
		}
		return []apiv1.Event{controllerEvent("cloud_account.checked", actor, apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: id},
			map[string]any{"ok": chk.OK, "code": chk.ErrorCode, "missing": chk.Missing})}, nil
	})
}

// Disconnect blocks new provisioning through the account. Existing servers
// stay managed and cleanup still uses the credentials; running provisions
// stop before creating another server.
func (s *Service) Disconnect(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.CloudAccount, error) {
	return s.updateAccount(ctx, actor, id, expected, "cloud account disconnected", func(tx *store.Tx, a *apiv1.CloudAccount) ([]apiv1.Event, error) {
		if a.Status == apiv1.CloudDisconnected {
			return nil, precondition("already_disconnected", "account is already disconnected")
		}
		servers, active, err := usage(&tx.ReadTx)
		if err != nil {
			return nil, err
		}
		now := tx.Now()
		a.Status, a.DisconnectedAt = apiv1.CloudDisconnected, &now
		return []apiv1.Event{controllerEvent("cloud_account.disconnected", actor, apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: id},
			map[string]any{"dependent_servers": servers[id], "active_provisions": active[id]})}, nil
	})
}

// Reconnect allows provisioning again after a passing access check.
func (s *Service) Reconnect(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.CloudAccount, error) {
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		return a, err
	}
	if err := apiv1.CheckRevision(apiv1.ResourceCloudAccount, id, expected, a.Revision); err != nil {
		return apiv1.CloudAccount{}, err
	}
	if a.Status != apiv1.CloudDisconnected {
		return apiv1.CloudAccount{}, precondition("not_disconnected", "account is %s, not disconnected", a.Status)
	}
	chk := s.check(ctx, a)
	out, err := s.updateAccount(ctx, actor, id, expected, "cloud account reconnected", func(_ *store.Tx, a *apiv1.CloudAccount) ([]apiv1.Event, error) {
		a.LastCheck = &chk
		if !chk.OK {
			return nil, nil // stays disconnected; the check is recorded
		}
		a.Status, a.DisconnectedAt = apiv1.CloudConnected, nil
		return []apiv1.Event{controllerEvent("cloud_account.reconnected", actor, apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: id}, nil)}, nil
	})
	if err == nil && !chk.OK {
		return out, checkError(chk)
	}
	return out, err
}

// DeleteAccount removes an account no server or provision depends on. A
// console credential no other account uses is deleted with it.
func (s *Service) DeleteAccount(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	if err := apiv1.ValidateID(id, apiv1.PrefixCloudAccount); err != nil {
		return err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	console := ""
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceCloudAccount, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceCloudAccount, id, expected, res.Revision); err != nil {
			return err
		}
		servers, active, err := usage(&tx.ReadTx)
		if err != nil {
			return err
		}
		if servers[id] > 0 || active[id] > 0 {
			return precondition("account_in_use", "%d servers and %d active provisions depend on this account; remove them first",
				servers[id], active[id]).WithDetail("dependent_servers", strconv.Itoa(servers[id])).WithDetail("active_provisions", strconv.Itoa(active[id]))
		}
		a, err := decodeAccount(res)
		if err != nil {
			return err
		}
		if _, src, _, err := s.credentialSource(&tx.ReadTx, a.CredentialRef); err != nil {
			return err
		} else if src == apiv1.CredentialFromConsole {
			console = a.CredentialRef
		}
		_, err = tx.Delete(apiv1.ResourceCloudAccount, id, expected, store.Change{Actor: actor, Summary: "cloud account deleted"})
		return err
	})
	if err == nil && console != "" {
		// The stored credential goes with its last account.
		if _, derr := s.opts.Secrets.DeleteIfUnused(ctx, actor, console, "last cloud account deleted"); derr != nil {
			s.log.Warn("delete unused stored credential failed", "id", console, "err", derr)
		}
	}
	return err
}

// Dependents lists the servers created through an account whose instance
// may still exist.
func (s *Service) Dependents(ctx context.Context, id string) ([]apiv1.CloudServer, error) {
	if _, err := s.GetAccount(ctx, id); err != nil {
		return nil, err
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	out := []apiv1.CloudServer{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		list, err := listAll(r, apiv1.ResourceCloudProvision)
		if err != nil {
			return err
		}
		for _, res := range list {
			p, err := decodeProvision(res)
			if err != nil {
				return err
			}
			if p.AccountID != id {
				continue
			}
			p = present(r, p)
			for _, sv := range p.Servers {
				if sv.State.MayExist() {
					sv.Schema, sv.ProvisionID = apiv1.SchemaCloudServer, p.ID
					out = append(out, sv)
				}
			}
		}
		return nil
	})
	return out, err
}

// Catalog returns what the account can provision.
func (s *Service) Catalog(ctx context.Context, id string) (apiv1.CloudCatalog, error) {
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	return s.catalog(ctx, a)
}

func (s *Service) catalog(ctx context.Context, a apiv1.CloudAccount) (apiv1.CloudCatalog, error) {
	pr, err := s.provider(a.Provider)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	cred, err := s.readCredential(a)
	if err != nil {
		return apiv1.CloudCatalog{}, err
	}
	cred.Data = withAccountSizes(a, cred.Data)
	cctx, cancel := s.call(ctx)
	defer cancel()
	c, err := pr.Catalog(cctx, cred)
	if err != nil {
		var e *apiv1.Error
		if errors.As(err, &e) {
			return apiv1.CloudCatalog{}, e
		}
		return apiv1.CloudCatalog{}, apiv1.Errorf(apiv1.CodeUnavailable, "provider catalog: %s", errorMessage(err))
	}
	c.Schema, c.AccountID, c.Provider = apiv1.SchemaCloudCatalog, a.ID, a.Provider
	if c.Currency == "" {
		c.Currency = "USD"
	}
	for _, f := range []*[]apiv1.CloudOption{&c.Images, &c.Networks} {
		if *f == nil {
			*f = []apiv1.CloudOption{}
		}
	}
	if c.Regions == nil {
		c.Regions = []apiv1.CloudRegion{}
	}
	if c.Sizes == nil {
		c.Sizes = []apiv1.CloudSize{}
	}
	// The account's allowed_sizes limits the v1 catalog too (size lists in
	// credentials are no longer read).
	if a.Settings != nil && len(a.Settings.AllowedSizes) > 0 {
		c.Sizes = slices.DeleteFunc(c.Sizes, func(z apiv1.CloudSize) bool { return !a.Settings.AllowsSize(z) })
	}
	return c, nil
}

func (s *Service) audit(ctx context.Context, actor apiv1.Actor, subject apiv1.Subject, typ string, data map[string]any) {
	st, err := s.store()
	if err != nil {
		return
	}
	if _, err := st.Append(context.WithoutCancel(ctx), controllerEvent(typ, actor, subject, data)); err != nil {
		s.log.Error("audit write failed", "type", typ, "err", err)
	}
}
