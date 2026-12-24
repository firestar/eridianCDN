// Package fake is an in-memory cloud provider for tests and browser
// fixtures. It never contacts a real provider and costs nothing. Failures
// are injected through the exported fields; Boot simulates the instance's
// first boot (for example by starting an SSH endpoint the controller
// dials, card PD2). HostKeys returns what SetHostKeys published as the
// instance's console output.
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Credential is the fake credential file format.
type Credential struct {
	Account string `json:"account"` // provider-side account ID reported by Validate
	Secret  string `json:"secret"`  // must equal Provider.Secret
}

// Instance is a fake instance with what it was created from.
type Instance struct {
	cloud.Instance
	Token     string
	Request   cloud.CreateRequest // includes the bootstrap credential
	UserData  string              // the rendered first-boot script
	Deleted   bool
	CreatedBy string // credential account
}

// Provider is the fake adapter. Zero value is not usable; use New.
type Provider struct {
	// ProviderName defaults to "fake".
	ProviderName apiv1.CloudProvider
	// Secret is the credential secret Validate and every call accept.
	Secret string
	// Missing are permissions Validate reports as not granted.
	Missing []string
	// Help is reported with Missing.
	Help []apiv1.CloudAccessHelp
	// MissingFor, when set, adds permissions Validate reports as not
	// granted for particular credential data (fixtures).
	MissingFor func(data []byte) ([]string, []apiv1.CloudAccessHelp)
	// UnverifiedFor, when set, returns permissions Validate reports as
	// unverified (neither allowed nor denied, v30) for particular
	// credential data (fixtures).
	UnverifiedFor func(data []byte) []string
	// Accept, when set, also accepts credential files in another format
	// (for example the AWS/Azure/GCP files the console writes) and returns
	// the provider-side account they reach.
	Accept func(data []byte) (account string, ok bool)

	mu sync.Mutex
	// Injected failures. CreateFailures fails that many Create calls
	// before creating anything (transient); CreateLost creates the
	// instance but loses the response that many times (transient, tests
	// idempotency); CreateErr fails every Create with that error;
	// DeleteFailures fails that many Delete calls; ValidateErr fails
	// Validate; CatalogErr fails Catalog.
	CreateFailures int
	CreateLost     int
	CreateErr      error
	DeleteFailures int
	ValidateErr    error
	CatalogErr     error
	// QuotaAfter, when > 0, fails Create permanently (resource_exhausted)
	// once that many live instances exist.
	QuotaAfter int
	// BlockCreate, when set, holds Create until it is closed or the call
	// is canceled.
	BlockCreate chan struct{}
	// Boot runs in its own goroutine after an instance is created.
	Boot func(ctx context.Context, inst Instance)
	// Offer is the catalog with prices (micro-USD per month); see
	// SampleCatalog.
	Offer apiv1.CloudCatalog
	// FirewallExisting names inbound rules that already exist, with their
	// sources: FirewallPlan reports them as reused (card CS7).
	FirewallExisting map[string][]string
	// FirewallErr fails FirewallPlan.
	FirewallErr error
	// NameserverErr fails NameserverFirewall (card D5); FixedAddresses
	// marks instance IDs whose public address is fixed (Elastic IP and
	// the like).
	NameserverErr  error
	FixedAddresses map[string]bool
	nameserverOpen map[string]bool // instance ID -> UDP/TCP 53 open
	nameserverLog  []string        // "open <id>" / "close <id>"
	// NoConsole makes HostKeys fail as for a provider whose console
	// cannot be read.
	NoConsole bool
	// HostKeyModeValue overrides the registry's host key mode for
	// ProviderName (v49; see HostKeyMode).
	HostKeyModeValue string

	hostKeys      map[string][]string  // console host keys by instance ID
	instances     map[string]*Instance // by ID
	byToken       map[string]string    // token -> ID
	createCalls   int
	deleteCalls   int
	firewallCalls int
	serial        int
	bootCtx       context.Context
	stopBoot      context.CancelFunc
}

var _ cloud.Provider = (*Provider)(nil)

// New returns a fake provider accepting secret, with SampleCatalog.
func New(secret string) *Provider {
	ctx, cancel := context.WithCancel(context.Background())
	return &Provider{ProviderName: apiv1.CloudFake, Secret: secret, Offer: SampleCatalog(),
		instances: map[string]*Instance{}, byToken: map[string]string{}, bootCtx: ctx, stopBoot: cancel}
}

// Close stops boot goroutines.
func (p *Provider) Close() { p.stopBoot() }

// SampleCatalog mirrors the console preview's sample prices.
func SampleCatalog() apiv1.CloudCatalog {
	return apiv1.CloudCatalog{
		Currency: "USD",
		Regions:  []apiv1.CloudRegion{{ID: "us-west-1", Name: "US West (SFO)"}, {ID: "eu-central-1", Name: "EU Central (FRA)"}},
		// Fake images include Eridian (no first-boot package needed).
		Images: []apiv1.CloudOption{
			{ID: "ubuntu-24.04", Name: "Ubuntu 24.04 LTS", OS: "linux", Arch: "amd64", Eridian: true},
			{ID: "ubuntu-24.04-arm", Name: "Ubuntu 24.04 LTS (arm64)", OS: "linux", Arch: "arm64", Regions: []string{"us-west-1"}, Eridian: true},
		},
		Sizes: []apiv1.CloudSize{
			{ID: "small", Name: "2 vCPU · 4 GiB", VCPU: 2, MemoryMiB: 4096, Arch: "amd64", MonthlyUSDMicros: 32_000_000},
			{ID: "large", Name: "4 vCPU · 16 GiB", VCPU: 4, MemoryMiB: 16384, Arch: "amd64", MonthlyUSDMicros: 152_000_000},
			{ID: "arm", Name: "2 vCPU · 4 GiB arm64", VCPU: 2, MemoryMiB: 4096, Arch: "arm64", MonthlyUSDMicros: 26_000_000, Regions: []string{"us-west-1"}},
		},
		Networks: []apiv1.CloudOption{{ID: "edge-net", Name: "edge-net"}, {ID: "sfo-only", Name: "sfo-only", Regions: []string{"us-west-1"}}},
		Disk:     apiv1.CloudDisk{Type: "ssd", MinGiB: 16, MaxGiB: 4096, MonthlyUSDMicrosPerGiB: 80_000},
	}
}

func (p *Provider) Name() apiv1.CloudProvider {
	if p.ProviderName == "" {
		return apiv1.CloudFake
	}
	return p.ProviderName
}

func (p *Provider) auth(cred cloud.Credential) (Credential, error) {
	var c Credential
	if json.Unmarshal(cred.Data, &c) == nil && c.Secret != "" && c.Secret == p.Secret {
		return c, nil
	}
	if p.Accept != nil {
		if acct, ok := p.Accept(cred.Data); ok {
			return Credential{Account: acct, Secret: p.Secret}, nil
		}
	}
	return c, cloud.Permanent(apiv1.NewError(apiv1.CodePermissionDenied, "fake provider rejected the credentials"))
}

func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	p.mu.Lock()
	verr, missing, help, missingFor, unverifiedFor := p.ValidateErr, append([]string(nil), p.Missing...), append([]apiv1.CloudAccessHelp(nil), p.Help...), p.MissingFor, p.UnverifiedFor
	p.mu.Unlock()
	if verr != nil {
		return cloud.Access{}, verr
	}
	c, err := p.auth(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	if missingFor != nil {
		m, h := missingFor(cred.Data)
		missing, help = append(missing, m...), append(help, h...)
	}
	var unverified []string
	if unverifiedFor != nil {
		unverified = unverifiedFor(cred.Data)
	}
	return cloud.Access{ProviderAccount: c.Account, Missing: missing, Help: help, Unverified: unverified}, nil
}

func (p *Provider) Catalog(ctx context.Context, cred cloud.Credential) (apiv1.CloudCatalog, error) {
	if _, err := p.auth(cred); err != nil {
		return apiv1.CloudCatalog{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.CatalogErr != nil {
		return apiv1.CloudCatalog{}, p.CatalogErr
	}
	b, _ := json.Marshal(p.Offer)
	var c apiv1.CloudCatalog
	_ = json.Unmarshal(b, &c)
	return c, nil
}

// SetPrice changes a size's monthly price (tests cost review).
func (p *Provider) SetPrice(size string, micros int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.Offer.Sizes {
		if p.Offer.Sizes[i].ID == size {
			p.Offer.Sizes[i].MonthlyUSDMicros = micros
		}
	}
}

// Set runs fn with the provider locked, for changing injected failures.
func (p *Provider) Set(fn func(p *Provider)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(p)
}

func (p *Provider) Create(ctx context.Context, cred cloud.Credential, req cloud.CreateRequest) (cloud.Instance, error) {
	c, err := p.auth(cred)
	if err != nil {
		return cloud.Instance{}, err
	}
	p.mu.Lock()
	p.createCalls++
	block := p.BlockCreate
	p.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return cloud.Instance{}, ctx.Err()
		}
	}
	p.mu.Lock()
	if id, ok := p.byToken[req.Token]; ok { // idempotent by token
		inst := p.instances[id]
		p.mu.Unlock()
		return inst.Instance, nil
	}
	if p.CreateErr != nil {
		err := p.CreateErr
		p.mu.Unlock()
		return cloud.Instance{}, err
	}
	if p.QuotaAfter > 0 {
		live := 0
		for _, inst := range p.instances {
			if !inst.Deleted {
				live++
			}
		}
		if live >= p.QuotaAfter {
			p.mu.Unlock()
			return cloud.Instance{}, cloud.Permanent(apiv1.NewError(apiv1.CodeResourceExhausted, "fake provider: instance quota exceeded"))
		}
	}
	if p.CreateFailures > 0 {
		p.CreateFailures--
		p.mu.Unlock()
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeUnavailable, "fake provider: request throttled")
	}
	p.serial++
	os := "linux"
	for _, im := range p.Offer.Images {
		if im.ID == req.Image && im.OS != "" {
			os = im.OS
		}
	}
	var ud string
	if os == "windows" {
		ud, err = cloud.WindowsScript(req.Bootstrap)
	} else {
		ud, err = cloud.LinuxUserData(req.Bootstrap)
	}
	if err != nil {
		p.mu.Unlock()
		return cloud.Instance{}, err
	}
	p.serial++
	inst := &Instance{Instance: cloud.Instance{ID: fmt.Sprintf("i-%04d", p.serial), State: cloud.InstancePending, OS: os, Public: true,
		Address: fmt.Sprintf("192.0.2.%d", p.serial%250+1)}, Token: req.Token, Request: req, UserData: ud, CreatedBy: c.Account}
	p.instances[inst.ID] = inst
	p.byToken[req.Token] = inst.ID
	lost := p.CreateLost > 0
	if lost {
		p.CreateLost--
	}
	boot := p.Boot
	cp := *inst
	p.mu.Unlock()
	if boot != nil {
		go boot(p.bootCtx, cp)
	}
	if lost {
		return cloud.Instance{}, apiv1.NewError(apiv1.CodeDeadlineExceeded, "fake provider: response lost")
	}
	return cp.Instance, nil
}

func (p *Provider) Find(ctx context.Context, cred cloud.Credential, region, token string) (*cloud.Instance, error) {
	if _, err := p.auth(cred); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id, ok := p.byToken[token]
	if !ok || p.instances[id].Deleted {
		return nil, nil
	}
	inst := p.instances[id].Instance
	return &inst, nil
}

func (p *Provider) Get(ctx context.Context, cred cloud.Credential, region, id string) (*cloud.Instance, error) {
	if _, err := p.auth(cred); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	inst, ok := p.instances[id]
	if !ok || inst.Deleted {
		return nil, nil
	}
	out := inst.Instance
	return &out, nil
}

func (p *Provider) Delete(ctx context.Context, cred cloud.Credential, region, id string) error {
	if _, err := p.auth(cred); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleteCalls++
	if p.DeleteFailures > 0 {
		p.DeleteFailures--
		return apiv1.NewError(apiv1.CodeUnavailable, "fake provider: delete failed")
	}
	if inst, ok := p.instances[id]; ok {
		inst.Deleted, inst.State = true, cloud.InstanceTerminated
	}
	return nil
}

// SetState changes an instance's state (e.g. running, terminated).
func (p *Provider) SetState(id string, st cloud.InstanceState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if inst, ok := p.instances[id]; ok {
		inst.State = st
	}
}

// Instances returns every instance ever created, by ID.
func (p *Provider) Instances() []Instance {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Instance, 0, len(p.instances))
	for _, inst := range p.instances {
		out = append(out, *inst)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Live counts instances not deleted.
func (p *Provider) Live() int {
	n := 0
	for _, inst := range p.Instances() {
		if !inst.Deleted {
			n++
		}
	}
	return n
}

// Calls returns how many Create and Delete calls were made.
func (p *Provider) Calls() (create, del int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.createCalls, p.deleteCalls
}

// SetAddress changes an instance's address ("" while none is assigned).
func (p *Provider) SetAddress(id, addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if inst, ok := p.instances[id]; ok {
		inst.Address = addr
	}
}

// SetHostKeys publishes host key fingerprints on an instance's console.
func (p *Provider) SetHostKeys(id string, keys []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hostKeys == nil {
		p.hostKeys = map[string][]string{}
	}
	p.hostKeys[id] = keys
}

var _ cloud.HostKeyReader = (*Provider)(nil)

// HostKeys returns the fingerprints SetHostKeys published (nil: none yet).
func (p *Provider) HostKeys(ctx context.Context, cred cloud.Credential, region, id string) ([]string, error) {
	if _, err := p.auth(cred); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.NoConsole {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "fake provider: console output unavailable")
	}
	return append([]string(nil), p.hostKeys[id]...), nil
}
