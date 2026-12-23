// Package listenslot runs one logical listener on one or more addresses
// at once (card ST5). A listen address change opens the new address next
// to the old one (Add), watches for a client on it (Seen) and then closes
// whichever address lost (Remove), so a change never leaves the process
// without a listener: if the new address cannot be bound, Add fails and
// the old one keeps serving.
package listenslot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

// HTTP returns a Slot serving copies of tmpl, one per address. tmpl is
// read at every Add, so handler or TLS changes made to it before the
// slot runs apply. tmpl's Health and OnShutdown follow the whole slot:
// closing one address of several neither reports stopping nor runs
// OnShutdown.
func HTTP(tmpl *httpapi.Server) *Slot {
	s := &Slot{Label: tmpl.Label, Log: tmpl.Logger}
	s.New = func(addr string, bound func(net.Addr), seen, closed func()) func(ctx context.Context) error {
		srv := &httpapi.Server{Label: tmpl.Label, Addr: addr, Handler: tmpl.Handler, Logger: tmpl.Logger,
			Drain: tmpl.Drain, TLSConfig: tmpl.TLSConfig, AllowPlain: tmpl.AllowPlain, OnAccept: seen, OnClose: closed,
			OnListen: func(a net.Addr) {
				if tmpl.Health != nil {
					tmpl.Health.Set(apiv1.HealthOK)
				}
				bound(a)
			}}
		if tmpl.OnShutdown != nil {
			srv.OnShutdown = func() {
				if s.stopping() {
					tmpl.OnShutdown()
				}
			}
		}
		return func(ctx context.Context) error {
			if tmpl.Health != nil {
				stop := context.AfterFunc(ctx, func() {
					if s.stopping() {
						tmpl.Health.Set(apiv1.HealthStopping)
					}
				})
				defer stop()
			}
			return srv.Run(ctx)
		}
	}
	return s
}

// stopping reports whether the whole slot is shutting down.
func (s *Slot) stopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.base != nil && s.base.Err() != nil
}

// Service runs a Slot as a lifecycle service.
type Service struct {
	Slot *Slot
	// Template is the server HTTP copies (nil for other factories).
	Template *httpapi.Server
	// Key names the listener (apiv1.NodeKeyListen*; "" for controller
	// listeners); File is the configuration file's address.
	Key, File string
	// UDP: the slot binds UDP (HTTP/3).
	UDP bool
	// Addr returns the address to bind at start (nil: File).
	Addr func() string
	// Before runs before the first bind (e.g. loading certificates).
	Before func(ctx context.Context) error
	// OnMove runs after the address moved (role-specific follow-ups).
	OnMove func(addr string)
}

// NewHTTP wraps tmpl in a Service for key with file address file.
func NewHTTP(tmpl *httpapi.Server, key string) *Service {
	return &Service{Slot: HTTP(tmpl), Template: tmpl, Key: key, File: tmpl.Addr}
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return s.Slot.Label }

// Run implements lifecycle.Service.
func (s *Service) Run(ctx context.Context) error {
	if s.Before != nil {
		if err := s.Before(ctx); err != nil {
			return err
		}
	}
	addr := s.File
	if s.Addr != nil {
		addr = s.Addr()
	}
	return s.Slot.Run(ctx, addr)
}

// Factory returns a runner serving on addr until its context ends. The
// runner must call bound once the address is bound and seen whenever a
// client connected (or sent a request); it returns the bind error at
// once when the address cannot be bound. It should call closed as soon as
// it stopped accepting new clients, before draining: Remove waits for it.
type Factory func(addr string, bound func(net.Addr), seen, closed func()) func(ctx context.Context) error

// removeWait bounds how long Remove waits for the address to close.
const removeWait = 2 * time.Second

// Slot is one logical listener.
type Slot struct {
	Label string
	New   Factory
	Log   *slog.Logger
	// BindTimeout bounds how long Add waits for the bind (default 10s).
	BindTimeout time.Duration
	// Idle lets Run start without an address (""): the slot binds
	// nothing until Add (card PD3 gap 2: a lookup's peer listener enabled
	// from the console).
	Idle bool

	mu      sync.Mutex
	base    context.Context
	insts   map[string]*inst
	primary string
	fatal   chan error
	started chan struct{}
}

type inst struct {
	addr   string
	bound  net.Addr
	seen   time.Time
	cancel context.CancelFunc
	closed chan struct{} // no longer accepting (may still drain)
	done   chan struct{}
}

func (s *Slot) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Log
}

func (s *Slot) initLocked() {
	if s.insts == nil {
		s.insts = map[string]*inst{}
		s.fatal = make(chan error, 1)
		s.started = make(chan struct{})
	}
}

// Started is closed once Run bound its first address.
func (s *Slot) Started() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	return s.started
}

// Run binds addr (the primary address) and serves until ctx ends or the
// primary address fails; then every address is closed. An Idle slot
// with no address binds nothing until Add.
func (s *Slot) Run(ctx context.Context, addr string) error {
	s.mu.Lock()
	s.initLocked()
	s.base = ctx
	s.primary = addr
	s.mu.Unlock()
	if addr != "" || !s.Idle {
		if _, err := s.Add(addr); err != nil {
			return err
		}
	}
	s.mu.Lock()
	close(s.started)
	s.mu.Unlock()
	var err error
	select {
	case <-ctx.Done():
	case err = <-s.fatal:
	}
	s.mu.Lock()
	all := make([]*inst, 0, len(s.insts))
	for _, in := range s.insts {
		all = append(all, in)
		in.cancel()
	}
	s.mu.Unlock()
	for _, in := range all {
		<-in.done
	}
	return err
}

// Add binds addr next to the addresses already open and returns the bound
// address. It fails when the slot is not running or the bind fails.
func (s *Slot) Add(addr string) (net.Addr, error) {
	s.mu.Lock()
	s.initLocked()
	if s.base == nil {
		s.mu.Unlock()
		return nil, errors.New("listener is not running")
	}
	if in, ok := s.insts[addr]; ok {
		s.mu.Unlock()
		return in.bound, nil
	}
	ctx, cancel := context.WithCancel(s.base)
	in := &inst{addr: addr, cancel: cancel, closed: make(chan struct{}), done: make(chan struct{})}
	s.insts[addr] = in
	s.mu.Unlock()
	boundc := make(chan net.Addr, 1)
	errc := make(chan error, 1)
	run := s.New(addr, func(a net.Addr) {
		s.mu.Lock()
		in.bound = a
		s.mu.Unlock()
		select {
		case boundc <- a:
		default:
		}
	}, func() {
		s.mu.Lock()
		in.seen = time.Now()
		s.mu.Unlock()
	}, sync.OnceFunc(func() { close(in.closed) }))
	go func() {
		defer close(in.done)
		err := run(ctx)
		errc <- err
		s.mu.Lock()
		if s.insts[addr] == in {
			delete(s.insts, addr)
		}
		primary, wasBound := s.primary == addr, in.bound != nil
		s.mu.Unlock()
		if ctx.Err() == nil && wasBound {
			if err == nil {
				err = fmt.Errorf("%s on %s stopped", s.Label, addr)
			}
			if primary {
				select {
				case s.fatal <- err:
				default:
				}
			} else {
				s.log().Warn("listener stopped", "listener", s.Label, "addr", addr, "err", err)
			}
		}
	}()
	wait := s.BindTimeout
	if wait <= 0 {
		wait = 10 * time.Second
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case a := <-boundc:
		s.mu.Lock()
		in.bound = a
		s.mu.Unlock()
		return a, nil
	case err := <-errc:
		if err == nil {
			err = fmt.Errorf("%s on %s stopped before it was bound", s.Label, addr)
		}
		return nil, err
	case <-t.C:
		cancel()
		<-in.done
		return nil, fmt.Errorf("%s on %s: not bound within %s", s.Label, addr, wait)
	}
}

// Remove closes addr (no-op when not open). It returns once the address
// stopped accepting; in-flight requests drain in the background, so a
// handler may remove the listener that serves it.
func (s *Slot) Remove(addr string) {
	s.mu.Lock()
	in, ok := s.insts[addr]
	if ok {
		delete(s.insts, addr)
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	in.cancel()
	t := time.NewTimer(removeWait)
	defer t.Stop()
	select {
	case <-in.closed:
	case <-in.done:
	case <-t.C:
		s.log().Warn("removed listener is still closing", "listener", s.Label, "addr", addr, "waited", removeWait.String())
	}
}

// SetPrimary marks addr as the address whose failure stops Run.
func (s *Slot) SetPrimary(addr string) {
	s.mu.Lock()
	s.primary = addr
	s.mu.Unlock()
}

// Primary is the primary address.
func (s *Slot) Primary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.primary
}

// Addrs lists the open addresses, sorted.
func (s *Slot) Addrs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.insts))
	for a, in := range s.insts {
		if in.bound != nil {
			out = append(out, a)
		}
	}
	slices.Sort(out)
	return out
}

// Bound returns the bound address of addr (nil when not open).
func (s *Slot) Bound(addr string) net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in, ok := s.insts[addr]; ok {
		return in.bound
	}
	return nil
}

// Seen returns when a client last reached addr (zero: never).
func (s *Slot) Seen(addr string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in, ok := s.insts[addr]; ok {
		return in.seen
	}
	return time.Time{}
}

// CheckBind reports whether addr could be bound now (TCP, or UDP with
// udp). An address the slot already holds counts as bindable.
func (s *Slot) CheckBind(addr string, udp bool) error {
	if s != nil && s.Bound(addr) != nil {
		return nil
	}
	return CheckBind(addr, udp)
}

// CheckBind binds addr and closes it at once.
func CheckBind(addr string, udp bool) error {
	if udp {
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		return pc.Close()
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return ln.Close()
}
