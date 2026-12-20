package listenctl

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/listenslot"
	"eridian/internal/store"
)

var owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}

func openStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func runSlot(t *testing.T, ctx context.Context, label string, addr string) *listenslot.Slot {
	t.Helper()
	s := listenslot.HTTP(&httpapi.Server{Label: label, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})})
	errc := make(chan error, 1)
	go func() { errc <- s.Run(ctx, addr) }()
	select {
	case <-s.Started():
	case err := <-errc:
		t.Fatalf("%s: %v", label, err)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not start", label)
	}
	return s
}

func tcp(addr string) net.Addr {
	a, _ := net.ResolveTCPAddr("tcp", addr)
	return a
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func reachable(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

type fixture struct {
	ctx   context.Context
	dir   string
	st    *store.Store
	api   *listenslot.Slot
	nodes *listenslot.Slot
	svc   *Service
	file  apiv1.ListenValues
}

func newFixture(t *testing.T, opts Options) *fixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &fixture{ctx: ctx, dir: t.TempDir()}
	f.st = openStore(t, f.dir)
	t.Cleanup(func() { f.st.Close() })
	f.file = apiv1.ListenValues{Listen: freeAddr(t), NodeListen: freeAddr(t), PublicURL: "http://eridian.example.com"}
	opts.File, opts.Dir = f.file, f.dir
	f.api = runSlot(t, ctx, "controller.api", f.file.Listen)
	f.nodes = runSlot(t, ctx, "controller.nodes", f.file.NodeListen)
	opts.API, opts.Nodes = f.api, f.nodes
	svc := New(auth.Static(f.st), opts)
	f.svc = svc
	if err := svc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	return f
}

func change(v apiv1.ListenValues) apiv1.ListenChange {
	return apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: v}
}

// TestListenConfirmOnNewListener: a listen change opens the new API
// listener next to the old one; confirming is refused on the old address
// and accepted on the new one, which then is the only one and survives a
// restart.
func TestListenConfirmOnNewListener(t *testing.T) {
	f := newFixture(t, Options{})
	oldAddr := f.file.Listen
	next := f.file
	next.Listen = freeAddr(t)
	v := f.svc.Validate(f.ctx, change(next))
	if !v.OK || !slices.Equal(v.Changed, []string{apiv1.ListenFieldListen}) || v.Reauth {
		t.Fatalf("validation %+v", v)
	}
	res, err := f.svc.Apply(f.ctx, owner, change(next), oldAddr, false)
	if err != nil {
		t.Fatal(err)
	}
	p := res.Pending
	if p == nil || !slices.Equal(res.Bound.API, sorted(oldAddr, next.Listen)) || p.ConfirmURL != "http://127.0.0.1:"+strconv.Itoa(apiv1.PortOf(next.Listen))+"/settings#listen" {
		t.Fatalf("trial %+v bound %v", p, res.Bound)
	}
	if !reachable(oldAddr) || !reachable(next.Listen) {
		t.Fatal("both listeners must serve during the trial")
	}
	if _, err := f.svc.Apply(f.ctx, owner, change(f.file), oldAddr, false); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("second trial: %v", err)
	}
	if _, err := f.svc.Confirm(f.ctx, owner, p.ID, tcp(oldAddr), ""); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("confirm from the old listener: %v", err)
	}
	got, err := f.svc.Confirm(f.ctx, owner, p.ID, tcp(next.Listen), "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Pending != nil || got.Current.Listen != next.Listen || got.LastOutcome == nil || got.LastOutcome.Outcome != apiv1.ListenTrialConfirmed {
		t.Fatalf("after confirm %+v", got)
	}
	waitFor(t, "old listener closed", func() bool { return slices.Equal(f.api.Addrs(), []string{next.Listen}) && !reachable(oldAddr) })
	// A restart binds the stored value.
	again := New(auth.Static(f.st), Options{File: f.file, Dir: f.dir, API: f.api})
	if err := again.Load(f.ctx); err != nil || again.Effective().Listen != next.Listen {
		t.Fatalf("after restart %+v %v", again.Effective(), err)
	}
}

func sorted(s ...string) []string {
	slices.Sort(s)
	return s
}
// TestPublicURLConfirmOnNewURL (ST5 gap): a public_url change is kept only
// by a request whose Origin is the new URL's; from the old address or
// without Origin (MCP, API clients) it is refused, so a typo cannot lock
// the console out — it reverts.
func TestPublicURLConfirmOnNewURL(t *testing.T) {
	f := newFixture(t, Options{})
	next := f.file
	next.PublicURL = "https://typo.example"
	res, err := f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false)
	if err != nil {
		t.Fatal(err)
	}
	p := res.Pending
	if p == nil || p.ConfirmURL != "https://typo.example/settings#listen" || len(p.Waiting) != 1 {
		t.Fatalf("trial %+v", p)
	}
	for _, origin := range []string{"", "http://eridian.example.com", "http://" + f.file.Listen, "https://typo.example.evil"} {
		_, err := f.svc.Confirm(f.ctx, owner, p.ID, tcp(f.file.Listen), origin)
		if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			t.Fatalf("confirm with Origin %q: %v", origin, err)
		}
		var ae *apiv1.Error
		if !errors.As(err, &ae) || ae.Details["reason"] != "confirm_on_new_public_url" {
			t.Fatalf("reason: %+v", err)
		}
	}
	if _, err := f.svc.Revert(f.ctx, owner, p.ID, "typo"); err != nil {
		t.Fatal(err)
	}
	if f.svc.Effective().PublicURL != f.file.PublicURL {
		t.Fatalf("after revert %+v", f.svc.Effective())
	}
	// From a browser on the new URL it is kept.
	next.PublicURL = "https://console.example.com/"
	res, err = f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.Confirm(f.ctx, owner, res.Pending.ID, tcp(f.file.Listen), "https://CONSOLE.example.com")
	if err != nil || got.Effective.PublicURL != next.PublicURL {
		t.Fatalf("confirm on the new URL: %+v %v", got.Effective, err)
	}
	// Clearing public_url needs no proof (the running origin stays).
	next.PublicURL = ""
	res, err = f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Confirm(f.ctx, owner, res.Pending.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
}

// TestListenTrialReverts: without a confirmation the new listener closes
// by itself, the old one keeps serving and nothing is stored.
func TestListenTrialReverts(t *testing.T) {
	f := newFixture(t, Options{TrialDuration: func(int) time.Duration { return 300 * time.Millisecond }})
	next := f.file
	next.Listen = freeAddr(t)
	res, err := f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false)
	if err != nil || res.Pending == nil {
		t.Fatal(res, err)
	}
	waitFor(t, "automatic revert", func() bool {
		v, _ := f.svc.Get(f.ctx)
		return v.Pending == nil && v.LastOutcome != nil && v.LastOutcome.Outcome == apiv1.ListenTrialReverted
	})
	v, _ := f.svc.Get(f.ctx)
	if v.Current.Listen != f.file.Listen || !slices.Equal(v.Bound.API, []string{f.file.Listen}) || v.History[0].Outcome != apiv1.ListenTrialReverted {
		t.Fatalf("after revert %+v", v)
	}
	if reachable(next.Listen) || !reachable(f.file.Listen) {
		t.Fatal("new listener must close, old must serve")
	}
	if _, err := f.svc.Confirm(f.ctx, owner, res.Pending.ID, tcp(next.Listen), ""); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("confirm after revert: %v", err)
	}
	// A manual revert works the same way.
	res, err = f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := f.svc.Revert(f.ctx, owner, res.Pending.ID, "test"); err != nil || v.Pending != nil || reachable(next.Listen) {
		t.Fatalf("manual revert %+v %v", v, err)
	}
}

// TestListenRestartDuringTrial: a trial is never stored, so a restart
// keeps the old values.
func TestListenRestartDuringTrial(t *testing.T) {
	f := newFixture(t, Options{})
	next := f.file
	next.Listen = freeAddr(t)
	if _, err := f.svc.Apply(f.ctx, owner, change(next), f.file.Listen, false); err != nil {
		t.Fatal(err)
	}
	again := New(auth.Static(f.st), Options{File: f.file, Dir: f.dir, API: f.api})
	if err := again.Load(f.ctx); err != nil || again.Effective().Listen != f.file.Listen {
		t.Fatalf("after restart %+v %v", again.Effective(), err)
	}
}

// TestListenOverride: the break-glass file wins over stored values and
// blocks changes to the fields it sets; a malformed file is ignored.
func TestListenOverride(t *testing.T) {
	f := newFixture(t, Options{})
	ov := freeAddr(t)
	if err := os.WriteFile(filepath.Join(f.dir, OverrideFile), []byte(`{"listen":"`+ov+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if e := f.svc.Effective(); e.Listen != ov || e.NodeListen != f.file.NodeListen {
		t.Fatalf("effective %+v", e)
	}
	v, _ := f.svc.Get(f.ctx)
	if !slices.Equal(v.Overridden, []string{apiv1.ListenFieldListen}) || v.Override == nil || v.Current.Listen != f.file.Listen {
		t.Fatalf("view %+v", v)
	}
	next := v.Effective
	next.Listen = freeAddr(t)
	val := f.svc.Validate(f.ctx, change(next))
	if val.OK {
		t.Fatalf("change of an overridden field validated: %+v", val)
	}
	if _, err := f.svc.Apply(f.ctx, owner, change(next), "", false); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("apply overridden: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, OverrideFile), []byte(`{"listen":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if e := f.svc.Effective(); e.Listen != f.file.Listen {
		t.Fatalf("malformed override applied: %+v", e)
	}
}

// TestListenValidation: bind conflicts and port clashes are refused
// before anything opens.
func TestListenValidation(t *testing.T) {
	f := newFixture(t, Options{})
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	next := f.file
	next.Listen = busy.Addr().String()
	if v := f.svc.Validate(f.ctx, change(next)); v.OK || !hasFailed(v, "bind") {
		t.Fatalf("busy port validated: %+v", v)
	}
	next = f.file
	next.Listen = "127.0.0.1:" + strconv.Itoa(apiv1.PortOf(f.file.NodeListen))
	if v := f.svc.Validate(f.ctx, change(next)); v.OK {
		t.Fatalf("API on the node port validated: %+v", v)
	}
	next = f.file
	next.NodeListen = ""
	if v := f.svc.Validate(f.ctx, change(next)); v.OK {
		t.Fatalf("node listener removal validated: %+v", v)
	}
	if v := f.svc.Validate(f.ctx, change(f.file)); v.OK {
		t.Fatalf("no-op change validated: %+v", v)
	}
}

func hasFailed(v apiv1.ListenValidation, name string) bool {
	for _, c := range v.Checks {
		if c.Name == name && !c.OK {
			return true
		}
	}
	return false
}

// TestNodeURLPush: a node listener change tells nodes the new port first
// (new, then old), waits for every online node to reconnect on it, and
// after confirmation tells only the new one.
func TestNodeURLPush(t *testing.T) {
	changed := 0
	woke := make(chan struct{}, 1)
	f := newFixture(t, Options{Online: func() []string { return []string{"node_a", "node_b"} }, Changed: func() { changed++ },
		Wake: func(context.Context) { woke <- struct{}{} }})
	if ep := f.svc.Endpoint(); ep != nil {
		t.Fatalf("endpoint before any change: %+v", ep)
	}
	next := f.file
	next.NodeListen = freeAddr(t)
	oldPort, newPort := apiv1.PortOf(f.file.NodeListen), apiv1.PortOf(next.NodeListen)
	v := f.svc.Validate(f.ctx, change(next))
	if !v.OK || !v.Reauth {
		t.Fatalf("validation %+v", v)
	}
	res, err := f.svc.Apply(f.ctx, owner, change(next), "", false)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-woke:
	case <-time.After(5 * time.Second):
		t.Fatal("nodes were not woken")
	}
	if ep := f.svc.Endpoint(); ep == nil || !slices.Equal(ep.Ports, []int{newPort, oldPort}) || changed == 0 {
		t.Fatalf("endpoint during the trial %+v", ep)
	}
	p := res.Pending
	if p.NodesOnline != 2 || p.Ready {
		t.Fatalf("trial %+v", p)
	}
	if _, err := f.svc.Confirm(f.ctx, owner, p.ID, nil, ""); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("confirm before nodes reconnected: %v", err)
	}
	hb := func(id, local string) {
		ctx := context.WithValue(f.ctx, http.LocalAddrContextKey, tcp(local))
		f.svc.Observed(ctx, apiv1.NodeIdentity{ID: id}, apiv1.Heartbeat{}, "127.0.0.1:40000")
	}
	hb("node_a", next.NodeListen)
	hb("node_b", f.file.NodeListen) // still on the old listener
	if v, _ := f.svc.Get(f.ctx); v.Pending.NodesReconnected != 1 || v.Pending.Ready {
		t.Fatalf("after one node %+v", v.Pending)
	}
	hb("node_b", next.NodeListen)
	got, err := f.svc.Confirm(f.ctx, owner, p.ID, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if ep := got.NodeEndpoint; ep == nil || !slices.Equal(ep.Ports, []int{newPort}) || !slices.Equal(f.nodes.Addrs(), []string{next.NodeListen}) {
		t.Fatalf("after confirm endpoint %+v nodes %v", got.NodeEndpoint, f.nodes.Addrs())
	}
	// Explicit node URLs take precedence over ports.
	next2 := got.Effective
	next2.NodeURL = "https://ctl.example.com:" + strconv.Itoa(newPort)
	res, err = f.svc.Apply(f.ctx, owner, change(next2), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if ep := f.svc.Endpoint(); !slices.Equal(ep.URLs, []string{next2.NodeURL}) || !slices.Equal(ep.Ports, []int{newPort}) {
		t.Fatalf("endpoint with node_url %+v", ep)
	}
}

// TestNodeRevertPushesOld: after a reverted node listener trial nodes are
// told the old port only, so they drop the closed new one (review fix).
func TestNodeRevertPushesOld(t *testing.T) {
	f := newFixture(t, Options{Online: func() []string { return nil }})
	next := f.file
	next.NodeListen = freeAddr(t)
	res, err := f.svc.Apply(f.ctx, owner, change(next), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Revert(f.ctx, owner, res.Pending.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if ep := f.svc.Endpoint(); ep == nil || !slices.Equal(ep.Ports, []int{apiv1.PortOf(f.file.NodeListen)}) {
		t.Fatalf("endpoint after revert %+v", ep)
	}
}

// TestReset: `eridian settings reset` restores the file's values.
func TestReset(t *testing.T) {
	f := newFixture(t, Options{})
	next := f.file
	next.Listen = freeAddr(t)
	res, err := f.svc.Apply(f.ctx, owner, change(next), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Confirm(f.ctx, owner, res.Pending.ID, tcp(next.Listen), ""); err != nil {
		t.Fatal(err)
	}
	before, err := Reset(f.ctx, f.st, f.file, "cli:test")
	if err != nil || before.Listen != next.Listen {
		t.Fatalf("reset: %+v %v", before, err)
	}
	again := New(auth.Static(f.st), Options{File: f.file, Dir: f.dir, API: f.api})
	if err := again.Load(f.ctx); err != nil || again.Effective() != f.file {
		t.Fatalf("after reset %+v %v", again.Effective(), err)
	}
	v, _ := again.Get(f.ctx)
	if v.History[0].Outcome != "reset" {
		t.Fatalf("history %+v", v.History)
	}
}

// TestNodeListenerProbe: a node reporting a listener trial is probed from
// the controller once per address.
func TestNodeListenerProbe(t *testing.T) {
	probed := make(chan string, 4)
	f := newFixture(t, Options{Probe: func(_ context.Context, addr string) error { probed <- addr; return nil }})
	hb := apiv1.Heartbeat{ListenTrials: []apiv1.NodeListenTrialReport{{Key: apiv1.NodeKeyListenEdge, From: ":8080", To: "0.0.0.0:8081", State: apiv1.NodeListenTrial}}}
	f.svc.Observed(f.ctx, apiv1.NodeIdentity{ID: "node_a"}, hb, "192.0.2.7:51000")
	f.svc.Observed(f.ctx, apiv1.NodeIdentity{ID: "node_a"}, hb, "192.0.2.7:51000")
	select {
	case a := <-probed:
		if a != "192.0.2.7:8081" {
			t.Fatalf("probed %s", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no probe")
	}
	waitFor(t, "probe result", func() bool {
		v, _ := f.svc.Get(f.ctx)
		return len(v.NodeTrials) == 1 && v.NodeTrials[0].Probe != "" && v.NodeTrials[0].Probe != "probing"
	})
	select {
	case a := <-probed:
		t.Fatalf("probed twice: %s", a)
	case <-time.After(200 * time.Millisecond):
	}
}
