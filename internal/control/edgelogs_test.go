package control

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// fakeLogs stands for an edge's logs.
type fakeLogs struct {
	mu     sync.Mutex
	seen   []apiv1.EdgeLogOp
	closed chan struct{}
}

func (l *fakeLogs) note(op apiv1.EdgeLogOp) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, op)
}

func (l *fakeLogs) EdgeLogList(op apiv1.EdgeLogOp) apiv1.AccessLogState {
	l.note(op)
	return apiv1.AccessLogState{Files: []apiv1.AccessLogFile{{Name: apiv1.AccessLogCurrent, Size: 7, Current: true}}, Total: 1, TotalBytes: 7, Dropped: 3}
}

func (l *fakeLogs) EdgeLogOpen(_ context.Context, op apiv1.EdgeLogOp) (io.ReadCloser, int64, error) {
	l.note(op)
	switch {
	case op.Kind == apiv1.EdgeLogTail:
		return notifyClose{strings.NewReader(""), l.closed}, 0, nil
	case op.File == "20260101T000000Z.jsonl": // breaks off
		return notifyClose{&genReader{n: 1 << 20, failAt: 1000}, l.closed}, 1 << 20, nil
	case op.File == "20260102T000000Z.jsonl": // larger than any log
		return notifyClose{&genReader{n: 1 << 30}, l.closed}, 1 << 30, nil
	case op.File != apiv1.AccessLogCurrent:
		return nil, 0, apiv1.NewError(apiv1.CodeNotFound, "no such\nfile")
	}
	return notifyClose{&genReader{n: 40 << 20}, l.closed}, 40 << 20, nil
}

func logAgent(t *testing.T, f *fixture, name string, logs EdgeLogHandler, features ...apiv1.EdgeFeature) (apiv1.NodeIdentity, func()) {
	t.Helper()
	c, n := f.node(name)
	a := f.agent(c, name)
	a.EdgeLogs = logs
	a.EdgeReport = func() *apiv1.EdgeReport { return &apiv1.EdgeReport{Features: features} }
	a.Logger = slog.New(slog.NewTextHandler(tlog{t}, nil))
	stop := run(t, a)
	waitFor(t, name+" online", func() bool { _, known := f.svc.EdgeReport(n.ID); return known })
	return n, stop
}

// TestEdgeLogOps: lists come back, files stream, refusals keep their code,
// broken and canceled transfers fail, and operations run once.
func TestEdgeLogOps(t *testing.T) {
	f := newFixture(t)
	logs := &fakeLogs{closed: make(chan struct{}, 16)}
	n, _ := logAgent(t, f, "edge-a", logs, apiv1.FeatureAccessLog)
	svc, cus := apiv1.NewID(apiv1.PrefixService), apiv1.NewID(apiv1.PrefixCustomer)
	start := time.Now()
	st, err := f.svc.EdgeLogList(f.ctx, n.ID, apiv1.EdgeLogOp{ServiceID: svc, CustomerID: cus, Limit: 5})
	if err != nil || st.Total != 1 || st.Files[0].Size != 7 || st.Dropped != 3 {
		t.Fatalf("list %+v %v", st, err)
	}
	if d := time.Since(start); d > 5*time.Second { // the poll waits 20 s: the operation has to wake it
		t.Errorf("list took %s", d)
	}
	if op := logs.seen[0]; op.Kind != apiv1.EdgeLogList || op.CustomerID != cus || op.Limit != 5 {
		t.Errorf("edge got %+v", op)
	}
	read := func(ctx context.Context, file string) (io.ReadCloser, int64, error) {
		return f.svc.EdgeLogRead(ctx, n.ID, apiv1.EdgeLogOp{Kind: apiv1.EdgeLogRead, ServiceID: svc, File: file})
	}
	r, size, err := read(f.ctx, apiv1.AccessLogCurrent)
	if err != nil || size != 40<<20 {
		t.Fatal(size, err)
	}
	if got, err := io.Copy(io.Discard, r); err != nil || got != size {
		t.Fatalf("%d of %d bytes, %v", got, size, err)
	}
	r.Close()
	<-logs.closed
	// Empty tail.
	r, size, err = f.svc.EdgeLogRead(f.ctx, n.ID, apiv1.EdgeLogOp{Kind: apiv1.EdgeLogTail, ServiceID: svc, Lines: 10})
	if err != nil || size != 0 {
		t.Fatal(size, err)
	}
	if b, err := io.ReadAll(r); err != nil || len(b) != 0 {
		t.Fatalf("%q %v", b, err)
	}
	r.Close()
	<-logs.closed

	_, _, err = read(f.ctx, "20260109T000000Z.jsonl")
	wantCode(t, err, apiv1.CodeNotFound)
	_, _, err = read(f.ctx, "../x")
	wantCode(t, err, apiv1.CodeInvalidArgument)
	if _, _, err = read(f.ctx, "20260102T000000Z.jsonl"); err == nil {
		t.Error("a file over the limit was taken")
	}
	<-logs.closed
	if r, _, err = read(f.ctx, "20260101T000000Z.jsonl"); err == nil {
		_, err = io.ReadAll(r)
		r.Close()
	}
	wantCode(t, err, apiv1.CodeUnavailable)
	<-logs.closed

	ctx, cancel := context.WithCancel(f.ctx)
	if r, _, err = read(ctx, apiv1.AccessLogCurrent); err != nil {
		t.Fatal(err)
	}
	io.ReadFull(r, make([]byte, 100))
	cancel()
	if _, err := io.Copy(io.Discard, r); err == nil {
		t.Error("a canceled download ended cleanly")
	}
	r.Close()
	select {
	case <-logs.closed:
	case <-time.After(20 * time.Second):
		t.Error("the edge kept sending after the caller left")
	}
	seen := map[string]bool{}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	for _, op := range logs.seen {
		if seen[op.ID] {
			t.Errorf("%s ran twice", op.ID)
		}
		seen[op.ID] = true
	}
	f.svc.lops.mu.Lock()
	defer f.svc.lops.mu.Unlock()
	if len(f.svc.lops.byID) != 0 {
		t.Error("operations left behind")
	}
}

// TestEdgeLogOpsWho: only edges with access logs get operations, offline
// ones are refused at once, and no edge answers for another one.
func TestEdgeLogOpsWho(t *testing.T) {
	f := newFixture(t)
	logs := &fakeLogs{closed: make(chan struct{}, 4)}
	old, _ := logAgent(t, f, "edge-old", logs, apiv1.FeatureGuardedPrefixes)
	off, stop := logAgent(t, f, "edge-off", logs, apiv1.FeatureAccessLog)
	op := apiv1.EdgeLogOp{ServiceID: apiv1.NewID(apiv1.PrefixService), Limit: 1}
	_, err := f.svc.EdgeLogList(f.ctx, old.ID, op)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	stop()
	f.clock.Advance(10 * time.Minute)
	waitFor(t, "edge-off offline", func() bool { return apiv1.CodeOf(f.svc.EdgeLogReady(off.ID)) == apiv1.CodeUnavailable })
	_, err = f.svc.EdgeLogList(f.ctx, off.ID, op)
	wantCode(t, err, apiv1.CodeUnavailable)
	_, err = f.svc.EdgeLogList(f.ctx, apiv1.NewID(apiv1.PrefixNode), op)
	wantCode(t, err, apiv1.CodeUnavailable)

	op.ID, op.Kind = apiv1.NewID(apiv1.PrefixEdgeLogOp), apiv1.EdgeLogList
	f.svc.lops.add(&logOp{op: op, node: off.ID, result: make(chan apiv1.EdgeLogOpResult, 1)})
	if len(f.svc.lops.pending(old.ID)) != 0 {
		t.Error("another edge sees the operation")
	}
	_, err = f.svc.lops.claim(old.ID, op.ID, false)
	wantCode(t, err, apiv1.CodeNotFound)
	_, err = f.svc.lops.claim(off.ID, op.ID, true) // bytes for a list
	wantCode(t, err, apiv1.CodeNotFound)
	if _, err = f.svc.lops.claim(off.ID, op.ID, false); err != nil {
		t.Error(err)
	}
	_, err = f.svc.lops.claim(off.ID, op.ID, false)
	wantCode(t, err, apiv1.CodeAlreadyExists)
}

func TestDropWatch(t *testing.T) {
	at := time.Unix(0, 0)
	w := &dropWatch{}
	step := func(after time.Duration, count, raise uint64, resolve bool) {
		t.Helper()
		at = at.Add(after)
		if r, x := w.next(count, at); r != raise || x != resolve {
			t.Errorf("count %d: raise %d resolve %v, want %d %v", count, r, x, raise, resolve)
		}
	}
	step(0, 0, 0, false)
	step(time.Second, 5, 5, false)
	step(time.Second, 9, 0, false) // too soon
	step(dropAlertEvery, 9, 4, false)
	step(time.Minute, 2, 0, false) // the agent restarted
	step(dropAlertEvery, 2, 2, false)
	step(dropAlertQuiet-7*time.Minute, 2, 0, false)
	step(7*time.Minute, 2, 0, true)
	step(time.Hour, 2, 0, false)
	step(time.Second, 0, 0, false) // restarted again, nothing dropped
	step(time.Second, 1, 1, false)
}

type fakeInbox struct {
	mu   sync.Mutex
	open map[string]apiv1.Alert
}

func (b *fakeInbox) RaiseAlert(_ context.Context, a apiv1.Alert) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.open[a.Key] = a
	return nil
}

func (b *fakeInbox) ResolveAlert(_ context.Context, key, _ string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.open, key)
	return nil
}

func TestDroppedLinesAlert(t *testing.T) {
	f := newFixture(t)
	c, n := f.node("edge-d")
	box := &fakeInbox{open: map[string]apiv1.Alert{}}
	f.svc.SetAlerts(box)
	a := f.agent(c, "edge-d")
	var mu sync.Mutex
	var dropped uint64
	a.EdgeReport = func() *apiv1.EdgeReport {
		mu.Lock()
		defer mu.Unlock()
		return &apiv1.EdgeReport{Features: []apiv1.EdgeFeature{apiv1.FeatureAccessLog}, LogDropped: dropped}
	}
	run(t, a)
	waitFor(t, "a report", func() bool { _, known := f.svc.EdgeReport(n.ID); return known })
	f.clock.Advance(2 * time.Minute)
	mu.Lock()
	dropped = 12
	mu.Unlock()
	a.Nudge()
	key := apiv1.AlertAccessLogDropped + ":" + n.ID
	has := func() bool { box.mu.Lock(); defer box.mu.Unlock(); _, ok := box.open[key]; return ok }
	waitFor(t, "the alert", has)
	box.mu.Lock()
	al := box.open[key]
	box.mu.Unlock()
	if !strings.Contains(al.Message, "12 access log lines") || !strings.Contains(al.Message, "edge-d") || al.Subject.ID != n.ID {
		t.Errorf("%+v", al)
	}
	f.clock.Advance(dropAlertQuiet + time.Minute)
	waitFor(t, "the alert resolved", func() bool { return !has() })
}
