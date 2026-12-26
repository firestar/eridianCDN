package main

// End-to-end check of the five budget clouds through the real controller
// (card B7): controller.ServicesExtra with the real Hetzner Cloud,
// DigitalOcean, Vultr, Akamai Linode and OVHcloud adapters pointed at
// their API mocks on 127.0.0.1, simulated servers (cloudtest.VMs) and
// every step over the controller's HTTP API as the console and MCP call
// it. Per provider: store the token (or OVH user) as a stored credential,
// connect the account, estimate (native currency, included disk and
// traffic), create an edge with a lost create answer, pinned SSH host key
// (generated, OVH: console), install, enroll (approval auto), nameserver
// switch on and off (UDP/TCP 53 at the provider), delete the server and
// account with nothing left at the provider; a mitm-* server presenting
// another host key is refused; no USD rate refuses EUR providers; and a
// controller restart in the middle of five creates finishes each without
// a second server. Nothing leaves 127.0.0.1; nothing costs money.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/digitalocean/digitaloceanmock"
	"eridian/internal/cloud/hetzner/hetznermock"
	"eridian/internal/cloud/linode/linodemock"
	"eridian/internal/cloud/ovh/ovhmock"
	"eridian/internal/cloud/vultr/vultrmock"
	"eridian/internal/config"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
)

const e2ePassword = "budget-e2e-password"

type budgetHarness struct {
	t      *testing.T
	dir    string
	listen string
	cfg    *config.Config
	vms    *cloudtest.VMs
	pkgs   *cloudtest.Packages
	mocks  *budgetMocks
	rl     *requestLog
	c      *client

	stop func()
	done chan error
}

func freePort(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func newBudgetHarness(t *testing.T) *budgetHarness {
	h := &budgetHarness{t: t, dir: t.TempDir(), listen: freePort(t)}
	for _, d := range []string{"creds", filepath.Join("data", "controller")} {
		if err := os.MkdirAll(filepath.Join(h.dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.pkgs = cloudtest.NewPackages(t)
	h.vms = cloudtest.NewVMs(t, filepath.Join(h.dir, "vms"), "")
	t.Cleanup(h.vms.Stop)
	var list []map[string]string
	for _, p := range []struct{ os, arch, name string }{{"linux", "amd64", "eridian_1.4.0_amd64.deb"}, {"linux", "amd64", "eridian-1.4.0-1.x86_64.rpm"},
		{"linux", "arm64", "eridian_1.4.0_arm64.deb"}, {"linux", "arm64", "eridian-1.4.0-1.aarch64.rpm"}} {
		u, sum := h.pkgs.Add(p.name, []byte("e2e package "+p.name))
		list = append(list, map[string]string{"os": p.os, "arch": p.arch, "url": u, "sha256": sum})
	}
	doc := map[string]any{"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": filepath.Join(h.dir, "data"),
		"log": map[string]string{"level": "error"},
		"controller": map[string]any{"listen": h.listen, "public_url": "http://" + h.listen,
			"cloud": map[string]any{"enroll_timeout": "5m", "packages": list, "credentials": budgetMockCredentials(h.dir)}}}
	b, _ := json.Marshal(doc)
	path := filepath.Join(h.dir, "controller.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.cfg = cfg
	if h.rl, err = openRequestLog(filepath.Join(h.dir, "requests.jsonl")); err != nil {
		t.Fatal(err)
	}
	mctx, mstop := context.WithCancel(context.Background())
	if h.mocks, err = startBudgetMocks(mctx, h.rl, h.vms, filepath.Join(h.dir, "vms"), true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mstop(); h.mocks.Close(); h.rl.Close() })
	h.start()
	t.Cleanup(h.halt)

	h.c = newClient("http://" + h.listen)
	tok, err := os.ReadFile(filepath.Join(h.dir, "data", "controller", auth.TokenFileName))
	if err != nil {
		t.Fatal(err)
	}
	var sess apiv1.Session
	h.ok("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(tok)),
		Email: "owner@budget.test", DisplayName: "Owner", Password: e2ePassword}, &sess)
	h.c.csrf = sess.CSRFToken
	finishSetup(h.c)
	setEgress(h.c, []string{cloudtest.Egress})
	// A server presenting another host key than the controller-made one is
	// waited for until cloud.reach_timeout (its image key shows before
	// cloud-init installs ours; no credential is sent meanwhile): shorten
	// it so the mitm case ends in a minute.
	var s apiv1.Settings
	h.ok("GET", "/api/v1/settings/cluster", nil, &s)
	sd := s.Current
	if sd.Values == nil {
		sd.Values = map[string]json.RawMessage{}
	}
	sd.Values["cloud.reach_timeout"] = json.RawMessage(`"1m"`)
	h.okRev(t, "PUT", "/api/v1/settings/cluster", sd.Revision, sd, nil)
	return h
}

// start runs the real controller on h.listen with the mocked adapters.
func (h *budgetHarness) start() {
	ctx, stop := context.WithCancel(context.Background())
	// Controller log: ERIDIAN_E2E_LOG names a file (debugging); else discarded.
	clog := slog.New(slog.DiscardHandler)
	if p := os.Getenv("ERIDIAN_E2E_LOG"); p != "" {
		if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			h.t.Cleanup(func() { f.Close() })
			clog = slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug}))
		}
	}
	svcs := controller.ServicesExtra(h.cfg, clog, controller.Extras{CloudProviders: h.mocks.Providers(),
		CloudInstaller: h.vms, CloudHTTPClient: h.pkgs.Client()})
	h.stop, h.done = stop, make(chan error, 1)
	go func() { h.done <- (&lifecycle.Group{Logger: clog, ShutdownTimeout: 10 * time.Second}).Run(ctx, svcs...) }()
	base := "http://" + h.listen
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		err := newClient(base).do("GET", "/healthz", nil, nil, nil)
		if err == nil {
			return
		}
		select {
		case e := <-h.done:
			h.t.Fatalf("controller stopped: %v", e)
		default:
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("controller not healthy: %v", err)
		}
	}
}

func (h *budgetHarness) halt() {
	if h.stop == nil {
		return
	}
	h.stop()
	select {
	case <-h.done:
	case <-time.After(30 * time.Second):
		h.t.Error("controller did not stop")
	}
	h.stop = nil
}

func (h *budgetHarness) ok(method, path string, body, out any) {
	h.t.Helper()
	if err := h.c.do(method, path, body, out, nil); err != nil {
		h.t.Fatal(err)
	}
}

func (h *budgetHarness) okRev(t *testing.T, method, path string, rev uint64, body, out any) {
	t.Helper()
	var hdr map[string]string
	if rev != 0 {
		hdr = map[string]string{"If-Match": apiv1.ETag(rev)}
	}
	if err := h.c.do(method, path, body, out, hdr); err != nil {
		t.Fatal(err)
	}
}

func (h *budgetHarness) provision(t *testing.T, id string) apiv1.CloudProvision {
	t.Helper()
	var p apiv1.CloudProvision
	if err := h.c.do("GET", "/api/v1/cloud-provisions/"+id, nil, &p, nil); err != nil {
		t.Fatal(err)
	}
	return p
}

func (h *budgetHarness) waitFor(t *testing.T, id, what string, cond func(apiv1.CloudProvision) bool) apiv1.CloudProvision {
	t.Helper()
	var p apiv1.CloudProvision
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if p = h.provision(t, id); cond(p) {
			return p
		}
	}
	b, _ := json.MarshalIndent(p, "", " ")
	t.Fatalf("timed out waiting for %s; last: %s", what, b)
	return p
}

func eventuallyT(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); !cond(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// secretOf is the stored-credential data the console sends per provider.
func secretOf(p apiv1.CloudProvider) map[string]string {
	switch p {
	case apiv1.CloudHetzner:
		return map[string]string{"api_token": hetznermock.Token}
	case apiv1.CloudDigitalOcean:
		return map[string]string{"api_token": digitaloceanmock.Token}
	case apiv1.CloudVultr:
		return map[string]string{"api_token": vultrmock.Key}
	case apiv1.CloudLinode:
		return map[string]string{"api_token": linodemock.FixtureToken}
	}
	return map[string]string{"user_name": ovhmock.User, "password": ovhmock.Password, "project_id": ovhmock.ProjectID,
		"auth_url": "https://auth.cloud.ovh.net/v3", "subsidiary": "IE"}
}

func (h *budgetHarness) request(c budgetCase, account, prefix, key string) apiv1.CloudProvisionRequest {
	return apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: account, Region: c.Region, Image: c.Image,
		Size: c.Size, Network: c.Network, DiskGiB: 10, Quantity: 1, NamePrefix: prefix, Roles: []apiv1.Role{apiv1.RoleEdge},
		MaxAttempts: 1, Approval: apiv1.CloudApprovalAuto, IdempotencyKey: key}
}

// create estimates req and creates it with the confirmed amounts.
func (h *budgetHarness) create(t *testing.T, req apiv1.CloudProvisionRequest) (apiv1.CloudEstimate, apiv1.CloudProvision) {
	t.Helper()
	var est apiv1.CloudEstimate
	h.okRev(t, "POST", "/api/v1/cloud-provisions/estimate", 0, req, &est)
	req.ConfirmMonthlyUSDMicros, req.ConfirmCurrencyRate, req.ConfirmHighCost = est.MonthlyUSDMicros, est.CurrencyRate, est.HighCost
	var p apiv1.CloudProvision
	h.okRev(t, "POST", "/api/v1/cloud-provisions", 0, req, &p)
	return est, p
}

func (h *budgetHarness) setNameserver(t *testing.T, node string, on bool) {
	t.Helper()
	path := "/api/v1/nodes/" + node + "/agent-settings"
	var rec apiv1.NodeAgentSettings
	h.okRev(t, "GET", path, 0, nil, &rec)
	vals := map[string]json.RawMessage{}
	for k, v := range rec.Override.Values {
		vals[k] = v
	}
	vals[apiv1.NodeKeyNameserverEnabled] = json.RawMessage(fmt.Sprint(on))
	body := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: vals, Note: "budget e2e"}
	h.okRev(t, "PUT", path, rec.Override.Revision, body, nil)
}

// removeServer deletes server 1 of p at the provider and waits for it.
func (h *budgetHarness) removeServer(t *testing.T, c budgetCase, id string) {
	t.Helper()
	p := h.provision(t, id)
	// An approved node is taken out of the cluster first (the controller
	// refuses to delete the server of an approved node).
	if node := p.Servers[0].NodeID; node != "" {
		var n struct {
			Membership string `json:"membership"`
			Revision   uint64 `json:"revision"`
		}
		h.okRev(t, "GET", "/api/v1/nodes/"+node, 0, nil, &n)
		if n.Membership == string(apiv1.MembershipApproved) {
			h.okRev(t, "POST", "/api/v1/nodes/"+node+"/revoke", n.Revision, nil, nil)
		}
		p = h.provision(t, id)
	}
	h.okRev(t, "POST", "/api/v1/cloud-provisions/"+id+"/servers/1/remove", p.Revision, nil, nil)
	h.waitFor(t, id, "server deleted", func(p apiv1.CloudProvision) bool { return p.Servers[0].State == apiv1.CloudServerDeleted })
	eventuallyT(t, "nothing live at "+string(c.Provider), 30*time.Second, func() bool { return h.mocks.Live(c.Provider) == 0 })
	if left := h.mocks.Leftovers(c.Provider); len(left) != 0 {
		t.Fatalf("left behind at %s: %v", c.Provider, left)
	}
}

func TestBudgetCloudsEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end: several minutes")
	}
	h := newBudgetHarness(t)
	cases := budgetCases()

	// Every provider is offered with its capabilities.
	var pp apiv1.CloudProviderPage
	h.ok("GET", "/api/v1/cloud-providers", nil, &pp)
	offered := map[apiv1.CloudProvider]apiv1.CloudProviderInfo{}
	for _, p := range pp.Items {
		offered[p.Provider] = p
	}
	for _, c := range cases {
		if p, ok := offered[c.Provider]; !ok || !p.Available {
			t.Fatalf("%s not offered: %+v", c.Provider, pp.Items)
		}
	}

	// Add accounts: the secret is stored on the controller (console path),
	// the account names the stored credential.
	accounts := map[apiv1.CloudProvider]apiv1.CloudAccount{}
	creds := map[apiv1.CloudProvider]apiv1.StoredCredential{}
	for _, c := range cases {
		data, _ := json.Marshal(secretOf(c.Provider))
		var sc apiv1.StoredCredential
		h.ok("POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
			Kind: "cloud." + string(c.Provider), Name: c.Account, Data: data, CredentialReauth: apiv1.CredentialReauth{Password: e2ePassword}}, &sc)
		creds[c.Provider] = sc
		var a apiv1.CloudAccount
		h.ok("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: c.Provider,
			Name: c.Account, CredentialRef: sc.ID}, &a)
		if a.Status != apiv1.CloudConnected {
			t.Fatalf("%s account: %+v", c.Provider, a)
		}
		accounts[c.Provider] = a
	}

	// No USD rate: EUR providers show native prices and refuse to create.
	for _, c := range cases {
		req := h.request(c, accounts[c.Provider].ID, "norate", "norate-"+string(c.Provider))
		var est apiv1.CloudEstimate
		h.okRev(t, "POST", "/api/v1/cloud-provisions/estimate", 0, req, &est)
		if c.Currency == "USD" {
			if est.CurrencyRateMissing || est.MonthlyUSDMicros == 0 {
				t.Fatalf("%s (USD) estimate: %+v", c.Provider, est)
			}
			continue
		}
		if !est.CurrencyRateMissing || est.NativeCurrency != c.Currency || est.MonthlyNativeMicros == 0 {
			t.Fatalf("%s estimate without rate: %+v", c.Provider, est)
		}
		req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
		err := h.c.do("POST", "/api/v1/cloud-provisions", req, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "currency_rate_missing") {
			t.Fatalf("%s create without a rate: %v", c.Provider, err)
		}
		if h.mocks.Live(c.Provider) != 0 {
			t.Fatalf("%s: a server was created without a rate", c.Provider)
		}
	}
	var cs apiv1.CloudSettings
	h.ok("GET", "/api/v1/cloud-settings", nil, &cs)
	cs.CurrencyRates = map[string]string{"EUR": "1.08"}
	h.okRev(t, "PUT", "/api/v1/cloud-settings", cs.Revision, cs, nil)

	// Full flow per provider, one after the other: the Hetzner,
	// DigitalOcean and Vultr mocks hand out addresses from the same
	// 203.0.113.0/24, and the simulated servers are keyed by address.
	t.Run("flow", func(t *testing.T) {
		for _, c := range cases {
			t.Run(string(c.Provider), func(t *testing.T) {
				acc := accounts[c.Provider]
				// The create answer is lost once: the adapter finds the
				// server by its token instead of making a second one.
				h.mocks.Lose(c)
				est, p := h.create(t, h.request(c, acc.ID, "e2e-"+string(c.Provider), "flow-"+string(c.Provider)))
				if !est.DiskIncluded || est.DiskGiB <= 10 || est.Firewall == nil || len(est.Firewall.Entries) == 0 {
					t.Fatalf("estimate: %+v", est)
				}
				if c.Currency == "EUR" && (est.NativeCurrency != "EUR" || est.CurrencyRate != "1.08" || est.MonthlyUSDMicros <= est.MonthlyNativeMicros) {
					t.Fatalf("EUR estimate: %+v", est)
				}
				if c.Provider != apiv1.CloudOVH && est.IncludedTrafficBytes == nil {
					t.Fatalf("included traffic missing: %+v", est)
				}
				p = h.waitFor(t, p.ID, "completed", func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudCompleted })
				if n := h.mocks.Live(c.Provider); n != 1 {
					t.Fatalf("%d servers at the provider after a lost create answer, want 1", n)
				}
				sv := p.Servers[0]
				if sv.NodeID == "" || sv.Membership != apiv1.MembershipApproved || sv.Delivery != apiv1.DeliveryHeld ||
					sv.HostKeySource != c.HostKeyMode || sv.Bootstrap != apiv1.BootstrapRevoked || sv.HostKey == "" {
					t.Fatalf("server: %+v", sv)
				}
				vm := h.vms.Get(sv.Address)
				if vm == nil || vm.Installed == "" || !vm.Revoked || vm.HostKey != sv.HostKey {
					t.Fatalf("vm: %+v server %+v", vm, sv)
				}
				if c.HostKeyMode == apiv1.HostKeyGenerated && (!vm.GeneratedHostKey || sv.HostKeyRotation != apiv1.HostKeyReplaced || vm.Rotations != 1) {
					t.Fatalf("generated host key not replaced: %+v vm %+v", sv, vm)
				}

				// Nameserver switch on, then off: UDP/TCP 53 follow.
				h.setNameserver(t, sv.NodeID, true)
				eventuallyT(t, "port 53 open", 2*time.Minute, func() bool { return h.mocks.NameserverOpen(c.Provider, c.Region, sv.InstanceID) })
				h.setNameserver(t, sv.NodeID, false)
				eventuallyT(t, "port 53 closed", 2*time.Minute, func() bool { return !h.mocks.NameserverOpen(c.Provider, c.Region, sv.InstanceID) })

				h.removeServer(t, c, p.ID)

				// A server presenting another host key than the pinned
				// one is refused and deleted.
				_, q := h.create(t, h.request(c, acc.ID, "mitm-"+string(c.Provider), "mitm-"+string(c.Provider)))
				q = h.waitFor(t, q.ID, "mitm refused", func(p apiv1.CloudProvision) bool {
					return p.State == apiv1.CloudFailed && p.Cleanup == "done"
				})
				if msg := q.Error + q.Servers[0].Error; !strings.Contains(msg, "not the pinned") || !strings.Contains(msg, "not sending credentials") {
					t.Fatalf("mitm error: %q / %q", q.Error, q.Servers[0].Error)
				}
				if v := h.vms.Get(q.Servers[0].Address); v != nil && v.Installed != "" {
					t.Fatal("installed on a server with the wrong host key")
				}
				eventuallyT(t, "mitm server deleted", 30*time.Second, func() bool { return h.mocks.Live(c.Provider) == 0 })
			})
		}
	})
	// Controller restart in the middle of a create, per provider (the mock
	// empty first, so a second server would show).
	for _, c := range cases {
		t.Run("restart/"+string(c.Provider), func(t *testing.T) {
			eventuallyT(t, "no server left", 2*time.Minute, func() bool { return h.mocks.Live(c.Provider) == 0 })
			_, p := h.create(t, h.request(c, accounts[c.Provider].ID, "rs-"+string(c.Provider), "restart-"+string(c.Provider)))
			eventuallyT(t, "create under way", time.Minute, func() bool {
				return h.provision(t, p.ID).Servers[0].InstanceID != "" || h.mocks.Live(c.Provider) > 0
			})
			h.halt()
			h.start()
			h.waitFor(t, p.ID, "completed after restart", func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudCompleted })
			if n := h.mocks.Live(c.Provider); n != 1 {
				t.Fatalf("%d servers after a restart mid-create, want 1", n)
			}
			h.removeServer(t, c, p.ID)
		})
	}

	// Delete the accounts and credentials; nothing is left anywhere.
	for _, c := range cases {
		var a apiv1.CloudAccount
		h.ok("GET", "/api/v1/cloud-accounts/"+accounts[c.Provider].ID, nil, &a)
		h.okRev(t, "DELETE", "/api/v1/cloud-accounts/"+a.ID, a.Revision, nil, nil)
		// Deleting the last account using a stored credential deletes it.
		sc := creds[c.Provider]
		if err := h.c.do("GET", "/api/v1/credentials/"+sc.ID, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatalf("%s stored credential after its account was deleted: %v", c.Provider, err)
		}
		if n, left := h.mocks.Live(c.Provider), h.mocks.Leftovers(c.Provider); n != 0 || len(left) != 0 {
			t.Fatalf("%s at the end: %d servers, %v", c.Provider, n, left)
		}
	}

	// The provider request log never shows a token, password or boot data.
	h.rl.mu.Lock()
	_ = h.rl.f.Sync()
	h.rl.mu.Unlock()
	data, err := os.ReadFile(h.rl.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append(budgetSecretMarks(), "erdn1.", "PRIVATE KEY", "ERIDIAN_HOSTKEY") {
		if strings.Contains(string(data), s) {
			t.Fatalf("request log leaks %q", s)
		}
	}
	for _, c := range cases {
		if !strings.Contains(string(data), `"provider":"`+string(c.Provider)+`"`) {
			t.Fatalf("no %s call logged", c.Provider)
		}
	}
	t.Logf("provider calls logged: %d", strings.Count(string(data), "\n"))
}
