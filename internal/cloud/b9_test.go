package cloud_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/dnsports"
	"eridian/internal/store"
)

// rewrite changes the stored provision record directly, the way an older
// controller left it (no revision check, no events).
func (f *fixture) rewrite(id string, fn func(p *apiv1.CloudProvision)) {
	f.t.Helper()
	err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceCloudProvision, id)
		if err != nil {
			return err
		}
		var p apiv1.CloudProvision
		if err := json.Unmarshal(res.Data, &p); err != nil {
			return err
		}
		fn(&p)
		b, _ := json.Marshal(p)
		_, err = tx.Update(apiv1.ResourceCloudProvision, id, res.Revision, b, store.Change{Actor: f.owner, Summary: "older controller"})
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// TestRemovalWithSeveralServers (B9): three servers waiting for approval;
// one approved, one removed, one still pending: the provision keeps
// waiting. Removing the pending one leaves only the approved server, so
// it reads completed (not canceled, not stuck).
func TestRemovalWithSeveralServers(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 3)).ID, apiv1.CloudAwaitingApproval)
	for _, sv := range p.Servers {
		if sv.HostFirewall != apiv1.HostFirewallNone {
			t.Fatalf("host firewall not recorded: %+v", sv)
		}
	}
	f.approve(p.Servers[0].NodeID)
	p, _ = f.svc.GetProvision(f.ctx, p.ID)
	p, err := f.svc.RemoveServer(f.ctx, f.owner, p.ID, 2, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	p = f.waitCleanup(p.ID, "done")
	if p.State != apiv1.CloudAwaitingApproval || p.Servers[1].State != apiv1.CloudServerDeleted || p.Servers[2].State != apiv1.CloudServerEnrolled {
		t.Fatalf("one pending left: %s %+v", p.State, p.Servers)
	}
	if p, err = f.svc.RemoveServer(f.ctx, f.owner, p.ID, 3, p.Revision); err != nil {
		t.Fatal(err)
	}
	p = f.waitCleanup(p.ID, "done")
	if p.State != apiv1.CloudCompleted || p.Servers[0].State != apiv1.CloudServerApproved || f.fp.Live() != 1 {
		t.Fatalf("approved one left: %s %+v live %d", p.State, p.Servers, f.fp.Live())
	}
	if n := len(f.events("cloud_provision.canceled")); n != 0 {
		t.Fatalf("canceled events %d", n)
	}
	// The approved server cannot be removed while in use.
	if _, err := f.svc.RemoveServer(f.ctx, f.owner, p.ID, 1, 0); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("remove approved: %v", err)
	}
}

// TestRemovalQueuedBeforeRestart (B9): the last server's removal is
// requested while the controller is down (or stops before the cleanup
// ran); the next controller deletes it and ends the provision canceled.
func TestRemovalQueuedBeforeRestart(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	p := f.waitState(f.provision(request(a.ID, 1)).ID, apiv1.CloudAwaitingApproval)
	f.stop()
	p, err := f.svc.RemoveServer(f.ctx, f.owner, p.ID, 1, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if p.State != apiv1.CloudAwaitingApproval || p.Servers[0].State != apiv1.CloudServerDeleting {
		t.Fatalf("queued: %s %+v", p.State, p.Servers)
	}
	f.start()
	p = f.waitCleanup(p.ID, "done")
	if p.State != apiv1.CloudCanceled || p.Step != "every server removed" || f.fp.Live() != 0 {
		t.Fatalf("after restart: %s %q %+v live %d", p.State, p.Step, p.Servers, f.fp.Live())
	}
}

// TestStuckRecordSettlesAtStart (B9): records an older controller left
// awaiting_approval with every server deleted are canceled once when the
// new controller starts (retryable); records with a server left are not
// touched.
func TestStuckRecordSettlesAtStart(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	stuck := f.waitState(f.provision(request(a.ID, 2)).ID, apiv1.CloudAwaitingApproval)
	half := f.waitState(f.provision(request(a.ID, 2)).ID, apiv1.CloudAwaitingApproval)
	f.stop()
	// As 1.4.0-rc1 and earlier left them: servers deleted, state kept.
	f.rewrite(stuck.ID, func(p *apiv1.CloudProvision) {
		for i := range p.Servers {
			p.Servers[i].State, p.Servers[i].NodeID = apiv1.CloudServerDeleted, ""
		}
	})
	f.rewrite(half.ID, func(p *apiv1.CloudProvision) { p.Servers[0].State = apiv1.CloudServerDeleted })
	before, _ := f.svc.GetProvision(f.ctx, stuck.ID)
	if before.State != apiv1.CloudAwaitingApproval {
		t.Fatalf("not stuck: %s", before.State)
	}
	f.start()
	p := f.wait(stuck.ID, "settled", func(p apiv1.CloudProvision) bool { return p.State == apiv1.CloudCanceled })
	if p.Step != "every server removed" || !p.State.Terminal() {
		t.Fatalf("settled: %s %q", p.State, p.Step)
	}
	if evs := f.events("cloud_provision.canceled"); len(evs) != 1 || !strings.Contains(string(evs[0].Data), "found_at_start") {
		t.Fatalf("events %+v", evs)
	}
	if h, _ := f.svc.GetProvision(f.ctx, half.ID); h.State != apiv1.CloudAwaitingApproval {
		t.Fatalf("half: %s", h.State)
	}
	// A second start changes nothing.
	f.stop()
	f.start()
	time.Sleep(100 * time.Millisecond)
	if q, _ := f.svc.GetProvision(f.ctx, stuck.ID); q.Revision != p.Revision || len(f.events("cloud_provision.canceled")) != 1 {
		t.Fatalf("settled twice: rev %d -> %d", p.Revision, q.Revision)
	}
	if _, err := f.svc.Retry(f.ctx, f.owner, stuck.ID, p.Revision); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

// TestHostFirewallWarningForOlderInstalls (B9): a Linux server installed
// before 1.4.0 (no host_firewall recorded) with its nameserver switch on
// gets the warning with the exact command; servers the new installer set
// up do not, and nothing is shown while the switch is off. dnsports drops
// the warning once the port check gets answers.
func TestHostFirewallWarningForOlderInstalls(t *testing.T) {
	f := newFixture(t)
	f.opts.NameserverPoll = 20 * time.Millisecond
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 2)
	req.Approval = apiv1.CloudApprovalAuto
	p := f.waitState(f.provision(req).ID, apiv1.CloudCompleted)
	old, cur := p.Servers[0], p.Servers[1]
	f.stop()
	f.rewrite(p.ID, func(p *apiv1.CloudProvision) { p.Servers[0].HostFirewall = "" })
	f.start()
	time.Sleep(100 * time.Millisecond)
	if got := f.svc.NameserverProblems(old.NodeID); len(got) != 0 {
		t.Fatalf("warning while off: %q", got)
	}
	f.setNameserver(apiv1.NodeDefaultsID, true)
	eventually(t, "both open", func() bool { return f.fp.NameserverOpen(old.InstanceID) && f.fp.NameserverOpen(cur.InstanceID) })
	var warn string
	eventually(t, "warning", func() bool {
		for _, s := range f.svc.NameserverProblems(old.NodeID) {
			if strings.HasPrefix(s, dnsports.HostFirewallPrefix) {
				warn = s
			}
		}
		return warn != ""
	})
	for _, want := range []string{old.Name, "sudo ufw allow 53/udp && sudo ufw allow 53/tcp",
		"sudo firewall-cmd --permanent --add-port=53/udp --add-port=53/tcp && sudo firewall-cmd --reload"} {
		if !strings.Contains(warn, want) {
			t.Fatalf("warning lacks %q: %s", want, warn)
		}
	}
	if warn != cloud.HostFirewallProblem(old.Name) {
		t.Fatalf("warning %q", warn)
	}
	for _, s := range f.svc.NameserverProblems(cur.NodeID) {
		if strings.HasPrefix(s, dnsports.HostFirewallPrefix) {
			t.Fatalf("new install warned: %s", s)
		}
	}
	// Off: provider firewall closed again, no warning.
	f.setNameserver(apiv1.NodeDefaultsID, false)
	eventually(t, "closed", func() bool { return !f.fp.NameserverOpen(old.InstanceID) })
	eventually(t, "no warning", func() bool { return len(f.svc.NameserverProblems(old.NodeID)) == 0 })
}
