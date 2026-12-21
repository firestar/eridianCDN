package cloud_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

const fakeSecret = "fake-provider-secret-value-0001"

// fixture is an isolated private controller (card PD2): store,
// enrollment and the reach service, and no node listener at all, so
// nothing can connect to it. A fake provider's instances "boot" by
// running their first-boot script on a simulated server (cloudtest.VMs):
// the engine dials it with the one-time credential, installs, and the
// reach service enrolls the node over a connection the controller opens.
// Nothing leaves the machine; nothing costs money.
type fixture struct {
	t     *testing.T
	ctx   context.Context
	dir   string
	st    *store.Store
	en    *enroll.Service
	ctl   *cloudtest.Controller
	owner apiv1.Actor
	cfg   *config.Cloud
	fp    *fake.Provider
	svc   *cloud.Service
	opts  cloud.Options
	stop  func()

	mu     sync.Mutex
	booted int
	// onBoot, when set, changes a VM before it answers.
	onBoot func(vm *cloudtest.VM)
	// noConsole, when set, keeps the host keys off the console (an OS
	// that never finished booting).
	noConsole bool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), dir: t.TempDir()}
	f.ctl = cloudtest.NewController(t, f.dir, nil, nil)
	f.st, f.en, f.owner = f.ctl.Store, f.ctl.Enroll, f.ctl.Owner

	f.fp = fake.New(fakeSecret)
	t.Cleanup(f.fp.Close)
	f.fp.Boot = f.boot
	f.cfg = &config.Cloud{EgressAddresses: []string{cloudtest.Egress}, Credentials: []config.CloudCredential{
		{Name: "fake-main", Provider: apiv1.CloudFake, File: f.secretFile("main.json", `{"account":"acct-0001","secret":"`+fakeSecret+`"}`, 0o600)},
		{Name: "fake-wrong", Provider: apiv1.CloudFake, File: f.secretFile("wrong.json", `{"account":"acct-0002","secret":"nope"}`, 0o600)},
		{Name: "fake-open", Provider: apiv1.CloudFake, File: f.secretFile("open.json", `{"account":"acct-0003","secret":"`+fakeSecret+`"}`, 0o644)},
		{Name: "aws-main", Provider: apiv1.CloudAWS, File: f.secretFile("aws.json", `{}`, 0o600)},
	}}
	f.opts = f.ctl.Options(cloud.Options{Lease: 3 * time.Second, Poll: 20 * time.Millisecond, BootPoll: 20 * time.Millisecond,
		Retry: 30 * time.Millisecond, CallTimeout: 5 * time.Second, EnrollTimeout: 20 * time.Second})
	return f
}

// boot simulates first boot: the instance runs and its first-boot script
// sets up the one-time credential; its host keys appear on the console.
func (f *fixture) boot(ctx context.Context, inst fake.Instance) {
	if strings.Contains(inst.UserData, "erdn1.") || strings.Contains(inst.UserData, "callback") {
		f.t.Errorf("first-boot data of %s carries an invitation or callback", inst.ID)
	}
	vm, console := f.ctl.VMs.Boot(inst.Address, inst.OS, inst.UserData)
	pre := false
	f.fp.Set(func(p *fake.Provider) {
		for _, im := range p.Offer.Images {
			pre = pre || (im.ID == inst.Request.Image && im.Eridian)
		}
	})
	f.ctl.VMs.Set(inst.Address, func(*cloudtest.VM) {
		vm.Preinstalled = pre // images tagged eridian-image need no package
		if f.onBoot != nil {
			f.onBoot(vm)
		}
	})
	if keys := cloud.ParseHostKeys(console); len(keys) > 0 && !f.noConsole {
		f.fp.SetHostKeys(inst.ID, keys)
	}
	f.fp.SetState(inst.ID, cloud.InstanceRunning)
	f.mu.Lock()
	f.booted++
	f.mu.Unlock()
}

func (f *fixture) secretFile(name, data string, perm os.FileMode) string {
	f.t.Helper()
	p := filepath.Join(f.dir, "creds", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), perm); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// start runs the engine until the test ends (or f.stop).
func (f *fixture) start() {
	f.t.Helper()
	f.svc = cloud.New(auth.Static(f.st), f.en, f.cfg, withProvider(f.opts, f.fp))
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { _ = f.svc.Run(ctx); close(done) }()
	var once sync.Once
	f.stop = func() { once.Do(func() { cancel(); <-done }) }
	f.t.Cleanup(f.stop)
}

func withProvider(o cloud.Options, p cloud.Provider) cloud.Options {
	o.Providers = []cloud.Provider{p}
	return o
}

func (f *fixture) account(name, ref string) apiv1.CloudAccount {
	f.t.Helper()
	a, err := f.svc.CreateAccount(f.ctx, f.owner, apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudFake, Name: name, CredentialRef: ref})
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func request(accountID string, quantity int) apiv1.CloudProvisionRequest {
	return apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: accountID, Region: "us-west-1",
		Image: "ubuntu-24.04", Size: "small", Network: "edge-net", DiskGiB: 128, Quantity: quantity, NamePrefix: "sfo-cloud", MaxAttempts: 3}
}

// provision estimates, confirms and creates.
func (f *fixture) provision(req apiv1.CloudProvisionRequest) apiv1.CloudProvision {
	f.t.Helper()
	est, err := f.svc.Estimate(f.ctx, req)
	if err != nil {
		f.t.Fatal(err)
	}
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	p, created, err := f.svc.CreateProvision(f.ctx, f.owner, req)
	if err != nil || !created {
		f.t.Fatalf("create: %v created=%v", err, created)
	}
	return p
}

func (f *fixture) wait(id, what string, cond func(apiv1.CloudProvision) bool) apiv1.CloudProvision {
	f.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var p apiv1.CloudProvision
	for time.Now().Before(deadline) {
		var err error
		if p, err = f.svc.GetProvision(f.ctx, id); err != nil {
			f.t.Fatal(err)
		}
		if cond(p) {
			return p
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := json.MarshalIndent(p, "", " ")
	f.t.Fatalf("timed out waiting for %s; last: %s", what, b)
	return p
}

func (f *fixture) waitState(id string, state apiv1.CloudProvisionState) apiv1.CloudProvision {
	f.t.Helper()
	return f.wait(id, "state "+string(state), func(p apiv1.CloudProvision) bool { return p.State == state })
}

func (f *fixture) waitCleanup(id, want string) apiv1.CloudProvision {
	f.t.Helper()
	return f.wait(id, "cleanup "+want, func(p apiv1.CloudProvision) bool { return p.Cleanup == want })
}

// cancel cancels with the current revision, retrying lost races against
// worker progress writes.
func (f *fixture) cancel(id string) apiv1.CloudProvision {
	f.t.Helper()
	for range 100 {
		cur, err := f.svc.GetProvision(f.ctx, id)
		if err != nil {
			f.t.Fatal(err)
		}
		p, err := f.svc.Cancel(f.ctx, f.owner, id, cur.Revision)
		if apiv1.CodeOf(err) == apiv1.CodeRevisionMismatch {
			continue
		}
		if err != nil {
			f.t.Fatal(err)
		}
		return p
	}
	f.t.Fatal("cancel kept losing revision races")
	return apiv1.CloudProvision{}
}

func (f *fixture) node(id string) apiv1.NodeIdentity {
	f.t.Helper()
	n, err := f.en.GetNode(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) approve(nodeID string) {
	f.t.Helper()
	n := f.node(nodeID)
	if _, err := f.en.Approve(f.ctx, f.owner, n.ID, n.Revision, n.Fingerprint); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) activeInvitations() int {
	f.t.Helper()
	invs, err := f.en.ListInvitations(f.ctx, "", 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	n := 0
	for _, inv := range invs {
		if inv.State == apiv1.InvitationActive {
			n++
		}
	}
	return n
}

func (f *fixture) events(typ string) []apiv1.Event {
	f.t.Helper()
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: typ, Limit: 1000})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs
}

// assertNoSecrets checks no event, resource or job carries an invitation
// token or the provider credential.
func (f *fixture) assertNoSecrets() {
	f.t.Helper()
	// Invitation tokens, the provider credential and the servers' one-time
	// bootstrap credentials (keys, passwords) never reach the store.
	secrets := []string{"erdn1.", fakeSecret, "PRIVATE KEY"}
	for _, vmInst := range f.fp.Instances() {
		if p := vmInst.Request.Bootstrap.WinRMPassword; p != "" {
			secrets = append(secrets, p)
		}
	}
	var blobs []string
	for _, ev := range f.events("") {
		b, _ := json.Marshal(ev)
		blobs = append(blobs, string(b))
	}
	_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
		for _, kind := range []apiv1.ResourceKind{apiv1.ResourceCloudAccount, apiv1.ResourceCloudProvision, apiv1.ResourceCloudRequest} {
			list, err := r.List(kind, "", 1000)
			if err != nil {
				f.t.Fatal(err)
			}
			for _, res := range list {
				blobs = append(blobs, string(res.Data))
			}
		}
		return nil
	})
	jobs, err := f.st.Jobs(f.ctx, "", 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, j := range jobs {
		blobs = append(blobs, string(j.Payload), j.LastError, string(j.Result))
	}
	for _, b := range blobs {
		for _, s := range secrets {
			if strings.Contains(b, s) {
				f.t.Fatalf("secret %q leaked into %s", s, b)
			}
		}
	}
}
