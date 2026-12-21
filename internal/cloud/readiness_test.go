package cloud_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
)

func check(r apiv1.CloudReadiness, id string) apiv1.CloudReadinessCheck {
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	return apiv1.CloudReadinessCheck{}
}

// TestReadiness (card PD2): no callback URL anywhere; readiness reports
// the controller's egress address (setting or probe), the installer, the
// packages and the firewall the controller dials through.
func TestReadiness(t *testing.T) {
	f := newFixture(t)
	f.start()
	r := f.svc.Readiness()
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "callback") || strings.Contains(string(b), "node_port") {
		t.Fatalf("readiness still mentions a callback: %s", b)
	}
	if r.Schema != apiv1.SchemaCloudReadiness || !r.Ready || r.ControlPort != 7405 || len(r.Packages) != 5 ||
		r.Egress.Source != apiv1.EgressSetting || len(r.Egress.Addresses) != 1 || r.Egress.Addresses[0] != "198.51.100.7/32" {
		t.Fatalf("readiness: %+v", r)
	}
	if c := check(r, "egress"); c.Status != apiv1.ReadyOK || c.SettingKey != "cloud.egress_addresses" || !strings.Contains(c.Title, "198.51.100.7/32") {
		t.Fatalf("egress: %+v", c)
	}
	if c := check(r, "firewall"); c.Status != apiv1.ReadyOK || !strings.Contains(c.Detail, "7405 only to 198.51.100.7/32") || !strings.Contains(c.Detail, "Nothing needs to reach the controller") {
		t.Fatalf("firewall: %+v", c)
	}
	if c := check(r, "packages"); c.Status != apiv1.ReadyWarning || !strings.Contains(c.Title, "no packages") {
		t.Fatalf("packages: %+v", c)
	}
	if check(r, "installer").ID != "" {
		t.Fatal("installer check on a controller with an installer")
	}

	// No installer or reach service: blocking.
	bare := cloud.New(nil, f.en, &config.Cloud{EgressAddresses: []string{"203.0.113.9"}}, cloud.Options{})
	if r := bare.Readiness(); r.Ready || check(r, "installer").Status != apiv1.ReadyBlocking {
		t.Fatalf("bare: %+v", r)
	}
	// A private egress address only warns.
	priv := cloud.New(nil, f.en, &config.Cloud{EgressAddresses: []string{"10.0.0.0/24"}}, f.opts)
	if r := priv.Readiness(); !r.Ready || check(r, "egress").Status != apiv1.ReadyWarning {
		t.Fatalf("private egress: %+v", check(r, "egress"))
	}
}

// TestEgressDetection: without the setting the controller asks the probe
// URL for its public address (outbound only); until it answers
// provisioning is blocked, a broken probe says why.
func TestEgressDetection(t *testing.T) {
	f := newFixture(t)
	answer := "203.0.113.50\n"
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, answer) }))
	defer probe.Close()
	svc := cloud.New(nil, f.en, &config.Cloud{EgressProbeURL: probe.URL}, f.opts)
	e := svc.DetectEgress(context.Background())
	if e.Source != apiv1.EgressDetected || len(e.Addresses) != 1 || e.Addresses[0] != "203.0.113.50/32" || e.DetectedAt == nil || e.ProbeURL != probe.URL {
		t.Fatalf("detected: %+v", e)
	}
	if c := check(svc.Readiness(), "egress"); c.Status != apiv1.ReadyOK || c.SettingKey != "cloud.egress_probe_url" {
		t.Fatalf("egress check: %+v", c)
	}
	answer = "<html>not an address</html>"
	broken := cloud.New(nil, f.en, &config.Cloud{EgressProbeURL: probe.URL}, f.opts)
	e = broken.DetectEgress(context.Background())
	if e.Source != apiv1.EgressNone || !strings.Contains(e.Error, "did not answer with an IP address") {
		t.Fatalf("broken probe: %+v", e)
	}
	r := broken.Readiness()
	if c := check(r, "egress"); r.Ready || c.Status != apiv1.ReadyBlocking || !strings.Contains(c.Detail, "did not answer with an IP address") {
		t.Fatalf("blocking egress: %+v", c)
	}
	// The setting wins over the probe; a probe that sees another address
	// is pointed out.
	answer = "203.0.113.60"
	both := cloud.New(nil, f.en, &config.Cloud{EgressProbeURL: probe.URL, EgressAddresses: []string{"198.51.100.0/28"}}, f.opts)
	both.DetectEgress(context.Background())
	if r := both.Readiness(); r.Egress.Source != apiv1.EgressSetting || r.Egress.Detected != "203.0.113.60" || check(r, "egress").Status != apiv1.ReadyWarning {
		t.Fatalf("setting and probe: %+v %+v", r.Egress, check(r, "egress"))
	}
	// Provisioning without any egress is refused before anything is
	// created.
	f.cfg.EgressAddresses = nil
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 1)
	est, err := f.svc.Estimate(f.ctx, req)
	if err != nil || len(est.Warnings) != 1 || est.Warnings[0].Code != "no_egress" {
		t.Fatalf("estimate without egress: %+v %v", est.Warnings, err)
	}
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	_, _, err = f.svc.CreateProvision(f.ctx, f.owner, req)
	var ae *apiv1.Error
	if !errors.As(err, &ae) || ae.Details["reason"] != "no_egress" {
		t.Fatalf("create without egress: %v", err)
	}
	if n := len(f.fp.Instances()); n != 0 {
		t.Fatalf("%d instances launched without an egress address", n)
	}
}

// TestPackageStore: readiness HEADs every package (reachable,
// unreachable); the controller downloads a package itself, verifies its
// sha256, keeps it (verified) and refuses a file whose hash differs.
func TestPackageStore(t *testing.T) {
	f := newFixture(t)
	good := []byte("eridian amd64 deb")
	url, sum := f.ctl.Pkgs.Add("eridian_1.0_amd64.deb", good)
	badURL, _ := f.ctl.Pkgs.Add("eridian_1.0_arm64.deb", []byte("tampered"))
	f.cfg.Packages = []config.CloudPackage{
		{OS: "linux", Arch: "amd64", URL: url, SHA256: sum},
		{OS: "linux", Arch: "arm64", URL: badURL, SHA256: strings.Repeat("ab", 32)},
		{OS: "windows", Arch: "amd64", URL: f.ctl.Pkgs.URL("missing.msi"), SHA256: strings.Repeat("cd", 32)},
	}
	f.start()
	f.svc.CheckPackages(context.Background())
	state := func(os, arch, format string) apiv1.CloudPackageAvailability {
		for _, p := range f.svc.Readiness().Packages {
			if p.OS == os && p.Arch == arch && p.Format == format {
				return p
			}
		}
		return apiv1.CloudPackageAvailability{}
	}
	if p := state("linux", "amd64", "deb"); p.State != apiv1.PackageReachable || p.Source != "custom" || p.SHA256 != sum {
		t.Fatalf("amd64 deb: %+v", p)
	}
	if p := state("windows", "amd64", "msi"); p.State != apiv1.PackageUnreachable || !strings.Contains(p.Detail, "404") {
		t.Fatalf("msi: %+v", p)
	}
	if p := state("linux", "amd64", "rpm"); p.Available || p.State != apiv1.PackageMissing {
		t.Fatalf("rpm: %+v", p)
	}
	if c := check(f.svc.Readiness(), "packages"); c.Status != apiv1.ReadyWarning || !strings.Contains(c.Detail, "windows amd64 msi") {
		t.Fatalf("packages check: %+v", c)
	}
	lp, err := f.svc.FetchPackage(context.Background(), cloud.Package{OS: "linux", Arch: "amd64", Format: "deb", URL: url, SHA256: sum})
	if err != nil || lp.SHA256 != "sha256:"+sum || lp.Name != "eridian_1.0_amd64.deb" {
		t.Fatalf("fetch: %+v %v", lp, err)
	}
	if b, _ := os.ReadFile(lp.Path); string(b) != string(good) {
		t.Fatalf("stored package %q", b)
	}
	gets := f.ctl.Pkgs.Gets()
	if _, err := f.svc.FetchPackage(context.Background(), cloud.Package{OS: "linux", Arch: "amd64", Format: "deb", URL: url, SHA256: sum}); err != nil || f.ctl.Pkgs.Gets() != gets {
		t.Fatalf("second fetch downloaded again (%v)", err)
	}
	if p := state("linux", "amd64", "deb"); p.State != apiv1.PackageVerified {
		t.Fatalf("after fetch: %+v", p)
	}
	_, err = f.svc.FetchPackage(context.Background(), cloud.Package{OS: "linux", Arch: "arm64", Format: "deb", URL: badURL, SHA256: strings.Repeat("ab", 32)})
	var ae *apiv1.Error
	if !cloud.IsPermanent(err) || !errors.As(err, &ae) || ae.Details["reason"] != "package_checksum" {
		t.Fatalf("tampered package: %v", err)
	}
	_ = time.Second
}

// TestProvisionNoPackagePrecondition: an image without Eridian and no
// matching package is refused (no_package, field image) by the estimate
// and by CreateProvision, and nothing is launched.
func TestProvisionNoPackagePrecondition(t *testing.T) {
	f := newFixture(t)
	f.fp.Set(func(p *fake.Provider) {
		p.Offer.Images = append(p.Offer.Images, apiv1.CloudOption{ID: "debian-12", Name: "Debian 12", OS: "linux", Arch: "amd64"},
			apiv1.CloudOption{ID: "win-2022", Name: "Windows Server 2022", OS: "windows", Arch: "amd64"})
	})
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 2)
	req.Image = "debian-12"
	if _, err := f.svc.Estimate(f.ctx, req); !noPackage(err) {
		t.Fatalf("estimate: %v", err)
	}
	req.ConfirmMonthlyUSDMicros = 1
	if _, _, err := f.svc.CreateProvision(f.ctx, f.owner, req); !noPackage(err) {
		t.Fatalf("create: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(f.fp.Instances()); n != 0 {
		t.Fatalf("refused provision launched %d instances", n)
	}
	if list, err := f.svc.ListProvisions(f.ctx, "", "", 100); err != nil || len(list) != 0 {
		t.Fatalf("refused provision stored: %v %v", list, err)
	}
	jobs, err := f.st.Jobs(f.ctx, "", 100)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("refused provision queued jobs: %d %v", len(jobs), err)
	}

	// An Eridian image needs no package; nothing to warn about.
	ok := request(a.ID, 1)
	est, err := f.svc.Estimate(f.ctx, ok)
	if err != nil || len(est.Warnings) != 0 {
		t.Fatalf("eridian image estimate: %+v %v", est, err)
	}
	f.provision(ok)
}

// TestProvisionWithPackage: a matching package (any Linux format for the
// architecture) lets a public image provision; Windows needs an msi.
func TestProvisionWithPackage(t *testing.T) {
	f := newFixture(t)
	f.cfg.Packages = []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: "https://pkg.example.test/e_amd64.rpm", SHA256: strings.Repeat("cd", 32)}}
	f.fp.Set(func(p *fake.Provider) {
		p.Offer.Images = append(p.Offer.Images, apiv1.CloudOption{ID: "debian-12", Name: "Debian 12", OS: "linux", Arch: "amd64"},
			apiv1.CloudOption{ID: "win-2022", Name: "Windows Server 2022", OS: "windows", Arch: "amd64"})
	})
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 1)
	req.Image = "debian-12"
	if _, err := f.svc.Estimate(f.ctx, req); err != nil {
		t.Fatalf("linux with package: %v", err)
	}
	req.Image = "win-2022"
	if _, err := f.svc.Estimate(f.ctx, req); !noPackage(err) {
		t.Fatalf("windows without msi: %v", err)
	}
}

func noPackage(err error) bool {
	var e *apiv1.Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Code == apiv1.CodeFailedPrecondition && e.Field == "image" && e.Details["reason"] == "no_package"
}

// TestCheckResultFieldsAndMessage: missing permissions are listed once
// (in missing, not repeated in the message) with the provider account and
// per-item help; a credential error names its data field.
func TestCheckResultFieldsAndMessage(t *testing.T) {
	f := newFixture(t)
	f.start()
	f.fp.Set(func(p *fake.Provider) {
		p.Missing = []string{"compute.create", "service:compute.googleapis.com"}
		p.Help = []apiv1.CloudAccessHelp{{Item: "service:compute.googleapis.com", Text: "Enable it", URL: "https://console.cloud.google.com/apis/library/compute.googleapis.com"}}
	})
	_, err := f.svc.CreateAccount(f.ctx, f.owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudFake, Name: "Limited", CredentialRef: "fake-main"})
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "compute.create") {
		t.Fatalf("connect: %v", err)
	}
	f.fp.Set(func(p *fake.Provider) { p.Missing, p.Help = nil, nil })
	a := f.account("Main", "fake-main")
	f.fp.Set(func(p *fake.Provider) {
		p.Missing = []string{"compute.create", "service:compute.googleapis.com"}
		p.Help = []apiv1.CloudAccessHelp{{Item: "service:compute.googleapis.com", Text: "Enable it"}}
	})
	a, err = f.svc.CheckAccount(f.ctx, f.owner, a.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	c := a.LastCheck
	if c.OK || c.ProviderAccount != "acct-0001" || len(c.Missing) != 2 || len(c.Help) != 1 || strings.Contains(c.Error, "compute.create") ||
		!strings.Contains(c.Error, "acct-0001") {
		t.Fatalf("check: %+v", c)
	}
	f.fp.Set(func(p *fake.Provider) {
		p.Missing, p.Help = nil, nil
		p.ValidateErr = cloud.CredentialError(apiv1.CloudAWS, "console", "regions", `regions: "useast" is not a region name`)
	})
	a, err = f.svc.CheckAccount(f.ctx, f.owner, a.ID, 0)
	if err != nil || a.LastCheck.Field != "data.regions" || a.LastCheck.ErrorCode != apiv1.CodeFailedPrecondition {
		t.Fatalf("field check: %+v %v", a.LastCheck, err)
	}
}
