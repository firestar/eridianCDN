package main

// Budget clouds under -mock-apis (card B7, contract v49): the real
// Hetzner Cloud, DigitalOcean, Vultr, Akamai Linode and OVHcloud adapters
// run against their own API mocks (internal/cloud/<id>/<id>mock, the mocks
// the adapters' tests use), each on its own 127.0.0.1 listener, every call
// logged (redacted) in <dir>/requests.jsonl like the AWS/Azure/GCP mocks.
// A created server "boots" on a simulated server (cloudtest.VMs) from the
// first-boot data the adapter sent: the one-time SSH key and, for the four
// token providers, the controller-made host key (mode generated); OVHcloud
// prints its host keys on the mocked Nova console (console path).
//
// A node named mitm-* presents another host key than the pinned one (the
// controller must refuse it). Nothing leaves 127.0.0.1; nothing costs
// money; the tokens are the mocks' fixture tokens, never real ones.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/digitalocean"
	"eridian/internal/cloud/digitalocean/digitaloceanmock"
	"eridian/internal/cloud/hetzner"
	"eridian/internal/cloud/hetzner/hetznermock"
	"eridian/internal/cloud/linode"
	"eridian/internal/cloud/linode/linodemock"
	"eridian/internal/cloud/ovh"
	"eridian/internal/cloud/ovh/ovhmock"
	"eridian/internal/cloud/vultr"
	"eridian/internal/cloud/vultr/vultrmock"
)

// budgetMocks are the five budget provider mocks and their adapters.
type budgetMocks struct {
	HZ  *hetznermock.Server
	DO  *digitaloceanmock.Server
	VU  *vultrmock.Server
	LI  *linodemock.Server
	OV  *ovhmock.Server
	URL map[apiv1.CloudProvider]string

	servers   []*http.Server
	providers []cloud.Provider
}

// budgetCase is what a walkthrough or test creates per provider: a
// region, an Ubuntu image, the cheapest-but-one size of the mock catalog
// and the provider's network.
type budgetCase struct {
	Provider               apiv1.CloudProvider
	Region, Image, Size    string
	Network                string
	Currency               string // the mock catalog's currency
	CreateOp               string // the mock's create operation (Lose/Fail keys)
	HostKeyMode            string // apiv1.HostKey*
	CredentialRef, Account string
}

// budgetCases lists the five providers in registry order.
func budgetCases() []budgetCase {
	return []budgetCase{
		{apiv1.CloudHetzner, "fsn1", "161547269", "cx23", hetzner.Network, "EUR", "servers.create", apiv1.HostKeyGenerated, "hetzner-mock", "Hetzner mock"},
		{apiv1.CloudDigitalOcean, "nyc3", "ubuntu-24-04-x64", "s-2vcpu-4gb", digitalocean.DefaultNetwork, "USD", "droplets.create", apiv1.HostKeyGenerated, "digitalocean-mock", "DigitalOcean mock"},
		{apiv1.CloudVultr, "ewr", "2284", "vc2-1c-2gb", vultr.PublicNetwork, "USD", "instances.create", apiv1.HostKeyGenerated, "vultr-mock", "Vultr mock"},
		{apiv1.CloudLinode, "us-east", "linode/ubuntu24.04", "g6-standard-2", linode.NetworkPublic, "USD", "instances.create", apiv1.HostKeyGenerated, "linode-mock", "Linode mock"},
		{apiv1.CloudOVH, "GRA11", "a0000000-0000-4000-8000-000000000001", "b3-8", ovh.Network, "EUR", "servers.create", apiv1.HostKeyConsole, "ovh-mock", "OVHcloud mock"},
	}
}

// budgetMockCredentials writes the credential files the mocks accept
// (fixture tokens only) and returns controller.cloud credentials.
func budgetMockCredentials(dir string) []map[string]any {
	write := func(name string, v any) string {
		b, _ := json.Marshal(v)
		p := filepath.Join(dir, "creds", name+".json")
		must(os.WriteFile(p, b, 0o600))
		return p
	}
	return []map[string]any{
		{"name": "hetzner-mock", "provider": "hetzner", "file": write("hetzner-mock", map[string]string{"api_token": hetznermock.Token})},
		{"name": "digitalocean-mock", "provider": "digitalocean", "file": write("digitalocean-mock", map[string]string{"api_token": digitaloceanmock.Token})},
		{"name": "vultr-mock", "provider": "vultr", "file": write("vultr-mock", map[string]string{"api_token": vultrmock.Key})},
		{"name": "linode-mock", "provider": "linode", "file": write("linode-mock", map[string]string{"api_token": linodemock.FixtureToken})},
		{"name": "ovh-mock", "provider": "ovh", "file": write("ovh-mock", map[string]string{"user_name": ovhmock.User,
			"password": ovhmock.Password, "project_id": ovhmock.ProjectID, "subsidiary": "IE"})},
	}
}

// budgetSecretMarks are fixture secrets the request log must never show.
func budgetSecretMarks() []string {
	return []string{hetznermock.Token, digitaloceanmock.Token, vultrmock.Key, linodemock.FixtureToken, ovhmock.Password}
}
// The request log redacts the budget mocks' fixture secrets and their
// first-boot fields too (Linode root_pass, user_data in DigitalOcean,
// Vultr and Linode metadata, OVH Keystone password).
func init() {
	secretMarks = append(secretMarks, budgetSecretMarks()...)
	for _, k := range []string{"api_token", "root_pass", "user_data", "token"} {
		secretKeys[k] = true
	}
}

// startBudgetMocks serves the five mocks on 127.0.0.1 (logged in rl when
// not nil) and returns the real adapters wired to them. Servers boot in
// vms, whose node state lives in vmDir (one directory per address). fast
// shortens the adapters' polls and retries (tests).
func startBudgetMocks(ctx context.Context, rl *requestLog, vms *cloudtest.VMs, vmDir string, fast bool) (*budgetMocks, error) {
	m := &budgetMocks{HZ: hetznermock.New(), DO: digitaloceanmock.New(), VU: vultrmock.New(), LI: linodemock.New(), OV: ovhmock.New(),
		URL: map[apiv1.CloudProvider]string{}}
	for _, p := range []struct {
		id apiv1.CloudProvider
		h  http.Handler
	}{{apiv1.CloudHetzner, m.HZ}, {apiv1.CloudDigitalOcean, m.DO}, {apiv1.CloudVultr, m.VU}, {apiv1.CloudLinode, m.LI}, {apiv1.CloudOVH, m.OV}} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			m.Close()
			return nil, err
		}
		h := p.h
		if rl != nil {
			h = rl.wrap(string(p.id), h)
		}
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		m.servers = append(m.servers, srv)
		m.URL[p.id] = "http://" + ln.Addr().String()
	}
	m.OV.Mu.Lock()
	m.OV.URL = m.URL[apiv1.CloudOVH]
	m.OV.Mu.Unlock()

	hc := &http.Client{Timeout: 30 * time.Second}
	backoff, poll, wait := 100*time.Millisecond, 300*time.Millisecond, 20*time.Second
	var sleep func(context.Context, time.Duration) error
	if fast {
		backoff, poll, wait = 5*time.Millisecond, 10*time.Millisecond, 5*time.Second
		sleep = func(ctx context.Context, d time.Duration) error {
			if d > 20*time.Millisecond {
				d = 20 * time.Millisecond // Retry-After in tests
			}
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	quiet := slog.New(slog.DiscardHandler)
	m.providers = []cloud.Provider{
		hetzner.New(hetzner.Options{BaseURL: hetznermock.Endpoint(m.URL[apiv1.CloudHetzner]), HTTPClient: hc, Backoff: backoff,
			ActionPoll: poll, ActionTimeout: wait, Sleep: sleep, Logger: quiet}),
		digitalocean.New(digitalocean.Options{BaseURL: m.URL[apiv1.CloudDigitalOcean] + "/v2", HTTPClient: hc, Backoff: backoff, Sleep: sleep}),
		vultr.New(vultr.Options{BaseURL: m.URL[apiv1.CloudVultr] + "/v2", HTTPClient: hc, Backoff: backoff, Sleep: sleep, Logger: quiet}),
		linode.New(linode.Options{BaseURL: m.URL[apiv1.CloudLinode] + "/v4", HTTPClient: hc, Backoff: backoff, Sleep: sleep}),
		ovh.New(ovh.Options{AuthURL: ovhmock.AuthURL(m.URL[apiv1.CloudOVH]), AllowLoopback: true, PriceBaseURL: ovhmock.PriceBaseURL(m.URL[apiv1.CloudOVH]),
			HTTPClient: hc, Backoff: backoff, Poll: poll, CreateWait: wait, Sleep: sleep, Logger: quiet}),
	}

	// boot runs the first-boot data on a simulated server; mitm-* nodes
	// present another host key than the one the controller pinned.
	boot := func(address, userData string) string {
		if ctx.Err() != nil || address == "" {
			return ""
		}
		// The Hetzner, DigitalOcean and Vultr mocks hand out addresses from
		// the same 203.0.113.0/24 and reuse them: a new server at an
		// address starts with an empty node (no identity left from an
		// earlier, deleted server there).
		if old := vms.Get(address); old != nil && old.Node != nil {
			old.Node.Close()
		}
		_ = os.RemoveAll(filepath.Join(vmDir, strings.NewReplacer(".", "-", ":", "-").Replace(address)))
		_, console := vms.Boot(address, "linux", userData)
		if strings.Contains(userData, "\nname='mitm") {
			vms.Set(address, func(v *cloudtest.VM) { v.PresentKey = "SHA256:" + strings.Repeat("M", 43) })
		}
		return console
	}
	m.HZ.Mu.Lock()
	m.HZ.OnRun = func(s hetznermock.Srv, ipv4 string) { boot(ipv4, s.UserData) }
	m.HZ.Mu.Unlock()
	m.DO.Set(func(s *digitaloceanmock.Server) { s.OnCreate = func(d digitaloceanmock.Droplet) { boot(d.IPv4, d.UserData) } })
	m.VU.Set(func(s *vultrmock.Server) { s.OnActive = func(i vultrmock.Inst) { boot(i.MainIP, i.UserData) } })
	m.LI.Mu.Lock()
	m.LI.OnCreate = func(l linodemock.Linode) {
		if len(l.IPv4) > 0 {
			boot(l.IPv4[0], l.UserData)
		}
	}
	m.LI.Mu.Unlock()
	m.OV.Mu.Lock()
	m.OV.OnRun = func(s ovhmock.Srv) string { return boot(s.IPv4, s.UserData) }
	m.OV.Mu.Unlock()
	return m, nil
}

// Providers are the real budget adapters wired to the mocks.
func (m *budgetMocks) Providers() []cloud.Provider { return m.providers }

func (m *budgetMocks) Close() {
	for _, s := range m.servers {
		_ = s.Close()
	}
}

// Live counts the servers that exist at provider p's mock.
func (m *budgetMocks) Live(p apiv1.CloudProvider) int {
	switch p {
	case apiv1.CloudHetzner:
		return len(m.HZ.Live())
	case apiv1.CloudDigitalOcean:
		return len(m.DO.Live())
	case apiv1.CloudVultr:
		return len(m.VU.List())
	case apiv1.CloudLinode:
		return len(m.LI.LiveLinodes())
	case apiv1.CloudOVH:
		return len(m.OV.Live())
	}
	return -1
}

// Leftovers lists per-server resources still at provider p's mock that a
// deleted server must not leave behind (primary IPs, per-server
// firewalls, ports), plus any managed resource whose name is not ours.
// Shared managed firewalls (kept by design, contract v49 §8) are not
// leftovers but must carry an eridian name.
func (m *budgetMocks) Leftovers(p apiv1.CloudProvider) []string {
	var out []string
	switch p {
	case apiv1.CloudHetzner:
		m.HZ.Mu.Lock()
		for id := range m.HZ.IPs {
			out = append(out, "primary ip "+strconv.FormatInt(id, 10))
		}
		for _, f := range m.HZ.FWs {
			if !strings.HasPrefix(f.Name, "eridian-") {
				out = append(out, "firewall "+f.Name)
			}
		}
		m.HZ.Mu.Unlock()
	case apiv1.CloudDigitalOcean:
		for _, f := range m.DO.FirewallList() {
			if !strings.HasPrefix(f.Name, "eridian-") {
				out = append(out, "firewall "+f.Name)
			}
		}
	case apiv1.CloudVultr:
		for _, g := range m.VU.GroupList() {
			if !strings.HasPrefix(g.Description, "eridian-") {
				out = append(out, "firewall group "+g.Description)
			}
		}
	case apiv1.CloudLinode:
		// Linode firewalls are per server: none may stay.
		for _, f := range m.LI.LiveFirewalls() {
			out = append(out, "firewall "+f.Label)
		}
	case apiv1.CloudOVH:
		m.OV.Mu.Lock()
		for id, pt := range m.OV.Ports {
			if pt.DeviceID != "" {
				out = append(out, "port "+id)
			}
		}
		for _, g := range m.OV.Groups {
			if g.Name != ovh.DefaultGroup && !strings.HasPrefix(g.Name, "eridian-") {
				out = append(out, "security group "+g.Name)
			}
		}
		m.OV.Mu.Unlock()
	}
	return out
}

// NameserverOpen reports whether UDP/TCP 53 is open on instance id at
// provider p's mock (the adapter's card D5 mechanism per provider).
func (m *budgetMocks) NameserverOpen(p apiv1.CloudProvider, region, id string) bool {
	switch p {
	case apiv1.CloudHetzner:
		n, _ := strconv.ParseInt(id, 10, 64)
		return slices.Contains(m.HZ.FirewallNames(n), hetzner.DNSFirewall)
	case apiv1.CloudDigitalOcean:
		n, _ := strconv.Atoi(id)
		return slices.Contains(m.DO.TagsOf(n), digitalocean.DNSTag)
	case apiv1.CloudVultr:
		var group string
		for _, i := range m.VU.List() {
			if i.ID == id {
				group = i.FirewallGroupID
			}
		}
		for _, g := range m.VU.GroupList() {
			if g.ID == group {
				return strings.HasSuffix(g.Description, " dns")
			}
		}
	case apiv1.CloudLinode:
		n, _ := strconv.Atoi(id)
		if f := m.LI.FirewallOf(n); f != nil {
			for _, r := range f.Rules.Inbound {
				if strings.HasPrefix(r.Label, "eridian-dns-") {
					return true
				}
			}
		}
	case apiv1.CloudOVH:
		groups := m.OV.GroupNamed(region, ovh.DNSGroup)
		m.OV.Mu.Lock()
		defer m.OV.Mu.Unlock()
		for _, pt := range m.OV.Ports {
			if pt.DeviceID == id {
				for _, g := range groups {
					if slices.Contains(pt.Groups, g.ID) {
						return true
					}
				}
			}
		}
	}
	return false
}

// Lose makes the next create at p's mock happen but lose its answer.
func (m *budgetMocks) Lose(c budgetCase) {
	switch c.Provider {
	case apiv1.CloudHetzner:
		m.HZ.Mu.Lock()
		m.HZ.Lose[c.CreateOp]++
		m.HZ.Mu.Unlock()
	case apiv1.CloudDigitalOcean:
		m.DO.Set(func(s *digitaloceanmock.Server) { s.Lose[c.CreateOp]++ })
	case apiv1.CloudVultr:
		m.VU.Set(func(s *vultrmock.Server) { s.Lose[c.CreateOp]++ })
	case apiv1.CloudLinode:
		m.LI.Mu.Lock()
		m.LI.Lose[c.CreateOp]++
		m.LI.Mu.Unlock()
	case apiv1.CloudOVH:
		m.OV.Mu.Lock()
		m.OV.Lose[c.CreateOp]++
		m.OV.Mu.Unlock()
	}
}
