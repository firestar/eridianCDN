package cloud_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/cloudtest"
	"eridian/internal/cloud/fake"
	"eridian/internal/config"
)

// TestProvisionWithoutCallback (card PD2): on a controller nothing can
// connect to (no node listener at all), servers come up because the
// controller dials them: the first-boot data holds only a one-time key
// for the egress address, the controller pins the console host key,
// installs, enrolls the node over its control listener (reach), records
// its public controller_dials address and revokes the bootstrap key.
// approval=auto approves with the verified fingerprint; delivery stays
// held. No secret reaches the store.
func TestProvisionWithoutCallback(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 2)
	req.Roles = []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	est, err := f.svc.Estimate(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	// The plan opens the controller's access only to its egress address.
	var ctlEntry *apiv1.CloudFirewallEntry
	for i, e := range est.Firewall.Entries {
		if e.Purpose == apiv1.FirewallPurposeController {
			ctlEntry = &est.Firewall.Entries[i]
		}
	}
	if ctlEntry == nil || ctlEntry.Public || !slices.Equal(ctlEntry.Sources, []string{cloudtest.Egress}) || !slices.Equal(ctlEntry.Ports, []int{22, 7405}) {
		t.Fatalf("controller firewall entry: %+v", est.Firewall)
	}
	p := f.provision(req)
	p = f.waitState(p.ID, apiv1.CloudAwaitingApproval)
	for _, sv := range p.Servers {
		vm := f.ctl.VMs.Get(sv.Address)
		if sv.State != apiv1.CloudServerEnrolled || sv.Membership != apiv1.MembershipPending || sv.Delivery != apiv1.DeliveryHeld ||
			sv.HostKeySource != apiv1.HostKeyConsole || sv.HostKey != vm.HostKey || sv.Bootstrap != apiv1.BootstrapRevoked || !vm.Revoked ||
			sv.Transport != cloud.TransportSSH || sv.ReachEnrollmentID == "" || sv.ControlAddress != vm.Node.Listen || sv.Fingerprint != vm.Fingerprint {
			t.Fatalf("server: %+v", sv)
		}
		// The node is controller_dials at its control address.
		st, err := f.ctl.Reach.Status(f.ctx, sv.NodeID)
		if err != nil || st.Mode != apiv1.ReachControllerDials || len(st.Addresses) == 0 || st.Addresses[0].Role != apiv1.ReachRoleControl {
			t.Fatalf("reach of %s: %+v %v", sv.NodeID, st, err)
		}
	}
	for _, inst := range f.fp.Instances() {
		ud := inst.UserData
		if !strings.Contains(ud, `from="`+cloudtest.Egress+`"`) || strings.Contains(ud, "https://") || strings.Contains(ud, "erdn1.") {
			t.Fatalf("first-boot data of %s:\n%s", inst.ID, ud)
		}
		if !slices.Equal(inst.Request.Control.Sources, []string{cloudtest.Egress}) || inst.Request.Control.ControlPort != 7405 {
			t.Fatalf("create request access: %+v", inst.Request.Control)
		}
	}
	// One-time credentials are gone from the controller once revoked.
	if entries, _ := os.ReadDir(filepath.Join(f.dir, "bootstrap")); len(entries) != 0 {
		t.Fatalf("bootstrap credentials left: %v", entries)
	}
	if len(f.events("cloud_provision.bootstrap_revoked")) != 2 || len(f.events("cloud_provision.host_key_pinned")) != 2 {
		t.Fatal("bring-up events missing")
	}

	// approval=auto: approved with the verified fingerprint, still held.
	auto := request(a.ID, 1)
	auto.Approval, auto.NamePrefix = apiv1.CloudApprovalAuto, "auto"
	q := f.provision(auto)
	q = f.waitState(q.ID, apiv1.CloudCompleted)
	n := f.node(q.Servers[0].NodeID)
	if n.Membership != apiv1.MembershipApproved || n.Fingerprint != q.Servers[0].Fingerprint || q.Approval != apiv1.CloudApprovalAuto {
		t.Fatalf("auto approval: %+v", n)
	}
	f.assertNoSecrets()
}

func failedServer(t *testing.T, f *fixture, id string) (apiv1.CloudProvision, apiv1.CloudServer) {
	t.Helper()
	p := f.wait(id, "failed and cleaned up", func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudFailed && p.Cleanup == "done" })
	for _, inst := range f.fp.Instances() {
		if !inst.Deleted {
			t.Fatalf("instance %s left after the failure", inst.ID)
		}
	}
	return p, p.Servers[0]
}

// TestUnreachableServerFailsFast (card PD2 guardrail): a server the
// controller cannot reach (firewall, no route) fails after
// cloud.reach_timeout, not the 30-minute enroll timeout, with the reason
// and the egress address, and is deleted.
func TestUnreachableServerFailsFast(t *testing.T) {
	f := newFixture(t)
	f.onBoot = func(vm *cloudtest.VM) { vm.Unreachable = true }
	f.opts.EnrollTimeout = 10 * time.Minute
	f.start()
	a := f.account("Sandbox", "fake-main")
	start := time.Now()
	p := f.provision(request(a.ID, 1))
	p, sv := failedServer(t, f, p.ID)
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("failing took %s", took)
	}
	if sv.State != apiv1.CloudServerDeleted || !strings.Contains(p.Error, "could not reach") || !strings.Contains(p.Error, cloudtest.Egress) {
		t.Fatalf("unreachable: %s / %+v", p.Error, sv)
	}
	if n := len(f.events("cloud_provision.server_failed")); n != 1 {
		t.Fatalf("%d server_failed events", n)
	}
}

// TestServerThatNeverBootsSaysSo: an unreachable server whose console
// shows no host keys (an image that cannot boot on the size, seen with
// AlmaLinux 8 on a 0.5 GiB t3a.nano) fails as not booted, not as a
// firewall problem.
func TestServerThatNeverBootsSaysSo(t *testing.T) {
	f := newFixture(t)
	f.noConsole = true
	f.onBoot = func(vm *cloudtest.VM) { vm.Unreachable = true }
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.provision(request(a.ID, 1))
	p, sv := failedServer(t, f, p.ID)
	if sv.State != apiv1.CloudServerDeleted || !strings.Contains(p.Error, "did not finish booting") || strings.Contains(p.Error, "egress address") {
		t.Fatalf("never booted: %s / %+v", p.Error, sv)
	}
}

// TestWrongHostKeyFails: a server presenting a host key other than the
// one it printed on its console (a man in the middle) gets no credential:
// the server fails, the mismatch is audited, the instance is deleted.
func TestWrongHostKeyFails(t *testing.T) {
	f := newFixture(t)
	f.onBoot = func(vm *cloudtest.VM) { vm.PresentKey = "SHA256:" + strings.Repeat("M", 43) }
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.provision(request(a.ID, 1))
	p, _ = failedServer(t, f, p.ID)
	if !strings.Contains(p.Error, "pinned") || len(f.events("cloud_provision.host_key_mismatch")) != 1 {
		t.Fatalf("mismatch: %s", p.Error)
	}
	if vm := f.fp.Instances()[0]; f.ctl.VMs.Get(vm.Address).Installed != "" || f.ctl.VMs.Installs() != 0 {
		t.Fatal("installed on a server with the wrong identity")
	}
}

// TestMissingPackageFails: a public image whose package the controller
// cannot fetch (gone at the source) or that does not match its sha256
// fails the server with the reason; nothing is installed and the
// instance is deleted.
func TestMissingPackageFails(t *testing.T) {
	for _, c := range []struct {
		name, want string
		setup      func(f *fixture) config.CloudPackage
	}{
		{"gone", "answered HTTP 404", func(f *fixture) config.CloudPackage {
			u, sum := f.ctl.Pkgs.Add("eridian_1.0_amd64.deb", []byte("deb"))
			f.ctl.Pkgs.Remove("eridian_1.0_amd64.deb")
			return config.CloudPackage{OS: "linux", Arch: "amd64", URL: u, SHA256: sum}
		}},
		{"tampered", "not the verified", func(f *fixture) config.CloudPackage {
			u, _ := f.ctl.Pkgs.Add("eridian_1.0_amd64.deb", []byte("tampered"))
			return config.CloudPackage{OS: "linux", Arch: "amd64", URL: u, SHA256: strings.Repeat("ab", 32)}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.Packages = []config.CloudPackage{c.setup(f)}
			f.fp.Set(func(p *fake.Provider) {
				p.Offer.Images = append(p.Offer.Images, apiv1.CloudOption{ID: "debian-12", Name: "Debian 12", OS: "linux", Arch: "amd64"})
			})
			f.start()
			a := f.account("Sandbox", "fake-main")
			req := request(a.ID, 1)
			req.Image = "debian-12"
			p := f.provision(req)
			p, _ = failedServer(t, f, p.ID)
			if !strings.Contains(p.Error, c.want) || f.ctl.VMs.Installs() != 0 {
				t.Fatalf("%s: %s (installs %d)", c.name, p.Error, f.ctl.VMs.Installs())
			}
		})
	}
}
