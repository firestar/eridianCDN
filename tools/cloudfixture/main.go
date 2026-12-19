// Command cloudfixture starts an isolated controller for browser testing
// the cloud accounts and provisioning console (card 34). The controller is
// the real one (controller.ServicesExtra); only the provider adapters are
// replaced: fake providers registered as aws, azure and gcp offer
// provider-shaped catalogs and prices, and each "instance" boots by
// enrolling a real agent identity through the mutual-TLS node listener
// with its bootstrap invitation. Nothing leaves 127.0.0.1 and nothing
// costs money.
//
// Behaviour by server name prefix, for exercising the job controls:
//
//	flaky-*  first generation fails before enrolling (provision fails; Retry recreates and succeeds)
//	slow-*   boots after 2 minutes (time to Cancel; cleanup deletes the instance)
//	other    enrolls after about 3 seconds
//
//	go run ./tools/cloudfixture -dir .fixture/cloud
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
	"syscall"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
)

var (
	dir      = flag.String("dir", ".fixture/cloud", "fixture directory (wiped first)")
	listen   = flag.String("listen", "127.0.0.1:7490", "console/API listener")
	nodeAddr = flag.String("node-listen", "127.0.0.1:7494", "node listener")
	email    = flag.String("email", "owner@cloud.test", "owner email")
	password = flag.String("password", "cloud-fixture-password", "owner password (fixture only)")
)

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
	}
	nodeURL := "https://" + *nodeAddr
	cfgDoc := map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": data,
		"log": map[string]string{"level": "warn"},
		"controller": map[string]any{
			"listen": *listen, "node_listen": *nodeAddr, "public_url": "http://" + *listen,
			"cloud": map[string]any{"callback_url": nodeURL, "enroll_timeout": "5m", "credentials": creds},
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
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	svcs := controller.ServicesExtra(cfg, logger, controller.Extras{CloudProviders: extra})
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
	// AWS Legacy's key was rotated at the provider: its next check fails,
	// so it shows the error state and blocks provisioning.
	cred("aws-legacy", "210987654321", "rotated-elsewhere")
	c.mustDo("POST", "/api/v1/cloud-accounts/"+legacy.ID+"/check", nil, nil)

	// One finished provision so AWS Sandbox has dependents: two SFO edges
	// placed in SFO/edge with web-assets; one approved, one awaiting.
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: aws.ID, Region: "us-west-1",
		Image: "ami-ubuntu-2404-amd64", Size: "t3.medium", Network: "subnet-edge-us-west-1a", DiskGiB: 64, Quantity: 2,
		NamePrefix: "sfo-edge", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, IdempotencyKey: "fixture-seed-1",
		Placement: &apiv1.CloudPlacement{SiteID: sites[0].ID, GroupIDs: []string{groups[0].ID}},
		Shares:    []apiv1.CloudShareAssignment{{ShareID: shares[0].ID, Role: apiv1.ShareReceiveOnly, Path: "/srv/eridian/web-assets"}}}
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

	log.Printf("console: %s  owner: %s  password: %s", api, *email, *password)
	fmt.Println("FIXTURE READY")
	if err := <-done; err != nil {
		log.Fatal(err)
	}
}

// consoleCredential accepts the AWS/Azure/GCP files the console writes for
// credentials entered in the browser (v25). Fixture rule: any secret that
// contains "wrong" is rejected; the provider account comes from the file
// (Azure subscription, GCP project) or is fixed (AWS).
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
		switch name {
		case apiv1.CloudAWS:
			return "444455556666", c.AWSSecret != "" && !strings.Contains(c.AWSSecret, "wrong")
		case apiv1.CloudAzure:
			sub := c.Subscription
			if sub == "" {
				sub = "sub-console"
			}
			return sub, c.ClientSecret != "" && !strings.Contains(c.ClientSecret, "wrong")
		case apiv1.CloudGCP:
			return c.Project, c.PrivateKey != "" && c.Project != "" && !strings.Contains(c.PrivateKey, "wrong")
		}
		return "", false
	}
}

// provider returns a fake adapter named name whose instances enroll an
// agent identity (stored under dir/nodes) with their bootstrap token.
func provider(name apiv1.CloudProvider, secret string, offer apiv1.CloudCatalog, dir string) *fake.Provider {
	p := fake.New(secret)
	p.Accept = consoleCredential(name)
	p.ProviderName, p.Offer = name, offer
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
		p.SetState(inst.ID, cloud.InstanceRunning)
		arch := "amd64"
		for _, img := range offer.Images {
			if img.ID == inst.Request.Image && img.Arch != "" {
				arch = img.Arch
			}
		}
		c := enroll.NewClient(filepath.Join(dir, "nodes", string(name), inst.ID), b.CallbackURL, nil)
		if _, err := c.Enroll(ctx, b.Token, enroll.EnrollInfo{Hostname: inst.ID, Name: b.NodeName,
			Platform: apiv1.Platform{OS: "linux", Arch: arch}, Roles: b.Roles, Version: "1.4.2"}); err != nil && ctx.Err() == nil {
			log.Printf("%s %s: enroll: %v", name, inst.ID, err)
		}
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
		Networks: []apiv1.CloudOption{{ID: "default", Name: "default"}, {ID: "edge-vpc", Name: "edge-vpc"}},
		Disk:     apiv1.CloudDisk{Type: "pd-balanced", MinGiB: 10, MaxGiB: 65536, MonthlyUSDMicrosPerGiB: 100_000},
	}
}

// ---- setup and HTTP client (as in tools/fleetfixture) ----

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

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
