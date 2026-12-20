// Package lifecycle runs a process's role services and stops them gracefully.
//
// Services start in the order given and stop in reverse order: each one's
// context is cancelled only after every later service has returned, so a
// dependent (for example edge) drains before what it depends on (agent).
// The whole stop sequence shares one deadline.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Service is a long-running component of a role.
type Service interface {
	Name() string
	// Run blocks until ctx is cancelled or the service fails. After
	// cancellation it must release its resources and return nil (or the
	// error that occurred while stopping) promptly.
	Run(ctx context.Context) error
}

// Func adapts a function to Service.
type Func struct {
	N string
	F func(ctx context.Context) error
}

func (f Func) Name() string                  { return f.N }
func (f Func) Run(ctx context.Context) error { return f.F(ctx) }

// ErrExitedEarly is wrapped by ServiceError when a service returns nil before
// it was asked to stop.
var ErrExitedEarly = errors.New("exited before shutdown was requested")

// ServiceError reports a service failure.
type ServiceError struct {
	Service string
	Err     error
}

func (e *ServiceError) Error() string { return e.Service + ": " + e.Err.Error() }
func (e *ServiceError) Unwrap() error { return e.Err }

// ShutdownTimeoutError lists services that did not stop before the deadline.
type ShutdownTimeoutError struct {
	Timeout time.Duration
	Pending []string
}

func (e *ShutdownTimeoutError) Error() string {
	return fmt.Sprintf("shutdown timed out after %s; still running: %s", e.Timeout, strings.Join(e.Pending, ", "))
}

// Group runs services under one lifecycle.
type Group struct {
	Logger          *slog.Logger
	ShutdownTimeout time.Duration
	// Timeout, when set and positive, replaces ShutdownTimeout at shutdown
	// (card ST3: delivered node settings change it without a restart).
	Timeout func() time.Duration
}

type running struct {
	svc    Service
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// Run starts services and blocks until ctx is cancelled (normal shutdown) or
// any service returns (failure). It then stops the remaining services in
// reverse start order. It returns nil on a clean shutdown, the joined service
// errors otherwise, plus a *ShutdownTimeoutError if services did not stop in
// time.
func (g *Group) Run(ctx context.Context, services ...Service) error {
	log := g.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if len(services) == 0 {
		return errors.New("lifecycle: no services")
	}

	exited := make(chan *running, len(services))
	rs := make([]*running, len(services))
	for i, s := range services {
		sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		r := &running{svc: s, cancel: cancel, done: make(chan struct{})}
		rs[i] = r
		log.Info("starting", "service", s.Name())
		go func() {
			defer close(r.done)
			defer func() {
				if p := recover(); p != nil {
					r.err = fmt.Errorf("panic: %v", p)
				}
				exited <- r
			}()
			r.err = s.Run(sctx)
		}()
	}

	var errs []error
	select {
	case <-ctx.Done():
		log.Info("shutdown requested", "cause", context.Cause(ctx))
	case r := <-exited:
		err := r.err
		if err == nil {
			err = ErrExitedEarly
		}
		log.Error("service failed; shutting down", "service", r.svc.Name(), "err", err)
		errs = append(errs, &ServiceError{Service: r.svc.Name(), Err: err})
	}
	timeout := g.ShutdownTimeout
	if g.Timeout != nil {
		if t := g.Timeout(); t > 0 {
			timeout = t // node setting shutdown_timeout_seconds (card ST3)
		}
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	start := time.Now()

	timedOut := false
	for i := len(rs) - 1; i >= 0 && !timedOut; i-- {
		r := rs[i]
		r.cancel()
		select {
		case <-r.done:
			log.Info("stopped", "service", r.svc.Name())
		case <-deadline.C:
			timedOut = true
		}
	}
	var pending []string
	if timedOut {
		for i := len(rs) - 1; i >= 0; i-- {
			rs[i].cancel()
			select {
			case <-rs[i].done:
			default:
				pending = append(pending, rs[i].svc.Name())
			}
		}
	}
	errs = append(errs, collect(rs, errs)...)
	if len(pending) > 0 {
		log.Error("shutdown timed out", "pending", pending)
		return errors.Join(append(errs, &ShutdownTimeoutError{Timeout: timeout, Pending: pending})...)
	}
	log.Info("shutdown complete", "elapsed", time.Since(start).Round(time.Millisecond))
	return errors.Join(errs...)
}

// collect returns stop-time errors from finished services, skipping ones
// already reported.
func collect(rs []*running, reported []error) []error {
	var out []error
	for _, r := range rs {
		select {
		case <-r.done:
		default:
			continue
		}
		if r.err == nil || errors.Is(r.err, context.Canceled) {
			continue
		}
		dup := false
		for _, e := range reported {
			var se *ServiceError
			if errors.As(e, &se) && se.Service == r.svc.Name() {
				dup = true
			}
		}
		if !dup {
			out = append(out, &ServiceError{Service: r.svc.Name(), Err: r.err})
		}
	}
	return out
}
