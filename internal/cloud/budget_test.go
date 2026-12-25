package cloud_test

import (
	"cmp"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
	"eridian/internal/secrets"
)

// Contract v49 (card B0): a budget provider through the engine, with the
// fake standing in for Hetzner Cloud: plan-sized disks, EUR prices,
// included traffic and the controller-made SSH host key.

type budget struct {
	*fixture
	r *fake.Regional
}

func newBudget(t *testing.T) *budget {
	t.Helper()
	f := newFixture(t)
	r := fake.NewBudget(fakeSecret, apiv1.CloudHetzner)
	t.Cleanup(r.Close)
	r.Boot = f.boot
	f.fp = r.Provider
	f.cfg.Credentials = append(f.cfg.Credentials, config.CloudCredential{Name: "hz-main", Provider: apiv1.CloudHetzner,
		File: f.secretFile("hz.json", `{"account":"hz-project-1","secret":"`+fakeSecret+`"}`, 0o600)})
	b := &budget{fixture: f, r: r}
	f.svc = cloud.New(auth.Static(f.st), f.en, f.cfg, withProvider(f.opts, r))
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { _ = f.svc.Run(ctx); close(done) }()
	var once sync.Once
	f.stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(f.stop)
	return b
}

func (b *budget) account() apiv1.CloudAccount {
	b.t.Helper()
	a, err := b.svc.CreateAccount(b.ctx, b.owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudHetzner, Name: "Hetzner project", CredentialRef: "hz-main"})
	if err != nil {
		b.t.Fatal(err)
	}
	return a
}

func (b *budget) setRates(rates map[string]string) {
	b.t.Helper()
	cur, err := b.svc.CloudSettings(b.ctx)
	if err != nil {
		b.t.Fatal(err)
	}
	cur.CurrencyRates = rates
	if rates == nil {
		cur.CurrencyRates = map[string]string{} // {} clears
	}
	if _, err := b.svc.PutCloudSettings(b.ctx, b.owner, cur.Revision, cur); err != nil {
		b.t.Fatal(err)
	}
}

func budgetRequest(accountID, size string) apiv1.CloudProvisionRequest {
	return apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: accountID, Region: "fsn1",
		Image: "ubuntu-24.04", Size: size, Network: "public", DiskGiB: 10, Quantity: 2, NamePrefix: "hz", MaxAttempts: 1}
}

func reason(err error) string {
	var e *apiv1.Error
	if ae, ok := err.(*apiv1.Error); ok {
		e = ae
	}
	if e == nil {
		return ""
	}
	return e.Details["reason"]
}

// Item 4-6: included disk, included traffic, EUR with a USD equivalent.
func TestBudgetEstimateIncludedDiskTrafficEUR(t *testing.T) {
	b := newBudget(t)
	a := b.account()
	b.setRates(map[string]string{"EUR": "1.10"})
	est, err := b.svc.Estimate(b.ctx, budgetRequest(a.ID, "cx22"))
	if err != nil {
		t.Fatal(err)
	}
	if est.Currency != "USD" || est.NativeCurrency != "EUR" || est.CurrencyRate != "1.10" || est.CurrencyRateMissing {
		t.Fatalf("currency: %+v", est)
	}
	// 4.59 EUR × 1.10 = 5.049 USD; the disk is part of the plan.
	if est.ComputeNativeMicros != 4_590_000 || est.ComputeUSDMicros != 5_049_000 || est.DiskUSDMicros != 0 || est.DiskNativeMicros != 0 ||
		est.PerServerUSDMicros != 5_049_000 || est.MonthlyUSDMicros != 10_098_000 || est.MonthlyNativeMicros != 9_180_000 {
		t.Fatalf("amounts: %+v", est)
	}
	if !est.DiskIncluded || est.DiskGiB != 40 {
		t.Fatalf("disk_gib must follow the size: %+v", est)
	}
	if est.IncludedTrafficBytes == nil || *est.IncludedTrafficBytes != 20*fake.TiB || !strings.Contains(est.Note, "beyond what the size includes") {
		t.Fatalf("traffic: %v %q", est.IncludedTrafficBytes, est.Note)
	}
	// Absent traffic stays unknown (never zero).
	est2, err := b.svc.Estimate(b.ctx, budgetRequest(a.ID, "cx-unknown"))
	if err != nil || est2.IncludedTrafficBytes != nil {
		t.Fatalf("unknown traffic: %v %v", err, est2.IncludedTrafficBytes)
	}
	// The region catalog: amounts in USD, native prices beside them, no
	// disk price needed.
	cat, err := b.svc.RegionCatalog(b.ctx, a.ID, "fsn1", apiv1.CloudCatalogQuery{List: apiv1.CatalogSizes})
	if err != nil {
		t.Fatal(err)
	}
	if cat.Currency != "USD" || cat.NativeCurrency != "EUR" || cat.CurrencyRate != "1.10" || cat.Prices != apiv1.PriceKnown {
		t.Fatalf("catalog: %+v", cat)
	}
	for _, z := range cat.Sizes.Items {
		if z.NativeCurrency != "EUR" || z.MonthlyNativeMicros == 0 || z.MonthlyUSDMicros == 0 || z.IncludedDiskGiB == 0 || z.PriceState != apiv1.PriceKnown {
			t.Errorf("size %+v", z)
		}
	}
	// Creating records the included disk on the provision.
	req := budgetRequest(a.ID, "cx22")
	req.ConfirmMonthlyUSDMicros, req.ConfirmCurrencyRate = est.MonthlyUSDMicros, est.CurrencyRate
	b.stop() // no worker: only the record is checked
	p, created, err := b.svc.CreateProvision(b.ctx, b.owner, req)
	if err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	if p.DiskGiB != 40 || p.Estimate.NativeCurrency != "EUR" {
		t.Fatalf("provision disk %d estimate %+v", p.DiskGiB, p.Estimate)
	}
}

// Item 6: no rate -> native price shows, creation blocked naming the
// setting; a rate change after review invalidates the confirmation.
func TestBudgetCurrencyRateMissingAndChanged(t *testing.T) {
	b := newBudget(t)
	b.stop()
	a := b.account()
	cat, err := b.svc.RegionCatalog(b.ctx, a.ID, "fsn1", apiv1.CloudCatalogQuery{List: apiv1.CatalogSizes})
	if err != nil {
		t.Fatal(err)
	}
	if !cat.CurrencyRateMissing || cat.NativeCurrency != "EUR" {
		t.Fatalf("catalog without a rate: %+v", cat)
	}
	for _, z := range cat.Sizes.Items {
		if !z.CurrencyRateMissing || z.MonthlyUSDMicros != 0 || z.MonthlyNativeMicros == 0 || z.PriceState != apiv1.PriceUnavailable {
			t.Errorf("size without a rate: %+v", z)
		}
	// Still sorted by monthly price: the native one without a USD rate.
	if !slices.IsSortedFunc(cat.Sizes.Items, func(x, y apiv1.CloudSize) int { return cmp.Compare(x.MonthlyNativeMicros, y.MonthlyNativeMicros) }) {
		t.Errorf("sizes without a rate not in native price order: %+v", cat.Sizes.Items)
	}
	if len(cat.Sizes.Items) < 2 || cat.Sizes.Items[0].MonthlyNativeMicros == cat.Sizes.Items[len(cat.Sizes.Items)-1].MonthlyNativeMicros {
		t.Errorf("fixture needs sizes of different prices: %+v", cat.Sizes.Items)
	}
	}
	est, err := b.svc.Estimate(b.ctx, budgetRequest(a.ID, "cx22"))
	if err != nil {
		t.Fatal(err)
	}
	if !est.CurrencyRateMissing || est.MonthlyUSDMicros != 0 || est.MonthlyNativeMicros != 9_180_000 || est.HighCost {
		t.Fatalf("estimate without a rate: %+v", est)
	}
	found := false
	for _, w := range est.Warnings {
		found = found || (w.Code == "currency_rate_missing" && strings.Contains(w.Message, "currency_rates"))
	}
	if !found {
		t.Fatalf("no currency_rate_missing warning: %+v", est.Warnings)
	}
	for _, confirm := range []int64{0, 10_098_000} {
		req := budgetRequest(a.ID, "cx22")
		req.ConfirmMonthlyUSDMicros = confirm
		_, _, err := b.svc.CreateProvision(b.ctx, b.owner, req)
		if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || reason(err) != "currency_rate_missing" ||
			!strings.Contains(err.Error(), "currency_rates") || !strings.Contains(err.Error(), "EUR") {
			t.Fatalf("confirm %d without a rate: %v", confirm, err)
		}
	}
	// Review at 1.10, then the rate changes to 1.20.
	b.setRates(map[string]string{"EUR": "1.10"})
	est, err = b.svc.Estimate(b.ctx, budgetRequest(a.ID, "cx22"))
	if err != nil {
		t.Fatal(err)
	}
	b.setRates(map[string]string{"EUR": "1.20"})
	req := budgetRequest(a.ID, "cx22")
	req.ConfirmMonthlyUSDMicros, req.ConfirmCurrencyRate = est.MonthlyUSDMicros, est.CurrencyRate
	_, _, err = b.svc.CreateProvision(b.ctx, b.owner, req)
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || reason(err) != "currency_rate_changed" {
		t.Fatalf("rate changed after review: %v", err)
	}
	// Even when the USD amount happens to match, the reviewed rate must.
	est, _ = b.svc.Estimate(b.ctx, budgetRequest(a.ID, "cx22"))
	req.ConfirmMonthlyUSDMicros, req.ConfirmCurrencyRate = est.MonthlyUSDMicros, "1.10"
	if _, _, err = b.svc.CreateProvision(b.ctx, b.owner, req); reason(err) != "currency_rate_changed" {
		t.Fatalf("stale confirm_currency_rate accepted: %v", err)
	}
	// An older client's PUT without currency_rates keeps them.
	cur, _ := b.svc.CloudSettings(b.ctx)
	cur.CurrencyRates = nil
	cur.CatalogTTLSeconds = 900
	if next, err := b.svc.PutCloudSettings(b.ctx, b.owner, cur.Revision, cur); err != nil || next.CurrencyRates["EUR"] != "1.20" {
		t.Fatalf("rates lost on a PUT without them: %v %v", err, next.CurrencyRates)
	}
}

// Linux only on the budget providers.
func TestBudgetRefusesWindows(t *testing.T) {
	b := newBudget(t)
	b.stop()
	a := b.account()
	b.setRates(map[string]string{"EUR": "1.10"})
	req := budgetRequest(a.ID, "cx22")
	req.Image = "windows-2022"
	if _, err := b.svc.Estimate(b.ctx, req); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || !strings.Contains(err.Error(), "Linux servers only") {
		t.Fatalf("windows on hetzner: %v", err)
	}
}

func (b *budget) provisionOne() apiv1.CloudProvision {
	b.t.Helper()
	a := b.account()
	b.setRates(map[string]string{"EUR": "1.10"})
	req := budgetRequest(a.ID, "cx22")
	req.Quantity = 1
	est, err := b.svc.Estimate(b.ctx, req)
	if err != nil {
		b.t.Fatal(err)
	}
	req.ConfirmMonthlyUSDMicros, req.ConfirmCurrencyRate = est.MonthlyUSDMicros, est.CurrencyRate
	p, created, err := b.svc.CreateProvision(b.ctx, b.owner, req)
	if err != nil || !created {
		b.t.Fatalf("create: %v", err)
	}
	return p
}

// Item 7: the controller makes the first host key, pins it before
// connecting, and replaces it with a server-made key when revoking.
func TestBudgetGeneratedHostKeyPinnedAndReplaced(t *testing.T) {
	b := newBudget(t)
	p := b.provisionOne()
	p = b.waitState(p.ID, apiv1.CloudAwaitingApproval)
	p = b.wait(p.ID, "bootstrap revoked", func(p apiv1.CloudProvision) bool { return p.Servers[0].Bootstrap == apiv1.BootstrapRevoked })
	sv := p.Servers[0]
	inst := b.r.Instances()[0]
	if len(inst.Request.Bootstrap.SSHHostKey) == 0 || !strings.Contains(inst.UserData, "ERIDIAN_HOSTKEY_EOF") {
		t.Fatal("first-boot data carries no controller-made host key")
	}
	vm := b.ctl.VMs.Get(sv.Address)
	if !vm.GeneratedHostKey || vm.Rotations != 1 || !vm.Revoked {
		t.Fatalf("vm %+v", vm)
	}
	if sv.HostKeySource != apiv1.HostKeyGenerated || sv.HostKeyRotation != apiv1.HostKeyReplaced || sv.HostKey != vm.HostKey {
		t.Fatalf("server %+v vm key %s", sv, vm.HostKey)
	}
	pinned := b.events("cloud_provision.host_key_pinned")
	replaced := b.events("cloud_provision.host_key_replaced")
	if len(pinned) == 0 || len(replaced) != 1 || !strings.Contains(string(replaced[0].Data), sv.HostKey) {
		t.Fatalf("events pinned=%d replaced=%v", len(pinned), replaced)
	}
	// The private key is never stored, logged into events or returned.
	b.assertNoSecrets()
}

// Item 7: a server presenting another key (MITM) gets no credential.
func TestBudgetGeneratedHostKeyMITM(t *testing.T) {
	b := newBudget(t)
	b.onBoot = func(vm *cloudtest.VM) { vm.PresentKey = "SHA256:" + strings.Repeat("A", 43) }
	p := b.provisionOne()
	p = b.waitState(p.ID, apiv1.CloudFailed)
	sv := p.Servers[0]
	blob, _ := json.Marshal(p)
	if !strings.Contains(string(blob), "not the pinned") || sv.HostKey != "" {
		t.Fatalf("provision %s", blob)
	}
	vm := b.ctl.VMs.Get(b.r.Instances()[0].Address)
	if vm != nil && (vm.Installed != "" || vm.Node != nil || vm.Revoked) {
		t.Fatalf("credentials used on a MITM server: %+v", vm)
	}
}

// Item 7: a replacement the server misreports is not pinned; the
// controller-made key stays recorded and the failure is shown.
func TestBudgetHostKeyReplacementVerified(t *testing.T) {
	b := newBudget(t)
	b.onBoot = func(vm *cloudtest.VM) { vm.RotateLies = true }
	p := b.provisionOne()
	p = b.waitState(p.ID, apiv1.CloudAwaitingApproval)
	p = b.wait(p.ID, "bootstrap handled", func(p apiv1.CloudProvision) bool { return p.Servers[0].Bootstrap != apiv1.BootstrapActive })
	sv := p.Servers[0]
	vm := b.ctl.VMs.Get(sv.Address)
	if sv.HostKeyRotation != apiv1.HostKeyReplaceFailed || sv.HostKey == vm.HostKey || len(b.events("cloud_provision.host_key_replace_failed")) != 1 {
		t.Fatalf("misreported replacement pinned: %+v (vm %s)", sv, vm.HostKey)
	}
	// The server now presents an unverified key: revoking over it is
	// refused rather than sending the bootstrap key to it.
	if sv.Bootstrap != apiv1.BootstrapRevokeFailed || vm.Revoked {
		t.Fatalf("bootstrap %s revoked=%v", sv.Bootstrap, vm.Revoked)
	}
}

// AWS-style providers keep the console path (no controller-made key).
func TestConsolePathUnchangedForAWSStyle(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.provision(request(a.ID, 1))
	p = f.waitState(p.ID, apiv1.CloudAwaitingApproval)
	if sv := p.Servers[0]; sv.HostKeySource != apiv1.HostKeyConsole || sv.HostKeyRotation != "" {
		t.Fatalf("server %+v", sv)
	}
	if len(f.fp.Instances()[0].Request.Bootstrap.SSHHostKey) != 0 || strings.Contains(f.fp.Instances()[0].UserData, "ERIDIAN_HOSTKEY_EOF") {
		t.Fatal("console-path provider got a controller-made host key")
	}
}

// Item 3: a provider's stored-credential kind exists only once its
// adapter is built; the existing kinds keep their order.
func TestBudgetKindsFollowBuiltFlag(t *testing.T) {
	// 1.4.0 (card B7): every budget adapter is built.
	f := newFixture(t)
	kinds := func() []string {
		sec := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(t.TempDir(), secrets.DirName)})
		cloud.New(auth.Static(f.st), f.en, f.cfg, cloud.Options{Secrets: sec})
		var out []string
		for _, k := range sec.Kinds() {
			if strings.HasPrefix(k, "cloud.") {
				out = append(out, k)
			}
		}
		return out
	}
	// Every existing kind plus all five budget kinds (sec.Kinds is sorted).
	want := slices.Sorted(slices.Values([]string{"cloud.aws", "cloud.azure", "cloud.gcp",
		apiv1.CredentialKindHetzner, apiv1.CredentialKindDigitalOcean, apiv1.CredentialKindVultr, apiv1.CredentialKindLinode, apiv1.CredentialKindOVH}))
	if got := kinds(); !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	restoreOVH := apiv1.OverrideCloudProviderBuilt(apiv1.CloudOVH, false)
	got := kinds()
	restoreOVH()
	if slices.Contains(got, apiv1.CredentialKindOVH) {
		t.Fatalf("kinds with OVH unbuilt: %v", got)
	}
}
