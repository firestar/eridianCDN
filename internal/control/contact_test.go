package control

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// contacted returns an agent that applied and acknowledged its snapshot,
// with its clock. It is never stopped: restarts in these tests read the
// state a killed process leaves behind.
func contacted(t *testing.T, f *fixture, name string) (*Agent, *clock) {
	t.Helper()
	c, _ := f.node(name)
	a := f.agent(c, name)
	ac := &clock{}
	a.Now = ac.Now
	for range 2 { // snapshot, then acknowledgment
		if _, err := a.Exchange(f.ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	return a, ac
}

// restarted is a new agent process on a's state directory.
func restarted(f *fixture, a *Agent, name string, ac *clock) *Agent {
	b := f.agent(a.Identity, name)
	b.Now, b.DrainGrace, b.InFlight = ac.Now, a.DrainGrace, a.InFlight
	return b
}

// TestLastContactSurvivesRestart: a node killed and started again while
// the controller is down knows when it last heard from the controller,
// however old its configuration is.
func TestLastContactSurvivesRestart(t *testing.T) {
	f := newFixture(t)
	a, ac := contacted(t, f, "sfo-edge-01")
	ac.Advance(3 * time.Hour) // nothing changes, contact goes on
	if _, err := a.Exchange(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	last := a.Status().LastContact
	ac.Advance(10 * time.Minute)

	b := restarted(f, a, "sfo-edge-01", ac)
	st := b.Status()
	if d := last.Sub(st.LastContact); st.LastContact.IsZero() || d < -time.Second || d > time.Second {
		t.Fatalf("restarted agent: last contact %v, want %v", st.LastContact, last)
	}
	if st.Connected {
		t.Fatal("a contact of an earlier process is not a connection")
	}
}

// TestLastContactTrust: the persisted contact counts only for this
// identity and snapshot, and no clock change makes it look newer.
func TestLastContactTrust(t *testing.T) {
	f := newFixture(t)
	a, ac := contacted(t, f, "sfo-edge-01")
	p := filepath.Join(a.Dir, contactFile)
	good, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var doc contactDoc
	if err := json.Unmarshal(good, &doc); err != nil || doc.UptimeMS <= 0 && hostUptime() > 0 {
		t.Fatalf("%v %s", err, good)
	}
	doc.UptimeMS = (10 * time.Hour).Milliseconds()
	snap, err := os.ReadFile(filepath.Join(a.Dir, snapshotFile))
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name   string
		edit   func(d *contactDoc)
		raw    string        // file content instead of the document
		clock  time.Duration // wall clock at the restart, from the contact
		uptime time.Duration
		age    time.Duration // <0: not trusted
	}{
		{name: "same boot", clock: 10 * time.Minute, uptime: 10*time.Hour + 10*time.Minute, age: 10 * time.Minute},
		{name: "unknown uptime", clock: 10 * time.Minute, age: 10 * time.Minute},
		{name: "clock jumped forward", clock: 5 * time.Hour, uptime: 10*time.Hour + time.Minute, age: 5 * time.Hour},
		{name: "clock set back, still after the contact", clock: time.Minute, uptime: 12 * time.Hour, age: 2 * time.Hour},
		{name: "clock set back before the contact", clock: -time.Minute, uptime: 12 * time.Hour, age: -1},
		{name: "rebooted", clock: 30 * time.Minute, uptime: 5 * time.Minute, age: 30 * time.Minute},
		{name: "rebooted, clock set back", clock: time.Minute, uptime: 3 * time.Hour, age: 3 * time.Hour},
		{name: "other node", edit: func(d *contactDoc) { d.NodeID = apiv1.NewID(apiv1.PrefixNode) }, clock: time.Minute, age: -1},
		{name: "other cluster", edit: func(d *contactDoc) { d.CAPin = "sha256:other" }, clock: time.Minute, age: -1},
		{name: "other snapshot", edit: func(d *contactDoc) { d.Snapshot = snapshotSum([]byte("x")) }, clock: time.Minute, age: -1},
		{name: "corrupt", raw: `{"node_id":"no`, clock: time.Minute, age: -1},
		{name: "empty", raw: "\n", clock: time.Minute, age: -1},
		{name: "missing", raw: "-", clock: time.Minute, age: -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := doc
			if c.edit != nil {
				c.edit(&d)
			}
			b, _ := json.Marshal(d)
			if c.raw != "" {
				b = []byte(c.raw)
			}
			if err := os.WriteFile(p, b, 0o600); err != nil {
				t.Fatal(err)
			}
			if c.raw == "-" {
				os.Remove(p)
			}
			r := restarted(f, a, "sfo-edge-01", ac)
			now := doc.At.Add(c.clock)
			r.Now = func() time.Time { return now }
			r.uptime = func() time.Duration { return c.uptime }
			got := r.Status().LastContact
			if c.age < 0 {
				if !got.IsZero() {
					t.Fatalf("trusted: %v", got)
				}
			} else if age := now.Sub(got); age != c.age {
				t.Fatalf("age %v, want %v", age, c.age)
			}
			if _, ok := r.Snapshot(); !ok {
				t.Fatal("snapshot lost")
			}
		})
	}

	// A changed snapshot file no longer matches the contact.
	if err := os.WriteFile(p, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.Dir, snapshotFile), append(snap, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := restarted(f, a, "sfo-edge-01", ac).Status().LastContact; !got.IsZero() {
		t.Fatalf("contact trusted for another snapshot: %v", got)
	}
}

// TestLastContactWrites: at most one write per contactEvery, one for a new
// snapshot, one at a clean stop; the file is never newer than the contact.
func TestLastContactWrites(t *testing.T) {
	f := newFixture(t)
	a, ac := contacted(t, f, "sfo-edge-01")
	read := func() contactDoc {
		t.Helper()
		var d contactDoc
		b, err := os.ReadFile(filepath.Join(a.Dir, contactFile))
		if err != nil || json.Unmarshal(b, &d) != nil {
			t.Fatalf("%v %s", err, b)
		}
		return d
	}
	exchange := func() {
		t.Helper()
		if _, err := a.Exchange(f.ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	first, writes := read(), 0
	last := first
	for range 60 {
		ac.Advance(time.Second)
		exchange()
		d := read()
		if !d.At.Equal(last.At) {
			writes++
			last = d
		}
		if lag := a.Status().LastContact.Sub(d.At); lag < 0 || lag >= contactEvery {
			t.Fatalf("file is %v behind", lag)
		}
	}
	if writes < 2 || writes > 3 {
		t.Fatalf("%d writes in 60 s", writes)
	}

	// A new snapshot is confirmed at once.
	n := f.current(a.mustSnapshot(t).NodeID)
	if _, err := f.svc.SetMaintenance(f.ctx, f.owner, n.ID, n.Revision, apiv1.NodeMaintenance{Maintenance: true}); err != nil {
		t.Fatal(err)
	}
	exchange()
	if d := read(); d.Snapshot == last.Snapshot || d.Snapshot != a.snapSum {
		t.Fatal("contact not tied to the new snapshot")
	}

	// A clean stop writes the exact last contact.
	ac.Advance(time.Second)
	exchange()
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	a.Run(ctx)
	if d := read(); !d.At.Equal(a.Status().LastContact) {
		t.Fatalf("after a stop: %v, last contact %v", d.At, a.Status().LastContact)
	}
}

func (a *Agent) mustSnapshot(t *testing.T) apiv1.ClusterSnapshot {
	t.Helper()
	s, ok := a.Snapshot()
	if !ok {
		t.Fatal("no snapshot")
	}
	return s
}
