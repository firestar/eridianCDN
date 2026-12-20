package cloud_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
)

func TestClassifyCallback(t *testing.T) {
	cases := []struct {
		url, reach, reason string
		port               int
	}{
		{"", apiv1.CallbackUnset, "", 7404},
		{"https://ctl.example.com:7404", apiv1.CallbackPublic, "", 7404},
		{"https://ctl.example.com", apiv1.CallbackPublic, "", 443},
		{"https://203.0.113.10:7404", apiv1.CallbackPublic, "", 7404},
		{"https://[2001:db8::1]:7404", apiv1.CallbackPublic, "", 7404},
		{"https://127.0.0.1:7404", apiv1.CallbackPrivate, "loopback", 7404},
		{"https://localhost:7404", apiv1.CallbackPrivate, "loopback", 7404},
		{"https://[::1]:7404", apiv1.CallbackPrivate, "loopback", 7404},
		{"https://10.1.2.3:7404", apiv1.CallbackPrivate, "private_network", 7404},
		{"https://172.16.0.9:7404", apiv1.CallbackPrivate, "private_network", 7404},
		{"https://192.168.1.20:9000", apiv1.CallbackPrivate, "private_network", 9000},
		{"https://[fd00::5]:7404", apiv1.CallbackPrivate, "private_network", 7404},
		{"https://169.254.10.1:7404", apiv1.CallbackPrivate, "link_local", 7404},
		{"https://[fe80::1]:7404", apiv1.CallbackPrivate, "link_local", 7404},
		{"https://100.64.1.1:7404", apiv1.CallbackPrivate, "shared_address", 7404},
		{"https://nas.local:7404", apiv1.CallbackPrivate, "local_name", 7404},
		{"https://ctl.example.internal:7404", apiv1.CallbackPrivate, "local_name", 7404},
		{"https://router.home.arpa:7404", apiv1.CallbackPrivate, "local_name", 7404},
		{"https://ctl.lan:7404", apiv1.CallbackPrivate, "local_name", 7404},
		{"https://controller:7404", apiv1.CallbackPrivate, "single_label", 7404},
	}
	for _, c := range cases {
		reach, reason, port := cloud.ClassifyCallback(c.url)
		if reach != c.reach || reason != c.reason || port != c.port {
			t.Errorf("%q: got %s/%s/%d, want %s/%s/%d", c.url, reach, reason, port, c.reach, c.reason, c.port)
		}
	}
}

func check(r apiv1.CloudReadiness, id string) apiv1.CloudReadinessCheck {
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	return apiv1.CloudReadinessCheck{}
}

func TestReadiness(t *testing.T) {
	f := newFixture(t)
	f.start()
	// Loopback callback, no packages: ready (nothing blocks) with warnings.
	r := f.svc.Readiness()
	if r.Schema != apiv1.SchemaCloudReadiness || !r.Ready || !r.CallbackSet || r.CallbackReachability != apiv1.CallbackPrivate ||
		r.CallbackReason != "loopback" || len(r.Packages) != 5 {
		t.Fatalf("readiness: %+v", r)
	}
	if c := check(r, "callback_reachable"); c.Status != apiv1.ReadyWarning || c.ConfigKey != "controller.cloud.callback_url" || c.Fix == "" || !strings.Contains(c.Doc, "operator-guide.md") {
		t.Fatalf("reachable: %+v", c)
	}
	if c := check(r, "node_port"); !strings.Contains(c.Title, "port") || r.NodePort == 0 {
		t.Fatalf("node port: %+v %d", c, r.NodePort)
	}
	if c := check(r, "packages"); c.Status != apiv1.ReadyWarning || !strings.Contains(c.Title, "No first-boot packages") {
		t.Fatalf("packages: %+v", c)
	}

	// Unset callback blocks; a public one with every package is all ok.
	unset := cloud.New(nil, f.en, &config.Cloud{}, cloud.Options{})
	r = unset.Readiness()
	if r.Ready || r.CallbackSet || check(r, "callback_url").Status != apiv1.ReadyBlocking {
		t.Fatalf("unset: %+v", r)
	}
	sha := strings.Repeat("ab", 32)
	full := cloud.New(nil, f.en, &config.Cloud{CallbackURL: "https://ctl.example.com:7404", Packages: []config.CloudPackage{
		{OS: "linux", Arch: "amd64", URL: "https://pkg.example.com/e_amd64.deb", SHA256: sha},
		{OS: "linux", Arch: "amd64", URL: "https://pkg.example.com/e_amd64.rpm", SHA256: sha},
		{OS: "linux", Arch: "arm64", URL: "https://pkg.example.com/e_arm64.deb", SHA256: sha},
		{OS: "linux", Arch: "arm64", URL: "https://pkg.example.com/e_arm64.rpm", SHA256: sha},
		{OS: "windows", Arch: "amd64", URL: "https://pkg.example.com/e.msi", SHA256: sha},
	}}, cloud.Options{})
	r = full.Readiness()
	for _, c := range r.Checks {
		if c.Status != apiv1.ReadyOK {
			t.Fatalf("full: %+v", c)
		}
	}
	for _, p := range r.Packages {
		if !p.Available {
			t.Fatalf("package %+v", p)
		}
	}
}

// TestProvisionNoPackagePrecondition: an image without Eridian and no
// matching first-boot package is refused (no_package, field image) by the
// estimate and by CreateProvision, and nothing is launched. A private
// callback URL only warns.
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

	// An Eridian image needs no package; the loopback callback warns.
	ok := request(a.ID, 1)
	est, err := f.svc.Estimate(f.ctx, ok)
	if err != nil || len(est.Warnings) != 1 || est.Warnings[0].Code != "private_callback_url" {
		t.Fatalf("eridian image estimate: %+v %v", est, err)
	}
	p := f.provision(ok)
	if len(p.Estimate.Warnings) != 1 {
		t.Fatalf("provision lost the warning: %+v", p.Estimate)
	}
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
