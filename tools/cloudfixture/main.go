// Command cloudfixture starts an isolated controller for browser testing
// the cloud accounts and provisioning console (card 34). The controller is
// the real one (controller.ServicesExtra) and private (card PD2): it has no
// node listener, so nothing can connect to it. Only the provider adapters
// and the SSH/WinRM installer are replaced: fake providers registered as
// aws, azure and gcp offer provider-shaped catalogs and prices, and each
// "instance" boots by running its first-boot script on a simulated server
// (internal/cloud/cloudtest) that the controller dials with the one-time
// credential, installs from its package store (served on 127.0.0.1) and
// enrolls over the server's control listener. Nothing leaves 127.0.0.1
// and nothing costs money.
//
// Behaviour by server name prefix, for exercising the job controls:
//
//	flaky-*        first generation fails before it runs (provision fails; Retry recreates and succeeds)
//	slow-*         boots after 2 minutes (time to Cancel; cleanup deletes the instance)
//	unreachable-*  the controller cannot reach it (fails after cloud.reach_timeout and is deleted)
//	mitm-*         presents a host key other than the one on its console (fails, audited)
//	other          runs after about 3 seconds
//
//	go run ./tools/cloudfixture -dir .fixture/cloud
//
// Readiness: -packages all (default; every package served by the fixture,
// verified by sha256) or none (only Eridian images may provision, the
// seed provision is skipped); -egress sets cloud.egress_addresses (empty:
// unknown, a blocking banner; no seed).
// Console credentials whose secret contains "limited" authenticate but
// miss permissions (GCP: a disabled API with an enable link); "unverified"
// pass with permissions listed as not verified; "connectfail" passes
// the test but fails when the account connects.
//
// -mock-apis (card CS8) replaces the fake providers with the real AWS,
// Azure and GCP adapters pointed at in-process mock provider APIs on
// 127.0.0.1 (internal/cloud/*/…mock, the adapters' own test mocks): a
// create sends the real security group / NSG / firewall requests, DryRun
// probes and ARM / Compute payloads; each call is recorded, secrets
// redacted, in <dir>/requests.jsonl. Instances boot as simulated servers
// from the controller's first-boot script. Console-entered credentials
// must then be the mocks' fixture identities; the fake-only secret
// keywords above do not apply. No seed provision is created.
//
//	go run ./tools/cloudfixture -dir .fixture/cloud-mock -mock-apis
//
// It prints the console URL and owner credentials, then runs until killed.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
)

var (
	dir      = flag.String("dir", ".fixture/cloud", "fixture directory (wiped first)")
	listen   = flag.String("listen", "127.0.0.1:7490", "console/API listener (the controller has no node listener)")
	email    = flag.String("email", "owner@cloud.test", "owner email")
	password = flag.String("password", "cloud-fixture-password", "owner password (fixture only)")
	pkgMode  = flag.String("packages", "all", "first-boot packages: all or none")
	largeN   = flag.Int("large-catalog", 0, "AWS, Azure and GCP offer a catalog v2 (fake.Regional) with this many sizes per region, unavailable regions and every curated image family (0: provider-shaped v1 catalogs)")
	priceLag = flag.Duration("price-delay", 4*time.Second, "with -large-catalog: how long the first price load takes (sizes show price loading meanwhile)")
	egress   = flag.String("egress", cloudtest.Egress, "controller egress addresses (comma separated) for cloud.egress_addresses; empty: unknown")
	mockAPI  = flag.Bool("mock-apis", false, "real AWS/Azure/GCP adapters against in-process mock provider APIs on 127.0.0.1 (request log: <dir>/requests.jsonl)")
)

// fixtureVMs are the simulated cloud servers (card PD2).
var fixtureVMs *cloudtest.VMs
// Fake credential secrets (fixture only; never real keys).
const (
	awsSecret   = "fixture-aws-secret-0001"
	azureSecret = "fixture-azure-secret-0001"
	gcpSecret   = "fixture-gcp-secret-0001"
)

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	abs, err := filepath.Abs(*dir)
	must(err)
	must(os.RemoveAll(abs))
	must(os.MkdirAll(filepath.Join(abs, "creds"), 0o700))
	data := filepath.Join(abs, "data")
	cred := func(name, account, secret string) string {
		p := filepath.Join(abs, "creds", name+".json")
		b, _ := json.Marshal(fake.Credential{Account: account, Secret: secret})
		must(os.WriteFile(p, b, 0o600))
		return p
	}
	creds := []map[string]any{
		{"name": "aws-sandbox", "provider": "aws", "file": cred("aws-sandbox", "123456789012", awsSecret)},
		{"name": "aws-legacy", "provider": "aws", "file": cred("aws-legacy", "210987654321", awsSecret)},
		{"name": "azure-dev", "provider": "azure", "file": cred("azure-dev", "sub-7f3a-dev", azureSecret)},
		{"name": "gcp-demo", "provider": "gcp", "file": cred("gcp-demo", "eridian-demo-project", gcpSecret)},
		{"name": "gcp-staging", "provider": "gcp", "file": cred("gcp-staging", "eridian-staging", gcpSecret)},
		// ST2 gap: an older credential file still holding allow-lists; they
		// move into the account's settings when the account connects.
		{"name": "aws-allowlists", "provider": "aws", "file": credWith(abs, "aws-allowlists", "345678901234", awsSecret,
			map[string]any{"instance_types": []string{"t3.medium", "m7g.large"}, "regions": []string{"us-east-1", "eu-central-1"}})},
	}
	if *mockAPI {
		creds = append(mockCredentials(abs), budgetMockCredentials(abs)...)
	}
	// The package store's sources: real files the controller downloads
	// from 127.0.0.1 and verifies (servers never download anything).
	tb := &fixtureTB{dir: abs}
	pkgs := cloudtest.NewPackages(tb)
	vms := cloudtest.NewVMs(tb, filepath.Join(abs, "vms"), "")
	fixtureVMs = vms
	defer vms.Stop()
	cloudCfg := map[string]any{"enroll_timeout": "5m", "credentials": creds}
	if *pkgMode == "all" {
		var list []map[string]string
		for _, p := range []struct{ os, arch, name string }{{"linux", "amd64", "eridian_1.4.2_amd64.deb"}, {"linux", "amd64", "eridian-1.4.2-1.x86_64.rpm"},
			{"linux", "arm64", "eridian_1.4.2_arm64.deb"}, {"linux", "arm64", "eridian-1.4.2-1.aarch64.rpm"}, {"windows", "amd64", "Eridian-Node-1.4.2-x64.msi"}} {
			u, sum := pkgs.Add(p.name, []byte("fixture package "+p.name))
			list = append(list, map[string]string{"os": p.os, "arch": p.arch, "url": u, "sha256": sum})
		}
		cloudCfg["packages"] = list
	}
	cfgDoc := map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": data,
		"log": map[string]string{"level": "warn"},
		"controller": map[string]any{
			"listen": *listen, "public_url": "http://" + *listen,
			"cloud": cloudCfg,
		},
	}
	cfgPath := filepath.Join(abs, "controller.json")
	b, _ := json.MarshalIndent(cfgDoc, "", "  ")
	must(os.WriteFile(cfgPath, b, 0o600))
	cfg, err := config.Load(cfgPath, nil)
	must(err)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	providers := []*fake.Provider{
		provider(apiv1.CloudAWS, awsSecret, awsCatalog(), abs),
		provider(apiv1.CloudAzure, azureSecret, azureCatalog(), abs),
		provider(apiv1.CloudGCP, gcpSecret, gcpCatalog(), abs),
	}
	extra := make([]cloud.Provider, len(providers))
	for i, p := range providers {
		extra[i] = p
		defer p.Close()
	}
	if *largeN > 0 {
		// Catalog v2 (card CS6): the AWS adapter lists regions first and
		// loads one region's large catalog on demand; prices arrive after
		// -price-delay.
		r := fake.NewRegional(awsSecret, *largeN)
		configure(r.Provider, apiv1.CloudAWS, r.Provider.Offer, abs)
		gate := make(chan struct{})
		r.SetRegional(func(r *fake.Regional) { r.PriceGate = gate })
		go func() { time.Sleep(*priceLag); close(gate) }()
		defer r.Close()
		extra[0] = r
		// GCP (card CS4): zones as regions, every machine type family
		// (GPU, Hyperdisk-only disabled), every public image family.
		g := fake.NewRegional(gcpSecret, 0)
		configure(g.Provider, apiv1.CloudGCP, g.Provider.Offer, abs)
		gcpLarge(g, *largeN)
		gate2 := make(chan struct{})
		g.SetRegional(func(r *fake.Regional) { r.PriceGate = gate2 })
		go func() { time.Sleep(*priceLag); close(gate2) }()
		defer g.Close()
		extra[2] = g
		// Azure (card CS3): every location with display names, one without
		// a subnet, restricted sizes, a plan image awaiting terms.
		az := fake.NewRegional(azureSecret, 0)
		configure(az.Provider, apiv1.CloudAzure, az.Provider.Offer, abs)
		azureLarge(az, *largeN)
		gate3 := make(chan struct{})
		az.SetRegional(func(r *fake.Regional) { r.PriceGate = gate3 })
		go func() { time.Sleep(*priceLag); close(gate3) }()
		defer az.Close()
		extra[1] = az
	}
	if *mockAPI {
		if *largeN > 0 {
			log.Fatal("-mock-apis and -large-catalog cannot be combined")
		}
		if *budgetList != "" {
			log.Fatal("-mock-apis already runs the real budget adapters against their mocks; drop -budget")
		}
		mocks, err := startMockAPIs(ctx, abs, vms)
		must(err)
		defer mocks.Close()
		extra = mocks.Providers()
		log.Printf("mock provider APIs: aws %s  azure %s  gcp %s  requests: %s", mocks.URLs["aws"], mocks.URLs["azure"], mocks.URLs["gcp"], mocks.Log.Path)
		// Card B7: the five budget adapters against their mocks.
		bm, err := startBudgetMocks(ctx, mocks.Log, vms, filepath.Join(abs, "vms"), false)
		must(err)
		defer bm.Close()
		extra = append(extra, bm.Providers()...)
		log.Printf("budget mock APIs: %v", bm.URL)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	// Card B6: budget cloud fakes (-budget), before the services register credential kinds.
	extra = append(extra, budgetProviders(abs)...)
	svcs := controller.ServicesExtra(cfg, logger, controller.Extras{CloudProviders: extra, CloudInstaller: vms, CloudHTTPClient: pkgs.Client()})
	done := make(chan error, 1)
	go func() {
		done <- (&lifecycle.Group{Logger: logger, ShutdownTimeout: 10 * time.Second}).Run(ctx, svcs...)
	}()

	api := "http://" + *listen
	waitHealthy(api)
	c := newClient(api)
	token, err := os.ReadFile(filepath.Join(data, "controller", auth.TokenFileName))
	must(err)
	var sess apiv1.Session
	c.mustDo("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: strings.TrimSpace(string(token)),
		Email: *email, DisplayName: "Cloud Owner", Password: *password}, &sess)
	c.csrf = sess.CSRFToken
	finishSetup(c)
	if *egress != "" {
		setEgress(c, strings.Split(*egress, ","))
	}

	var sites []apiv1.Site
	for _, s := range []string{"SFO", "FRA", "SIN", "NYC", "LON"} {
		var site apiv1.Site
		c.mustDo("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: s, Description: "PoP " + s}, &site)
		sites = append(sites, site)
	}
	var groups []apiv1.Group
	for _, g := range []string{"edge", "canary", "storage"} {
		var grp apiv1.Group
		c.mustDo("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: g}, &grp)
		groups = append(groups, grp)
	}
	var shares []apiv1.Share
	for _, s := range []string{"web-assets", "downloads", "media"} {
		var sh apiv1.Share
		c.mustDo("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: s}, &sh)
		shares = append(shares, sh)
	}

	account := func(p apiv1.CloudProvider, name, ref string) apiv1.CloudAccount {
		var a apiv1.CloudAccount
		c.mustDo("POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
			Provider: p, Name: name, CredentialRef: ref}, &a)
		return a
	}
	aws := account(apiv1.CloudAWS, "AWS Sandbox", "aws-sandbox")
	legacy := account(apiv1.CloudAWS, "AWS Legacy", "aws-legacy")
	account(apiv1.CloudAzure, "Azure Dev", "azure-dev")
	account(apiv1.CloudGCP, "GCP Demo", "gcp-demo")
	account(apiv1.CloudAWS, "AWS Allow-lists", "aws-allowlists")
	// AWS Legacy's key was rotated at the provider: its next check fails,
	// so it shows the error state and blocks provisioning.
	if *mockAPI {
		rotateLegacyMock(abs)
	} else {
		cred("aws-legacy", "210987654321", "rotated-elsewhere")
	}
	c.mustDo("POST", "/api/v1/cloud-accounts/"+legacy.ID+"/check", nil, nil)

	// One finished provision so AWS Sandbox has dependents: two SFO edges
	// placed in SFO/edge with web-assets; one approved, one awaiting (v1
	// catalogs only: the large catalog has other IDs).
	if *egress != "" && *pkgMode == "all" && *largeN == 0 && !*mockAPI {
		seed(c, aws.ID, sites[0].ID, groups[0].ID, shares[0].ID)
	}

	log.Printf("console: %s  owner: %s  password: %s", api, *email, *password)
	fmt.Println("FIXTURE READY")
	if err := <-done; err != nil {
		log.Fatal(err)
	}
}

func seed(c *client, accountID, siteID, groupID, shareID string) {
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: accountID, Region: "us-west-1",
		Image: "ami-ubuntu-2404-amd64", Size: "t3.medium", Network: "subnet-edge-us-west-1a", DiskGiB: 64, Quantity: 2,
		NamePrefix: "sfo-edge", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, IdempotencyKey: "fixture-seed-1",
		Placement: &apiv1.CloudPlacement{SiteID: siteID, GroupIDs: []string{groupID}},
		Shares:    []apiv1.CloudShareAssignment{{ShareID: shareID, Role: apiv1.ShareReceiveOnly, Path: "/srv/eridian/web-assets"}}}
	var est apiv1.CloudEstimate
	c.mustDo("POST", "/api/v1/cloud-provisions/estimate", req, &est)
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	var prov apiv1.CloudProvision
	c.mustDo("POST", "/api/v1/cloud-provisions", req, &prov)
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		c.mustDo("GET", "/api/v1/cloud-provisions/"+prov.ID, nil, &prov)
		if prov.State == apiv1.CloudAwaitingApproval && prov.Servers[0].Setup != "" && prov.Servers[1].Setup != "" {
			break
		}
	}
	if prov.State != apiv1.CloudAwaitingApproval {
		log.Fatalf("seed provision did not enroll: %s %s", prov.State, prov.Error)
	}
	sv := prov.Servers[0]
	var n apiv1.NodeIdentity
	c.mustDo("GET", "/api/v1/nodes/"+sv.NodeID, nil, &n)
	must(c.do("POST", "/api/v1/nodes/"+sv.NodeID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: sv.Fingerprint},
		nil, map[string]string{"If-Match": apiv1.ETag(n.Revision)}))
}

// limitedFor makes console credentials whose secret contains "limited"
// authenticate but miss permissions, so the check-failure screen can be
// exercised (GCP also reports a disabled API with a link that enables it).
func limitedFor(name apiv1.CloudProvider) func([]byte) ([]string, []apiv1.CloudAccessHelp) {
	return func(data []byte) ([]string, []apiv1.CloudAccessHelp) {
		if !strings.Contains(string(data), "limited") {
			return nil, nil
		}
		switch name {
		case apiv1.CloudAWS:
			return []string{"ec2:RunInstances", "ec2:TerminateInstances"}, nil
		case apiv1.CloudAzure:
			return []string{"Microsoft.Compute/virtualMachines/write on resource group eridian-nodes"}, nil
		case apiv1.CloudGCP:
			svc := "service:compute.googleapis.com"
			return []string{"compute.instances.create", svc}, []apiv1.CloudAccessHelp{{Item: svc,
				Text: "Enable the compute.googleapis.com API for the project, then test again.",
				URL:  "https://console.cloud.google.com/apis/library/compute.googleapis.com"}}
		}
		return nil, nil
	}
}

// unverifiedFor makes console credentials whose secret contains
// "unverified" pass with permissions the check could not confirm either
// way (v30), so the not-verified screen can be exercised. Only the AWS
// adapter reports unverified permissions for real (inconclusive DryRun
// probes); Azure and GCP answers are definitive, so for them this is a
// console-rendering fixture only.
func unverifiedFor(name apiv1.CloudProvider) func([]byte) []string {
	return func(data []byte) []string {
		if !strings.Contains(string(data), "unverified") {
			return nil
		}
		switch name {
		case apiv1.CloudAWS:
			return []string{"ec2:RunInstances", "ec2:CreateTags"}
		case apiv1.CloudAzure:
			return []string{"Microsoft.Network/networkSecurityGroups/write"}
		case apiv1.CloudGCP:
			return []string{"compute.firewalls.create"}
		}
		return nil
	}
}

// connectFail counts checks of "connectfail" console credentials.
var connectFail = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

// consoleCredential accepts the AWS/Azure/GCP files the console writes for
// credentials entered in the browser (v25). Fixture rule: any secret that
// contains "wrong" is rejected; the provider account comes from the file
// (Azure subscription, GCP project) or is fixed (AWS). A secret that
// contains "connectfail" passes Test connection and the store's check,
// then fails when the account connects (third check of the same data):
// exercises the wizard's failed-connect recovery for every provider.
func consoleCredential(name apiv1.CloudProvider) func([]byte) (string, bool) {
	return func(data []byte) (string, bool) {
		var c struct {
			AWSSecret    string `json:"secret_access_key"`
			ClientSecret string `json:"client_secret"`
			Subscription string `json:"subscription_id"`
			PrivateKey   string `json:"private_key"`
			Project      string `json:"project_id"`
		}
		if json.Unmarshal(data, &c) != nil {
			return "", false
		}
		var account, secret string
		switch name {
		case apiv1.CloudAWS:
			account, secret = "444455556666", c.AWSSecret
		case apiv1.CloudAzure:
			account, secret = c.Subscription, c.ClientSecret
			if account == "" {
				account = "sub-console"
			}
		case apiv1.CloudGCP:
			account, secret = c.Project, c.PrivateKey
		default:
			return "", false
		}
		if secret == "" || account == "" || strings.Contains(secret, "wrong") {
			return account, false
		}
		if strings.Contains(secret, "connectfail") {
			connectFail.Lock()
			defer connectFail.Unlock()
			connectFail.n[string(data)]++
			return account, connectFail.n[string(data)] <= 2
		}
		return account, true
	}
}

// provider returns a fake adapter named name whose instances enroll an
// agent identity (stored under dir/nodes) with their bootstrap token.
func provider(name apiv1.CloudProvider, secret string, offer apiv1.CloudCatalog, dir string) *fake.Provider {
	return configure(fake.New(secret), name, offer, dir)
}

// configure sets up p (also the v1 core of a fake.Regional) like provider.
func configure(p *fake.Provider, name apiv1.CloudProvider, offer apiv1.CloudCatalog, dir string) *fake.Provider {
	p.Accept = consoleCredential(name)
	p.MissingFor = limitedFor(name)
	p.UnverifiedFor = unverifiedFor(name)
	p.ProviderName, p.Offer = name, offer
	// Inbound firewall plans (card CS7): AWS already has the agent group
	// (reused, open to the internet); GCP's edge-vpc already has a peer
	// rule an operator narrowed to 10.0.0.0/8 (reused as it is). Other
	// rules show as created; GCP network shared-vpc is a Shared VPC.
	switch name {
	case apiv1.CloudAWS:
		p.FirewallExisting = map[string][]string{"eridian-nodes-agent": {apiv1.AnyIPv4, apiv1.AnyIPv6}}
	case apiv1.CloudGCP:
		p.FirewallExisting = map[string][]string{"eridian-peer-edge-vpc": {"10.0.0.0/8"}}
	}
	p.Boot = func(ctx context.Context, inst fake.Instance) {
		b := inst.Request.Bootstrap
		gen1 := !strings.Contains(inst.Token, "-g")
		delay := 3 * time.Second
		switch {
		case strings.HasPrefix(b.NodeName, "flaky") && gen1:
			time.Sleep(2 * time.Second)
			p.SetState(inst.ID, cloud.InstanceFailed)
			return
		case strings.HasPrefix(b.NodeName, "slow"):
			delay = 2 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if live, _ := find(p, inst.ID); !live {
			return // deleted (canceled) before it booted
		}
		arch := "amd64"
		for _, img := range offer.Images {
			if img.ID == inst.Request.Image && img.Arch != "" {
				arch = img.Arch
			}
		}
		// Card PD2: the first-boot script only lets the controller in; the
		// simulated server answers its SSH/WinRM dial.
		_, console := fixtureVMs.Boot(inst.Address, inst.OS, inst.UserData)
		fixtureVMs.Set(inst.Address, func(v *cloudtest.VM) {
			v.Arch = arch
			switch {
			case strings.HasPrefix(b.NodeName, "unreachable"):
				v.Unreachable = true
			case strings.HasPrefix(b.NodeName, "mitm"):
				v.PresentKey = "SHA256:" + strings.Repeat("M", 43)
			}
		})
		if keys := cloud.ParseHostKeys(console); len(keys) > 0 {
			p.SetHostKeys(inst.ID, keys)
		}
		p.SetState(inst.ID, cloud.InstanceRunning)
	}
	return p
}

func find(p *fake.Provider, id string) (live bool, ok bool) {
	for _, inst := range p.Instances() {
		if inst.ID == id {
			return !inst.Deleted, true
		}
	}
	return false, false
}

// ---- provider-shaped sample catalogs (list prices are samples) ----

func usd(dollars float64) int64 { return int64(dollars * 1_000_000) }

func awsCatalog() apiv1.CloudCatalog {
	regions := []apiv1.CloudRegion{
		{ID: "us-west-1", Name: "US West (N. California)"}, {ID: "us-west-2", Name: "US West (Oregon)"},
		{ID: "us-east-1", Name: "US East (N. Virginia)"}, {ID: "us-east-2", Name: "US East (Ohio)"},
		{ID: "ca-central-1", Name: "Canada (Central)"}, {ID: "sa-east-1", Name: "South America (São Paulo)"},
		{ID: "eu-central-1", Name: "Europe (Frankfurt)"}, {ID: "eu-west-1", Name: "Europe (Ireland)"},
		{ID: "eu-west-2", Name: "Europe (London)"}, {ID: "eu-north-1", Name: "Europe (Stockholm)"},
		{ID: "ap-southeast-1", Name: "Asia Pacific (Singapore)"}, {ID: "ap-northeast-1", Name: "Asia Pacific (Tokyo)"},
		{ID: "ap-south-1", Name: "Asia Pacific (Mumbai)"}, {ID: "ap-southeast-2", Name: "Asia Pacific (Sydney)"},
	}
	var nets []apiv1.CloudOption
	for _, r := range regions {
		nets = append(nets, apiv1.CloudOption{ID: "subnet-edge-" + r.ID + "a", Name: "vpc-edge / " + r.ID + "a public", Regions: []string{r.ID}},
			apiv1.CloudOption{ID: "subnet-private-" + r.ID + "b", Name: "vpc-edge / " + r.ID + "b private", Regions: []string{r.ID}})
	}
	return apiv1.CloudCatalog{Currency: "USD", Regions: regions,
		Images: []apiv1.CloudOption{
			{ID: "ami-ubuntu-2404-amd64", Name: "Ubuntu 24.04 LTS (amd64)", OS: "linux", Arch: "amd64"},
			{ID: "ami-ubuntu-2404-arm64", Name: "Ubuntu 24.04 LTS (arm64)", OS: "linux", Arch: "arm64"},
			{ID: "ami-al2023-amd64", Name: "Amazon Linux 2023 (amd64)", OS: "linux", Arch: "amd64"},
			{ID: "ami-win2022-amd64", Name: "Windows Server 2022 (amd64)", OS: "windows", Arch: "amd64"},
		},
		Sizes: []apiv1.CloudSize{
			{ID: "t3.medium", Name: "t3.medium · 2 vCPU · 4 GiB", VCPU: 2, MemoryMiB: 4096, Arch: "amd64", OS: "linux", MonthlyUSDMicros: usd(30.37)},
			{ID: "m7i.large", Name: "m7i.large · 2 vCPU · 8 GiB", VCPU: 2, MemoryMiB: 8192, Arch: "amd64", OS: "linux", MonthlyUSDMicros: usd(73.58)},
			{ID: "m7i.xlarge", Name: "m7i.xlarge · 4 vCPU · 16 GiB", VCPU: 4, MemoryMiB: 16384, Arch: "amd64", OS: "linux", MonthlyUSDMicros: usd(147.17)},
			{ID: "c7g.large", Name: "c7g.large · 2 vCPU · 4 GiB (Graviton)", VCPU: 2, MemoryMiB: 4096, Arch: "arm64", OS: "linux", MonthlyUSDMicros: usd(52.27)},
			{ID: "m7i.large-win", Name: "m7i.large Windows · 2 vCPU · 8 GiB", VCPU: 2, MemoryMiB: 8192, Arch: "amd64", OS: "windows", MonthlyUSDMicros: usd(140.74)},
		},
		Networks: nets,
		Disk:     apiv1.CloudDisk{Type: "gp3", MinGiB: 8, MaxGiB: 16384, MonthlyUSDMicrosPerGiB: 80_000},
	}
}

func azureCatalog() apiv1.CloudCatalog {
	regions := []apiv1.CloudRegion{{ID: "westus", Name: "West US"}, {ID: "eastus", Name: "East US"},
		{ID: "germanywestcentral", Name: "Germany West Central"}, {ID: "uksouth", Name: "UK South"}, {ID: "southeastasia", Name: "Southeast Asia"}}
	var nets []apiv1.CloudOption
	for _, r := range regions {
		nets = append(nets, apiv1.CloudOption{ID: "rg-eridian-" + r.ID + ".vnet-edge.default", Name: "rg-eridian-" + r.ID + " / vnet-edge / default", Regions: []string{r.ID}})
	}
	return apiv1.CloudCatalog{Currency: "USD", Regions: regions,
		Images: []apiv1.CloudOption{
			{ID: "canonical:ubuntu-24_04-lts:server", Name: "Ubuntu Server 24.04 LTS (x64)", OS: "linux", Arch: "amd64"},
			{ID: "canonical:ubuntu-24_04-lts:server-arm64", Name: "Ubuntu Server 24.04 LTS (Arm64)", OS: "linux", Arch: "arm64"},
			{ID: "microsoftwindowsserver:2022-datacenter", Name: "Windows Server 2022 Datacenter", OS: "windows", Arch: "amd64"},
		},
		Sizes: []apiv1.CloudSize{
			{ID: "Standard_B2s", Name: "Standard_B2s · 2 vCPU · 4 GiB", VCPU: 2, MemoryMiB: 4096, Arch: "amd64", OS: "linux", MonthlyUSDMicros: usd(30.37)},
			{ID: "Standard_D2s_v5", Name: "Standard_D2s_v5 · 2 vCPU · 8 GiB", VCPU: 2, MemoryMiB: 8192, Arch: "amd64", OS: "linux", MonthlyUSDMicros: usd(70.08)},
			{ID: "Standard_D4s_v5", Name: "Standard_D4s_v5 · 4 vCPU · 16 GiB", VCPU: 4, MemoryMiB: 16384, Arch: "amd64", OS: "linux", MonthlyUSDMicros: usd(140.16)},
			{ID: "Standard_D2ps_v5", Name: "Standard_D2ps_v5 · 2 vCPU · 8 GiB (Arm)", VCPU: 2, MemoryMiB: 8192, Arch: "arm64", OS: "linux", MonthlyUSDMicros: usd(56.21)},
		},
		Networks: nets,
		Disk: apiv1.CloudDisk{Type: "Premium SSD", MinGiB: 32, MaxGiB: 1024, MonthlyUSDMicrosPerGiB: 150_000, Tiers: []apiv1.CloudDiskTier{
			{Name: "P4", MaxGiB: 32, MonthlyUSDMicros: usd(5.28)}, {Name: "P6", MaxGiB: 64, MonthlyUSDMicros: usd(10.21)},
			{Name: "P10", MaxGiB: 128, MonthlyUSDMicros: usd(19.71)}, {Name: "P15", MaxGiB: 256, MonthlyUSDMicros: usd(38.01)},
			{Name: "P20", MaxGiB: 512, MonthlyUSDMicros: usd(73.22)}, {Name: "P30", MaxGiB: 1024, MonthlyUSDMicros: usd(135.17)},
		}},
	}
}

func gcpCatalog() apiv1.CloudCatalog {
	regions := []apiv1.CloudRegion{{ID: "us-west2-a", Name: "us-west2-a (Los Angeles)"}, {ID: "us-central1-a", Name: "us-central1-a (Iowa)"},
		{ID: "europe-west3-a", Name: "europe-west3-a (Frankfurt)"}, {ID: "asia-southeast1-a", Name: "asia-southeast1-a (Singapore)"}}
	return apiv1.CloudCatalog{Currency: "USD", Regions: regions,
		Images: []apiv1.CloudOption{
			{ID: "debian-cloud.debian-12", Name: "Debian 12 (amd64)", OS: "linux", Arch: "amd64"},
			{ID: "ubuntu-os-cloud.ubuntu-2404-lts-amd64", Name: "Ubuntu 24.04 LTS (amd64)", OS: "linux", Arch: "amd64"},
			{ID: "ubuntu-os-cloud.ubuntu-2404-lts-arm64", Name: "Ubuntu 24.04 LTS (arm64)", OS: "linux", Arch: "arm64",
				Regions: []string{"us-central1-a", "europe-west3-a"}},
		},
		Sizes: []apiv1.CloudSize{
			{ID: "e2-medium", Name: "e2-medium · 2 vCPU · 4 GiB", VCPU: 2, MemoryMiB: 4096, Arch: "amd64", MonthlyUSDMicros: usd(24.46)},
			{ID: "e2-standard-2", Name: "e2-standard-2 · 2 vCPU · 8 GiB", VCPU: 2, MemoryMiB: 8192, Arch: "amd64", MonthlyUSDMicros: usd(48.92)},
			{ID: "n2-standard-4", Name: "n2-standard-4 · 4 vCPU · 16 GiB", VCPU: 4, MemoryMiB: 16384, Arch: "amd64", MonthlyUSDMicros: usd(141.79)},
			{ID: "t2a-standard-2", Name: "t2a-standard-2 · 2 vCPU · 8 GiB (Ampere)", VCPU: 2, MemoryMiB: 8192, Arch: "arm64", MonthlyUSDMicros: usd(56.15),
				Regions: []string{"us-central1-a", "europe-west3-a"}},
		},
		Networks: []apiv1.CloudOption{{ID: "default", Name: "default"}, {ID: "edge-vpc", Name: "edge-vpc"},
			{ID: "shared-vpc", Name: "shared-vpc (Shared VPC of a host project)"}},
		Disk: apiv1.CloudDisk{Type: "pd-balanced", MinGiB: 10, MaxGiB: 65536, MonthlyUSDMicrosPerGiB: 100_000},
	}
}

// ---- setup and HTTP client (as in tools/fleetfixture) ----
// gcpLarge replaces g's catalog v2 with a GCP-shaped one (zones, n
// machine types per zone named as the GCP adapter names them, GPU types,
// Hyperdisk-only types disabled, the latest image of every public family).
func gcpLarge(g *fake.Regional, n int) {
	zones := []apiv1.CloudRegionInfo{
		{ID: "us-central1-a", Name: "us-central1-a · Iowa", Geography: "North America", Available: true},
		{ID: "us-central1-b", Name: "us-central1-b · Iowa", Geography: "North America", Available: true},
		{ID: "europe-west4-a", Name: "europe-west4-a · Netherlands", Geography: "Europe", Available: true},
		{ID: "asia-southeast1-b", Name: "asia-southeast1-b · Singapore", Geography: "Asia Pacific", Available: true},
		{ID: "us-east1-b", Name: "us-east1-b · South Carolina", Geography: "North America", Reason: apiv1.RegionRestricted,
			Detail: "zone is down for project eridian-demo-project"},
	}
	type fam struct {
		name, label, arch string
		memPerCPU         int
		gpu               string
		hyperdisk         bool
	}
	fams := []fam{{"e2-standard", "E2 general purpose", "amd64", 4, "", false}, {"n2-highmem", "N2 general purpose", "amd64", 8, "", false},
		{"c3-highcpu", "C3 general purpose", "amd64", 2, "", false}, {"t2a-standard", "Tau T2A (Arm)", "arm64", 4, "", false},
		{"g2-standard", "G2 accelerator-optimized", "amd64", 4, "NVIDIA L4", false}, {"m3-ultramem", "M3 memory-optimized", "amd64", 30, "", false},
		{"c4-standard", "C4 general purpose", "amd64", 4, "", true}}
	steps := []int{1, 2, 4, 8, 16, 32, 48, 64, 96, 128, 176, 224}
	g.SetRegional(func(r *fake.Regional) {
		r.RegionInfo = zones
		r.Offers, r.PriceTable = map[string]cloud.RegionOffer{}, map[string]cloud.RegionPrices{}
		for _, z := range zones {
			if !z.Available {
				continue
			}
			o := cloud.RegionOffer{Currency: "USD", Disk: apiv1.CloudDisk{Type: "pd-balanced", MinGiB: 10, MaxGiB: 65536}}
			p := cloud.RegionPrices{Sizes: map[string]int64{}, DiskPerGiB: 100_000}
			for i := range n {
				f := fams[i%len(fams)]
				k := i / len(fams)
				vcpu := steps[k%len(steps)]
				gen := k / len(steps)
				typ := fmt.Sprintf("%s-%d", f.name, vcpu)
				if gen > 0 {
					typ = fmt.Sprintf("%s-%d-v%d", f.name, vcpu, gen)
				}
				name := fmt.Sprintf("%s · %s · %d vCPU · %d GiB", typ, f.label, vcpu, vcpu*f.memPerCPU)
				sz := apiv1.CloudSize{ID: typ + "@" + z.ID, Type: typ, Family: strings.SplitN(f.name, "-", 2)[0], VCPU: vcpu,
					MemoryMiB: vcpu * f.memPerCPU * 1024, Arch: f.arch, OS: "linux", Name: name, Regions: []string{z.ID}}
				if f.gpu != "" {
					sz.GPUs, sz.GPUModel, sz.Accelerated = max(1, vcpu/12), f.gpu, true
					sz.Name += fmt.Sprintf(" · %d× %s", sz.GPUs, f.gpu)
				}
				if f.hyperdisk {
					sz.Disabled, sz.Reason = true, apiv1.ReasonUnavailable
					sz.Detail = "this machine family boots only from Hyperdisk; Eridian creates pd-balanced boot disks"
				}
				price := int64(vcpu)*24_000_000 + int64(gen)*1_000_000 + int64(sz.GPUs)*408_800_000
				o.Sizes = append(o.Sizes, sz)
				p.Sizes[sz.ID] = price
				if f.arch == "amd64" {
					w := sz
					w.ID, w.OS, w.Name = sz.ID+".windows", "windows", sz.Name+" · Windows"
					o.Sizes = append(o.Sizes, w)
					p.Sizes[w.ID] = price + int64(vcpu)*33_580_000
				}
			}
			for _, im := range []struct{ project, family, curated, format, os, arch string }{
				{"ubuntu-os-cloud", "ubuntu-2404-lts-amd64", "ubuntu-24.04", "deb", "linux", "amd64"},
				{"ubuntu-os-cloud", "ubuntu-2404-lts-arm64", "ubuntu-24.04", "deb", "linux", "arm64"},
				{"ubuntu-os-cloud", "ubuntu-2204-lts", "ubuntu-22.04", "deb", "linux", "amd64"},
				{"ubuntu-os-pro-cloud", "ubuntu-pro-2404-lts-amd64", "ubuntu-24.04", "deb", "linux", "amd64"},
				{"debian-cloud", "debian-12", "debian-12", "deb", "linux", "amd64"},
				{"debian-cloud", "debian-12-arm64", "debian-12", "deb", "linux", "arm64"},
				{"rhel-cloud", "rhel-9", "rhel-9", "rpm", "linux", "amd64"},
				{"rocky-linux-cloud", "rocky-linux-9", "rocky-9", "rpm", "linux", "amd64"},
				{"almalinux-cloud", "almalinux-9", "almalinux-9", "rpm", "linux", "amd64"},
				{"suse-cloud", "sles-15", "sles-15", "rpm", "linux", "amd64"},
				{"opensuse-cloud", "opensuse-leap", "opensuse-leap-15", "rpm", "linux", "amd64"},
				{"windows-cloud", "windows-2016", "windows-2016", "msi", "windows", "amd64"},
				{"windows-cloud", "windows-2019-core", "windows-2019-core", "msi", "windows", "amd64"},
				{"windows-cloud", "windows-2022", "windows-2022", "msi", "windows", "amd64"},
				{"windows-cloud", "windows-2025-core", "windows-2025-core", "msi", "windows", "amd64"},
			} {
				f, _ := apiv1.ImageFamily(im.curated)
				o.Images = append(o.Images, apiv1.CloudOption{ID: im.project + ":" + im.family + "-v20261201",
					Name: fmt.Sprintf("%s · %s (%s)", f.Name, im.arch, im.family), OS: im.os, Arch: im.arch, Family: im.curated,
					Source: apiv1.ImageOfficial, PackageFormat: im.format, Version: "2026-12-01"})
			}
			o.Images = append(o.Images, apiv1.CloudOption{ID: "eridian-demo-project:eridian-edge-v7", Name: "Eridian edge · amd64 (eridian-edge-v7)",
				OS: "linux", Arch: "amd64", Source: apiv1.ImageAccount, PackageFormat: "deb", Eridian: true})
			region := z.ID[:strings.LastIndexByte(z.ID, '-')]
			o.Networks = []apiv1.CloudOption{
				{ID: region + ":default", Name: "default · network default · " + region + " · 10.128.0.0/20", Regions: []string{z.ID}},
				{ID: region + ":edge", Name: "edge · network eridian · " + region + " · 10.164.0.0/20", Regions: []string{z.ID}},
			}
			r.Offers[z.ID], r.PriceTable[z.ID] = o, p
		}
	})
}

// azureLarge replaces a's catalog v2 with an Azure-shaped one (card CS3):
// display-named locations, one without a usable subnet (no_network), n VM
// sizes per location named as the Azure adapter names them (restricted and
// non-Premium-IO sizes disabled), the publishers' images (a Rocky
// marketplace plan whose terms are not accepted), an own and a gallery
// image.
func azureLarge(a *fake.Regional, n int) {
	locs := []apiv1.CloudRegionInfo{
		{ID: "australiaeast", Name: "Australia East", Geography: "Asia Pacific", Available: true, Reason: apiv1.RegionNoNetwork,
			Detail: "no usable subnet here yet. Create a virtual network with a subnet in each location servers will run in, for example: az network vnet create -g <group> -n eridian-vnet -l <location> --address-prefixes 10.42.0.0/16 --subnet-name servers --subnet-prefixes 10.42.0.0/24."},
		{ID: "eastus2", Name: "East US 2", Geography: "United States", Available: true},
		{ID: "swedencentral", Name: "Sweden Central", Geography: "Europe", Available: true},
		{ID: "westeurope", Name: "West Europe", Geography: "Europe", Available: true},
		{ID: "brazilsouth", Name: "Brazil South", Geography: "South America", Reason: apiv1.RegionNotAllowed, Detail: "not in this credential's locations"},
	}
	type fam struct {
		prefix, suffix, family, arch string
		memPerCPU, gpuPer            int
		premium                      bool
	}
	fams := []fam{{"Standard_D", "s_v5", "standardDSv5Family", "amd64", 4, 0, true}, {"Standard_E", "s_v5", "standardESv5Family", "amd64", 8, 0, true},
		{"Standard_D", "ps_v5", "standardDPSv5Family", "arm64", 4, 0, true}, {"Standard_F", "s_v2", "standardFSv2Family", "amd64", 2, 0, true},
		{"Standard_NC", "as_T4_v3", "standardNCASv3_T4Family", "amd64", 7, 1, true}, {"Standard_A", "_v2", "standardAv2Family", "amd64", 2, 0, false}}
	steps := []int{2, 4, 8, 16, 32, 48, 64, 96}
	a.SetRegional(func(r *fake.Regional) {
		r.RegionInfo = locs
		r.Offers, r.PriceTable = map[string]cloud.RegionOffer{}, map[string]cloud.RegionPrices{}
		for _, l := range locs {
			if !l.Available {
				continue
			}
			o := cloud.RegionOffer{Currency: "USD", Disk: apiv1.CloudDisk{Type: "Premium_LRS", MinGiB: 30, MaxGiB: 4095}}
			p := cloud.RegionPrices{Sizes: map[string]int64{}, DiskPerGiB: 150_000}
			for i := range n {
				f := fams[i%len(fams)]
				k := i / len(fams)
				vcpu := steps[k%len(steps)]
				gen := k / len(steps)
				typ := fmt.Sprintf("%s%d%s", f.prefix, vcpu, f.suffix)
				if gen > 0 {
					typ = fmt.Sprintf("%s%d%s_%d", f.prefix, vcpu, f.suffix, gen)
				}
				name := fmt.Sprintf("%s · %d vCPU · %d GiB", typ, vcpu, vcpu*f.memPerCPU)
				sz := apiv1.CloudSize{ID: typ + "@" + l.ID, Type: typ, Family: f.family, VCPU: vcpu, MemoryMiB: vcpu * f.memPerCPU * 1024,
					Arch: f.arch, OS: "linux", Regions: []string{l.ID}}
				if f.gpuPer > 0 {
					sz.GPUs, sz.GPUModel, sz.Accelerated = max(1, vcpu/16), "NVIDIA T4", true
					name += fmt.Sprintf(" · %d GPU", sz.GPUs)
				}
				sz.Name = name + " · accelerated networking · Gen1+Gen2 · public IPv4"
				switch {
				case !f.premium:
					sz.Disabled, sz.Reason = true, apiv1.ReasonUnavailable
					sz.Detail = typ + " does not support Premium SSD disks; to use it, choose OS disk type Standard SSD or Standard HDD under Cloud > Accounts > Server options > Edit options"
				case i%37 == 5:
					sz.Disabled, sz.Reason = true, apiv1.ReasonUnavailable
					sz.Detail = fmt.Sprintf("not available to this subscription in %s (NotAvailableForSubscription); request access from Azure support or pick another size", l.ID)
				case i%41 == 7:
					sz.Disabled, sz.Reason = true, apiv1.ReasonUnavailable
					sz.Detail = fmt.Sprintf("restricted in availability zone(s) 1, 2 of %s for this subscription (NotAvailableForSubscription)", l.ID)
				}
				price := int64(vcpu)*30_000_000 + int64(gen)*1_000_000 + int64(sz.GPUs)*380_000_000 + 2_628_000
				o.Sizes = append(o.Sizes, sz)
				p.Sizes[sz.ID] = price
				if f.arch == "amd64" {
					w := sz
					w.ID, w.OS, w.Name = sz.ID+".windows", "windows", sz.Name+" · Windows"
					o.Sizes = append(o.Sizes, w)
					p.Sizes[w.ID] = price + int64(vcpu)*33_580_000
				}
			}
			for _, im := range []struct{ urn, curated, label, format, os, arch string }{
				{"Canonical:ubuntu-24_04-lts:server:24.04.202612010", "ubuntu-24.04", "server · amd64 · Gen2", "deb", "linux", "amd64"},
				{"Canonical:ubuntu-24_04-lts:server-arm64:24.04.202612010", "ubuntu-24.04", "server-arm64 · arm64 · Gen2", "deb", "linux", "arm64"},
				{"Canonical:0001-com-ubuntu-server-jammy:22_04-lts-gen2:22.04.202612010", "ubuntu-22.04", "22_04-lts-gen2 · amd64 · Gen2", "deb", "linux", "amd64"},
				{"Debian:debian-12:12-gen2:0.20261201.1", "debian-12", "12-gen2 · amd64 · Gen2", "deb", "linux", "amd64"},
				{"Debian:debian-12-arm64:12-arm64:0.20261201.1", "debian-12", "12-arm64 · arm64 · Gen2", "deb", "linux", "arm64"},
				{"RedHat:RHEL:9-lvm-gen2:9.5.2026120101", "rhel-9", "9-lvm-gen2 · amd64 · Gen2", "rpm", "linux", "amd64"},
				{"almalinux:almalinux-x86_64:9-gen2:9.5.20261201", "almalinux-9", "9-gen2 · amd64 · Gen2", "rpm", "linux", "amd64"},
				{"SUSE:sles-15-sp6:gen2:2026.12.01", "sles-15", "gen2 · amd64 · Gen2", "rpm", "linux", "amd64"},
				{"MicrosoftWindowsServer:WindowsServer:2016-datacenter-gensecond:14393.7600.261201", "windows-2016", "2016-datacenter-gensecond · amd64 · Gen2", "msi", "windows", "amd64"},
				{"MicrosoftWindowsServer:WindowsServer:2019-datacenter-core-g2:17763.6600.261201", "windows-2019-core", "2019-datacenter-core-g2 · amd64 · Gen2", "msi", "windows", "amd64"},
				{"MicrosoftWindowsServer:WindowsServer:2022-datacenter-azure-edition:20348.3000.261201", "windows-2022", "2022-datacenter-azure-edition · amd64 · Gen2", "msi", "windows", "amd64"},
				{"MicrosoftWindowsServer:WindowsServer:2025-datacenter-azure-edition-core:26100.2900.261201", "windows-2025-core", "2025-datacenter-azure-edition-core · amd64 · Gen2", "msi", "windows", "amd64"},
			} {
				f, _ := apiv1.ImageFamily(im.curated)
				parts := strings.Split(im.urn, ":")
				o.Images = append(o.Images, apiv1.CloudOption{ID: im.urn, Name: fmt.Sprintf("%s · %s (%s)", f.Name, im.label, parts[3]),
					OS: im.os, Arch: im.arch, Regions: []string{l.ID}, Family: im.curated, Source: apiv1.ImageOfficial,
					PackageFormat: im.format, Publisher: parts[0], Version: parts[3]})
			}
			f, _ := apiv1.ImageFamily("rocky-9")
			o.Images = append(o.Images, apiv1.CloudOption{ID: "resf:rockylinux-x86_64:9-base:9.5.20261201",
				Name: f.Name + " · 9-base · amd64 · Gen2 (9.5.20261201) · marketplace plan", OS: "linux", Arch: "amd64", Regions: []string{l.ID},
				Family: "rocky-9", Source: apiv1.ImageOfficial, PackageFormat: "rpm", Publisher: "resf", Version: "9.5.20261201",
				Disabled: true, Reason: apiv1.ReasonTermsRequired,
				Detail: "This image is sold under marketplace plan resf/rockylinux-x86_64/9-base and its marketplace terms are not accepted in this subscription. Accept them once per subscription: az vm image terms accept --publisher resf --offer rockylinux-x86_64 --plan 9-base (or in the Azure portal), then reload the catalog."})
			o.Images = append(o.Images,
				apiv1.CloudOption{ID: "image:eridian-images:eridian-edge-v7", Name: "eridian-edge-v7 · amd64 (eridian-images)", OS: "linux", Arch: "amd64",
					Regions: []string{l.ID}, Source: apiv1.ImageAccount, PackageFormat: "deb", Eridian: true},
				apiv1.CloudOption{ID: "gallery:eridian-images:eridiangallery:edge-arm:1.4.0", Name: "eridiangallery/edge-arm 1.4.0 · arm64 · Gen2", OS: "linux", Arch: "arm64",
					Regions: []string{l.ID}, Source: apiv1.ImageAccount, PackageFormat: "deb", Version: "1.4.0"})
			if l.Reason != apiv1.RegionNoNetwork {
				o.Networks = []apiv1.CloudOption{
					{ID: "eridian-nodes:eridian-vnet:servers", Name: "eridian-vnet/servers · 10.42.0.0/24 · eridian-nodes", Regions: []string{l.ID}},
					{ID: "network-rg:hub-vnet:edge", Name: "hub-vnet/edge · 10.0.4.0/24 · network-rg", Regions: []string{l.ID}},
				}
			}
			r.Offers[l.ID], r.PriceTable[l.ID] = o, p
		}
	})
}

func finishSetup(c *client) {
	var w apiv1.SetupWizard
	c.mustDo("GET", "/api/v1/setup/wizard", nil, &w)
	ifMatch := func() map[string]string {
		if w.Revision == 0 {
			return nil
		}
		return map[string]string{"If-Match": apiv1.ETag(w.Revision)}
	}
	if err := c.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Cloud fixture"}, &w, ifMatch()); err != nil {
		log.Printf("name cluster: %v", err)
		return
	}
	if err := c.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, &w, ifMatch()); err != nil {
		log.Printf("complete setup: %v", err)
	}
}

type client struct {
	base string
	hc   *http.Client
	csrf string
}

func newClient(base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{base: base, hc: &http.Client{Jar: jar, Timeout: 2 * time.Minute}}
}

func (c *client) do(method, path string, body, out any, hdr map[string]string) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *client) mustDo(method, path string, body, out any) { must(c.do(method, path, body, out, nil)) }

func waitHealthy(base string) {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		res, err := http.Get(base + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return
			}
		}
	}
	log.Fatal("controller did not become healthy")
}

// fixtureTB lets the cloudtest harness run outside a test: logs go to
// the fixture log, fatal errors end the fixture.
type fixtureTB struct{ dir string }

func (fixtureTB) Helper()                           {}
func (fixtureTB) Cleanup(func())                    {}
func (fixtureTB) Fatalf(format string, args ...any) { log.Fatalf(format, args...) }
func (fixtureTB) Logf(string, ...any)               {}
func (t *fixtureTB) TempDir() string {
	d, err := os.MkdirTemp(t.dir, "tmp-")
	must(err)
	return d
}

// setEgress sets cloud.egress_addresses (card PD2: the controller's
// public egress address the new servers' firewall opens to).
func setEgress(c *client, addrs []string) {
	var s apiv1.Settings
	c.mustDo("GET", "/api/v1/settings/cluster", nil, &s)
	doc := s.Current
	if doc.Values == nil {
		doc.Values = map[string]json.RawMessage{}
	}
	doc.Values["cloud.egress_addresses"], _ = json.Marshal(addrs)
	must(c.do("PUT", "/api/v1/settings/cluster", doc, nil, map[string]string{"If-Match": apiv1.ETag(doc.Revision)}))
}
func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// credWith writes a fake credential file with extra (non-secret) keys, as
// older credential files carried allow-lists.
func credWith(abs, name, account, secret string, extra map[string]any) string {
	doc := map[string]any{"account": account, "secret": secret}
	for k, v := range extra {
		doc[k] = v
	}
	p := filepath.Join(abs, "creds", name+".json")
	b, _ := json.Marshal(doc)
	must(os.WriteFile(p, b, 0o600))
	return p
}
