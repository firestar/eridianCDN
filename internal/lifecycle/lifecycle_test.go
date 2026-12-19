package lifecycle

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu    sync.Mutex
	order []string
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	r.order = append(r.order, s)
	r.mu.Unlock()
}

func (r *recorder) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

// waiter blocks until cancelled, then takes stopDelay to stop.
func waiter(rec *recorder, name string, stopDelay time.Duration, stopErr error) Service {
	return Func{N: name, F: func(ctx context.Context) error {
		rec.add("start " + name)
		<-ctx.Done()
		time.Sleep(stopDelay)
		rec.add("stop " + name)
		return stopErr
	}}
}

func TestGracefulReverseOrder(t *testing.T) {
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	g := &Group{ShutdownTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() {
		done <- g.Run(ctx, waiter(rec, "a", 0, nil), waiter(rec, "b", 20*time.Millisecond, nil), waiter(rec, "c", 0, nil))
	}()
	waitFor(t, func() bool { return len(rec.get()) == 3 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("clean shutdown returned %v", err)
	}
	got := rec.get()[3:]
	want := []string{"stop c", "stop b", "stop a"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stop order %v, want %v", got, want)
		}
	}
}

func TestFailureStopsOthers(t *testing.T) {
	rec := &recorder{}
	boom := errors.New("bind: address in use")
	g := &Group{ShutdownTimeout: 5 * time.Second}
	err := g.Run(context.Background(),
		waiter(rec, "a", 0, nil),
		Func{N: "bad", F: func(context.Context) error { return boom }},
		waiter(rec, "c", 0, nil),
	)
	var se *ServiceError
	if !errors.As(err, &se) || se.Service != "bad" || !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	if got := rec.get(); len(got) != 4 {
		t.Fatalf("other services not stopped: %v", got)
	}
}

func TestEarlyExitIsError(t *testing.T) {
	g := &Group{ShutdownTimeout: time.Second}
	err := g.Run(context.Background(), Func{N: "quitter", F: func(context.Context) error { return nil }})
	if !errors.Is(err, ErrExitedEarly) {
		t.Fatalf("got %v", err)
	}
}

func TestPanicIsReported(t *testing.T) {
	g := &Group{ShutdownTimeout: time.Second}
	err := g.Run(context.Background(), Func{N: "p", F: func(context.Context) error { panic("kaboom") }})
	var se *ServiceError
	if !errors.As(err, &se) || se.Service != "p" {
		t.Fatalf("got %v", err)
	}
}

func TestStopErrorReported(t *testing.T) {
	rec := &recorder{}
	flush := errors.New("flush failed")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := (&Group{ShutdownTimeout: time.Second}).Run(ctx, waiter(rec, "a", 0, flush))
	if !errors.Is(err, flush) {
		t.Fatalf("got %v", err)
	}
}

func TestShutdownTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	stuck := Func{N: "stuck", F: func(ctx context.Context) error { <-release; return nil }}
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := (&Group{ShutdownTimeout: 100 * time.Millisecond}).Run(ctx, stuck, waiter(rec, "ok", 0, nil))
	var te *ShutdownTimeoutError
	if !errors.As(err, &te) || len(te.Pending) != 1 || te.Pending[0] != "stuck" {
		t.Fatalf("got %v", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("timeout not enforced: %s", el)
	}
}

func TestNoServices(t *testing.T) {
	if err := (&Group{}).Run(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
