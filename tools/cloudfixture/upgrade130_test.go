package main

// Upgrade from 1.3.0 (card B7): ERIDIAN_UPGRADE_FROM names a stopped 1.3.0
// tools/cloudfixture directory (controller.json, creds/, data/ and a
// before.json dump of its accounts, provisions and nodes taken while it
// ran). The 1.4.0 controller starts on a copy of that data directory with
// fake AWS/Azure/GCP providers (as the 1.3.0 fixture used) plus the five
// budget mocks: every account, provision, server and node is still there
// unchanged, the 1.3.0 accounts still check and estimate, the new
// providers and currency rates work next to them, and no migration is
// needed. Nothing leaves 127.0.0.1.

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/config"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
)

func TestUpgradeFrom130(t *testing.T) {
	from := os.Getenv("ERIDIAN_UPGRADE_FROM")
	if from == "" {
		t.Skip("set ERIDIAN_UPGRADE_FROM to a stopped 1.3.0 cloudfixture directory")
	}
	var before struct {
		Accounts   []apiv1.CloudAccount   `json:"accounts"`
		Provisions []apiv1.CloudProvision `json:"provisions"`
		Nodes      []apiv1.NodeIdentity   `json:"nodes"`
		Version    map[string]any         `json:"version"`
	}
	b, err := os.ReadFile(filepath.Join(from, "before.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &before); err != nil {
		t.Fatal(err)
	}
	if len(before.Accounts) == 0 || len(before.Provisions) == 0 {
		t.Fatalf("1.3.0 dump has %d accounts, %d provisions", len(before.Accounts), len(before.Provisions))
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	// os.CopyFS does not keep modes: restore owner-only files (credential
	// files must be 0600) and directories.
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, 0o700)
		}
		return os.Chmod(p, 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	// The 1.3.0 configuration, pointed at the copy, plus the budget
	// mocks' credentials.
	var doc map[string]any
	b, err = os.ReadFile(filepath.Join(dir, "controller.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	// The listen address stays the 1.3.0 one: the console-set listener
	// (runtime setting in the database, card ST5) wins over the file.
	doc["data_dir"] = filepath.Join(dir, "data")
	ctl := doc["controller"].(map[string]any)
	listen, _ := ctl["listen"].(string)
	cc := ctl["cloud"].(map[string]any)
	var creds []any
	for _, c := range cc["credentials"].([]any) {
		m := c.(map[string]any)
		m["file"] = filepath.Join(dir, "creds", filepath.Base(m["file"].(string)))
		creds = append(creds, m)
	}
	for _, c := range budgetMockCredentials(dir) {
		creds = append(creds, c)
	}
	cc["credentials"] = creds
	b, _ = json.Marshal(doc)
	cfgPath := filepath.Join(dir, "controller.json")
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, nil)
	if err != nil {
		t.Fatalf("1.3.0 configuration does not load in 1.4.0: %v", err)
	}

	vms := cloudtest.NewVMs(t, filepath.Join(dir, "vms14"), "")
	t.Cleanup(vms.Stop)
	fixtureVMs = vms
	var providers []cloud.Provider
	for _, p := range []struct {
		id      apiv1.CloudProvider
		secret  string
		catalog apiv1.CloudCatalog
	}{{apiv1.CloudAWS, awsSecret, awsCatalog()}, {apiv1.CloudAzure, azureSecret, azureCatalog()}, {apiv1.CloudGCP, gcpSecret, gcpCatalog()}} {
		fp := provider(p.id, p.secret, p.catalog, dir)
		t.Cleanup(fp.Close)
		providers = append(providers, fp)
	}
	mctx, mstop := context.WithCancel(context.Background())
	bm, err := startBudgetMocks(mctx, nil, vms, filepath.Join(dir, "vms14"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mstop(); bm.Close() })
	providers = append(providers, bm.Providers()...)

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	logPath := filepath.Join(dir, "controller.log")
	lf, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lf.Close() })
	clog := slog.New(slog.NewTextHandler(lf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logTail := func() string {
		b, _ := os.ReadFile(logPath)
		if len(b) > 3000 {
			b = b[len(b)-3000:]
		}
		return string(b)
	}
	svcs := controller.ServicesExtra(cfg, clog, controller.Extras{CloudProviders: providers, CloudInstaller: vms})
	go func() { done <- (&lifecycle.Group{Logger: clog, ShutdownTimeout: 10 * time.Second}).Run(ctx, svcs...) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("controller: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("controller did not stop")
		}
	})
	c := newClient("http://" + listen)
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		err := c.do("GET", "/healthz", nil, nil, nil)
		if err == nil {
			break
		}
		select {
		case e := <-done:
			t.Fatalf("1.4.0 controller on the 1.3.0 data directory stopped: %v\n%s", e, logTail())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("1.4.0 controller on the 1.3.0 data directory is not healthy: %v\n%s", err, logTail())
		}
	}
	var sess apiv1.Session
	if err := c.do("POST", "/api/v1/session", apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@cloud.test", Password: "cloud-fixture-password"}, &sess, nil); err != nil {
		t.Fatal(err)
	}
	c.csrf = sess.CSRFToken
	ok := func(method, path string, rev uint64, body, out any) {
		t.Helper()
		var hdr map[string]string
		if rev != 0 {
			hdr = map[string]string{"If-Match": apiv1.ETag(rev)}
		}
		if err := c.do(method, path, body, out, hdr); err != nil {
			t.Fatal(err)
		}
	}

	// Accounts, provisions and nodes are all there, unchanged.
	var ap apiv1.Page[apiv1.CloudAccount]
	ok("GET", "/api/v1/cloud-accounts", 0, nil, &ap)
	got := map[string]apiv1.CloudAccount{}
	for _, a := range ap.Items {
		got[a.ID] = a
	}
	for _, a := range before.Accounts {
		g, found := got[a.ID]
		if !found || g.Provider != a.Provider || g.Name != a.Name || g.CredentialRef != a.CredentialRef || g.Status != a.Status {
			t.Errorf("account %s (%s) after upgrade: %+v", a.ID, a.Name, g)
		}
	}
	var pp apiv1.Page[apiv1.CloudProvision]
	ok("GET", "/api/v1/cloud-provisions", 0, nil, &pp)
	gotP := map[string]apiv1.CloudProvision{}
	for _, p := range pp.Items {
		gotP[p.ID] = p
	}
	servers := 0
	for _, p := range before.Provisions {
		g, found := gotP[p.ID]
		// A provision still running in 1.3.0 resumes in 1.4.0 (its job was
		// interrupted by the stop) and may move on: only finished ones must
		// be unchanged.
		same := g.State == p.State || !p.State.Terminal()
		if !found || !same || len(g.Servers) != len(p.Servers) || g.Estimate.MonthlyUSDMicros != p.Estimate.MonthlyUSDMicros ||
			g.Estimate.NativeCurrency != "" {
			t.Errorf("provision %s after upgrade: %+v", p.ID, g)
			continue
		}
		if !p.State.Terminal() {
			t.Logf("provision %s was %s in 1.3.0, resumed in 1.4.0: %s (%s)", p.ID, p.State, g.State, g.Error)
		}
		for i, s := range p.Servers {
			gs := g.Servers[i]
			if gs.InstanceID != s.InstanceID || gs.NodeID != s.NodeID || gs.HostKey != s.HostKey || gs.HostKeySource != s.HostKeySource {
				t.Errorf("provision %s server %d: %+v, was %+v", p.ID, i+1, gs, s)
			}
			servers++
		}
	}
	var np apiv1.Page[apiv1.NodeIdentity]
	ok("GET", "/api/v1/nodes", 0, nil, &np)
	gotN := map[string]apiv1.NodeIdentity{}
	for _, n := range np.Items {
		gotN[n.ID] = n
	}
	for _, n := range before.Nodes {
		if g, found := gotN[n.ID]; !found || g.Membership != n.Membership || g.Fingerprint != n.Fingerprint {
			t.Errorf("node %s after upgrade: %+v", n.ID, g)
		}
	}
	providersSeen := map[apiv1.CloudProvider]bool{}
	for _, p := range before.Provisions {
		for _, a := range before.Accounts {
			if a.ID == p.AccountID {
				providersSeen[a.Provider] = true
			}
		}
	}
	t.Logf("1.3.0 data: %d accounts, %d provisions (%d servers, providers %v), %d nodes, version %v",
		len(before.Accounts), len(before.Provisions), servers, providersSeen, len(before.Nodes), before.Version["version"])

	// The 1.3.0 accounts still check and estimate; cloud settings have no
	// rates yet.
	for _, a := range before.Accounts {
		if a.Status != apiv1.CloudConnected {
			continue
		}
		var res apiv1.CloudAccount
		ok("POST", "/api/v1/cloud-accounts/"+a.ID+"/check", 0, nil, &res)
		if res.Status != apiv1.CloudConnected {
			t.Errorf("check of 1.3.0 account %s: %+v", a.Name, res)
		}
	}
	for _, p := range before.Provisions {
		req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: p.AccountID, Region: p.Region, Image: p.Image,
			Size: p.Size, Network: p.Network, DiskGiB: p.DiskGiB, Quantity: p.Quantity, NamePrefix: p.NamePrefix, Roles: p.Roles}
		var est apiv1.CloudEstimate
		ok("POST", "/api/v1/cloud-provisions/estimate", 0, req, &est)
		if est.MonthlyUSDMicros == 0 || est.NativeCurrency != "" || est.CurrencyRateMissing {
			t.Errorf("estimate of 1.3.0 request %s: %+v", p.ID, est)
		}
	}
	var cs apiv1.CloudSettings
	ok("GET", "/api/v1/cloud-settings", 0, nil, &cs)
	if len(cs.CurrencyRates) != 0 {
		t.Fatalf("rates after upgrade: %v", cs.CurrencyRates)
	}

	// The new providers are offered and work next to the old accounts.
	var prov apiv1.CloudProviderPage
	ok("GET", "/api/v1/cloud-providers", 0, nil, &prov)
	avail := 0
	for _, p := range prov.Items {
		if p.Available {
			avail++
		}
	}
	if avail != 8 {
		t.Fatalf("%d providers available after upgrade, want 8: %+v", avail, prov.Items)
	}
	cs.CurrencyRates = map[string]string{"EUR": "1.08"}
	ok("PUT", "/api/v1/cloud-settings", cs.Revision, cs, nil)
	var hz apiv1.CloudAccount
	ok("POST", "/api/v1/cloud-accounts", 0, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest, Provider: apiv1.CloudHetzner,
		Name: "Hetzner after upgrade", CredentialRef: "hetzner-mock"}, &hz)
	c0 := budgetCases()[0]
	var est apiv1.CloudEstimate
	ok("POST", "/api/v1/cloud-provisions/estimate", 0, apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: hz.ID,
		Region: c0.Region, Image: c0.Image, Size: c0.Size, Network: c0.Network, DiskGiB: 10, Quantity: 1}, &est)
	if est.NativeCurrency != "EUR" || est.CurrencyRate != "1.08" || !est.DiskIncluded {
		t.Fatalf("hetzner estimate after upgrade: %+v", est)
	}
	ok("DELETE", "/api/v1/cloud-accounts/"+hz.ID, hz.Revision, nil, nil)
	if !strings.HasPrefix(string(hz.Provider), "hetzner") {
		t.Fatalf("account %+v", hz)
	}
}
