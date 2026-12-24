package cloud_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud/fake"
	"eridian/internal/store"
)

// setNameserver writes the nameserver switch into the agent settings
// record of id (a node, group or apiv1.NodeDefaultsID), as the node
// settings endpoints do once card D2 adds the keys.
func (f *fixture) setNameserver(id string, on bool) {
	f.t.Helper()
	err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		rec := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
			apiv1.NodeKeyNameserverEnabled: json.RawMessage(map[bool]string{true: "true", false: "false"}[on])}}
		b, _ := json.Marshal(rec)
		ch := store.Change{Actor: f.owner, Summary: "nameserver switch"}
		res, err := tx.Get(apiv1.ResourceAgentSettings, id)
		if err != nil {
			_, err = tx.Create(apiv1.ResourceAgentSettings, id, b, ch)
			return err
		}
		_, err = tx.Update(apiv1.ResourceAgentSettings, id, res.Revision, b, ch)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestNameserverFirewallFollowsSwitch (card D5): UDP and TCP 53 open on a
// cloud server only while its nameserver switch is on, also for a server
// that existed before (nothing is recreated); a failed change is reported
// as a problem and retried; a lost-on-stop address is warned about.
func TestNameserverFirewallFollowsSwitch(t *testing.T) {
	f := newFixture(t)
	f.opts.NameserverPoll = 20 * time.Millisecond
	f.start()
	a := f.account("Sandbox", "fake-main")
	req := request(a.ID, 2)
	req.Approval = apiv1.CloudApprovalAuto
	p := f.waitState(f.provision(req).ID, apiv1.CloudCompleted)
	ns, other := p.Servers[0], p.Servers[1]
	time.Sleep(100 * time.Millisecond)
	if f.fp.NameserverOpen(ns.InstanceID) || len(f.fp.NameserverLog()) != 0 {
		t.Fatalf("port 53 opened without the switch: %v", f.fp.NameserverLog())
	}
	if got := f.svc.NameserverProblems(ns.NodeID); len(got) != 0 {
		t.Fatalf("problems while off: %q", got)
	}
	created, _ := f.fp.Calls()

	f.setNameserver(ns.NodeID, true)
	eventually(t, "port 53 open", func() bool { return f.fp.NameserverOpen(ns.InstanceID) })
	if f.fp.NameserverOpen(other.InstanceID) {
		t.Fatal("the other server got port 53")
	}
	if c, d := f.fp.Calls(); c != created || d != 0 {
		t.Fatalf("servers recreated: %d creates, %d deletes", c-created, d)
	}
	probs := strings.Join(f.svc.NameserverProblems(ns.NodeID), "\n")
	if !strings.Contains(probs, "is not fixed") || !strings.Contains(probs, "docs/nameserver-servers.md") {
		t.Fatalf("address warning missing: %q", probs)
	}
	f.fp.Set(func(p *fake.Provider) { p.FixedAddresses = map[string]bool{ns.InstanceID: true} })

	// Turning it off fails once: reported, then retried.
	f.fp.Set(func(p *fake.Provider) { p.NameserverErr = errors.New("fake: firewall API down") })
	f.setNameserver(ns.NodeID, false)
	eventually(t, "close failure reported", func() bool {
		return strings.Contains(strings.Join(f.svc.NameserverProblems(ns.NodeID), "\n"), "could not close UDP and TCP 53")
	})
	f.fp.Set(func(p *fake.Provider) { p.NameserverErr = nil })
	eventually(t, "port 53 closed", func() bool { return !f.fp.NameserverOpen(ns.InstanceID) })
	eventually(t, "problem cleared", func() bool { return len(f.svc.NameserverProblems(ns.NodeID)) == 0 })

	// The cluster default turns every server on; a server's own record
	// wins over it.
	f.setNameserver(apiv1.NodeDefaultsID, true)
	eventually(t, "other open", func() bool { return f.fp.NameserverOpen(other.InstanceID) })
	time.Sleep(100 * time.Millisecond)
	if f.fp.NameserverOpen(ns.InstanceID) {
		t.Fatal("the server's own off record lost to the cluster default")
	}
	want := []string{"open " + ns.InstanceID, "close " + ns.InstanceID, "open " + other.InstanceID}
	if got := f.fp.NameserverLog(); !slices.Equal(got, want) {
		t.Fatalf("changes %v, want %v", got, want)
	}
	// With a fixed address the warning is gone.
	f.setNameserver(ns.NodeID, true)
	eventually(t, "reopen", func() bool { return f.fp.NameserverOpen(ns.InstanceID) })
	eventually(t, "no warning", func() bool { return len(f.svc.NameserverProblems(ns.NodeID)) == 0 })
}

// TestEstimateListsNameserverPorts (card D5): a request placed in a group
// whose nameserver switch is on shows UDP and TCP 53 in its firewall plan;
// other requests and the existing entries are unchanged.
func TestEstimateListsNameserverPorts(t *testing.T) {
	f := newFixture(t)
	f.start()
	a := f.account("Sandbox", "fake-main")
	grp := apiv1.NewID(apiv1.PrefixGroup)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		b, _ := json.Marshal(apiv1.Group{ID: grp, Name: "nameservers"})
		_, err := tx.Create(apiv1.ResourceGroup, grp, b, store.Change{Actor: f.owner, Summary: "group"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.setNameserver(grp, true)
	plain, err := f.svc.Estimate(f.ctx, request(a.ID, 1))
	if err != nil {
		t.Fatal(err)
	}
	req := request(a.ID, 1)
	req.Placement = &apiv1.CloudPlacement{GroupIDs: []string{grp}}
	est, err := f.svc.Estimate(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(est.Firewall.Entries) != len(plain.Firewall.Entries)+2 || est.Firewall.Validate() != nil {
		t.Fatalf("plan %+v", est.Firewall)
	}
	for i, e := range plain.Firewall.Entries {
		if est.Firewall.Entries[i].Name != e.Name || est.Firewall.Entries[i].Protocol != "tcp" {
			t.Fatalf("entry %d changed: %+v", i, est.Firewall.Entries[i])
		}
	}
	nsEntries := est.Firewall.Entries[len(plain.Firewall.Entries):]
	if nsEntries[0].Protocol != "udp" || nsEntries[1].Protocol != "tcp" || nsEntries[0].Ports[0] != 53 || !nsEntries[0].Public {
		t.Fatalf("nameserver entries %+v", nsEntries)
	}
}
