// Package httpapi holds shared HTTP plumbing for every role: JSON and typed
// error responses, health endpoints and a context-driven server runner with
// graceful drain.
package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
)

// WriteJSON writes v as a JSON response with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes err as a typed v1 error envelope. Errors that are not
// *apiv1.Error are reported as internal without leaking their text.
func WriteError(w http.ResponseWriter, err error) {
	env := apiv1.Envelope(err)
	WriteJSON(w, env.Error.Code.HTTPStatus(), env)
}

// Health tracks a listener's readiness for /healthz.
type Health struct {
	Role   apiv1.Role
	status atomic.Value // string
}

// NewHealth returns a Health in the starting state.
func NewHealth(role apiv1.Role) *Health {
	h := &Health{Role: role}
	h.status.Store(apiv1.HealthStarting)
	return h
}

// Set updates the reported status.
func (h *Health) Set(status string) { h.status.Store(status) }

// ServeHTTP answers 200 when ok, 503 otherwise, so load balancers stop
// sending traffic as soon as shutdown begins.
func (h *Health) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "method not allowed"))
		return
	}
	s := h.status.Load().(string)
	code := http.StatusOK
	if s != apiv1.HealthOK {
		code = http.StatusServiceUnavailable
	}
	WriteJSON(w, code, apiv1.Health{Schema: apiv1.SchemaHealth, Status: s, Role: h.Role, Version: buildinfo.Version()})
}

// Server runs an http.Server bound to Addr until its context ends.
type Server struct {
	Label   string // service name, e.g. "edge.http"
	Addr    string
	Handler http.Handler
	Health  *Health
	Logger  *slog.Logger
	// Drain bounds how long in-flight requests may finish after shutdown
	// starts. The lifecycle deadline still applies on top.
	Drain time.Duration
	// TLSConfig, when set, serves TLS on the listener (e.g. the controller's
	// mutual-TLS node listener).
	TLSConfig *tls.Config
	// AllowPlain, with TLSConfig, also accepts plain HTTP on the same port:
	// a connection whose first byte is not a TLS handshake is served
	// without TLS (handlers see r.TLS == nil and must refuse anything but
	// health). The agent peer listener uses it so /healthz works before the
	// node has a certificate.
	AllowPlain bool
	// OnShutdown, when set, runs as soon as shutdown begins, before
	// in-flight requests are drained: long-poll handlers use it to answer
	// at once instead of holding shutdown up.
	OnShutdown func()
	// OnListen, when set, is called once the address is bound (card ST5:
	// listener trials wait for it); OnAccept on every accepted connection
	// (a client reached this listener).
	OnListen func(net.Addr)
	OnAccept func()
	// OnClose, when set, is called once when the listening socket is closed:
	// new connections are refused, in-flight requests may still drain.
	OnClose func()
	bound   atomic.Value // net.Addr
}

// Name implements lifecycle.Service.
func (s *Server) Name() string { return s.Label }

// BoundAddr returns the address actually bound (useful with port 0), or nil
// before the listener is open.
func (s *Server) BoundAddr() net.Addr {
	a, _ := s.bound.Load().(net.Addr)
	return a
}

// Run listens, serves until ctx is cancelled, then marks health as stopping
// and drains in-flight requests.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.Addr)
	if err != nil {
		return err
	}
	s.bound.Store(ln.Addr())
	if s.OnClose != nil {
		ln = &closeHook{Listener: ln, fn: s.OnClose}
	}
	if s.OnAccept != nil {
		ln = acceptHook{ln, s.OnAccept}
	}
	if s.OnListen != nil {
		s.OnListen(ln.Addr())
	}
	switch {
	case s.TLSConfig != nil && s.AllowPlain:
		ln = newSniffListener(ln, s.TLSConfig)
	case s.TLSConfig != nil:
		ln = tls.NewListener(ln, s.TLSConfig)
	}
	srv := &http.Server{
		Handler:           s.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	if s.OnShutdown != nil {
		srv.RegisterOnShutdown(s.OnShutdown)
	}
	if s.Logger != nil {
		srv.ErrorLog = slog.NewLogLogger(s.Logger.Handler(), slog.LevelWarn)
		s.Logger.Info("listening", "listener", s.Label, "addr", ln.Addr().String())
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	if s.Health != nil {
		s.Health.Set(apiv1.HealthOK)
	}

	select {
	case err := <-errc:
		return err // listener failed before shutdown
	case <-ctx.Done():
	}
	if s.Health != nil {
		s.Health.Set(apiv1.HealthStopping)
	}
	drain := s.Drain
	if drain <= 0 {
		drain = 10 * time.Second
	}
	sctx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	err = srv.Shutdown(sctx)
	if errors.Is(err, context.DeadlineExceeded) {
		_ = srv.Close()
	}
	if serr := <-errc; serr != nil && !errors.Is(serr, http.ErrServerClosed) && err == nil {
		err = serr
	}
	return err
}

// closeHook calls fn once the listener is closed.
type closeHook struct {
	net.Listener
	fn   func()
	once sync.Once
	err  error
}

func (l *closeHook) Close() error {
	l.once.Do(func() {
		l.err = l.Listener.Close()
		l.fn()
	})
	return l.err
}

// acceptHook calls fn for every accepted connection.
type acceptHook struct {
	net.Listener
	fn func()
}

func (l acceptHook) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.fn()
	}
	return c, err
}
