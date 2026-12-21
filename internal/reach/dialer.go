package reach

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/control"
	"eridian/internal/enroll"
)

// Dialer defaults.
const (
	// MaxConns bounds the connections the controller keeps to one node;
	// Spares is how many unused ones it keeps ready (the agent's long poll
	// holds one, the enrollment client and edges' credential fetches take
	// others).
	MaxConns    = 6
	Spares      = 1
	dialTimeout = 10 * time.Second
	minBackoff  = time.Second
	maxBackoff  = 30 * time.Second
)

// Target is one address the controller keeps connections to: an enrolled
// node (NodeID) or a controller-dialed enrollment (EnrollID).
type Target struct {
	NodeID   string
	EnrollID string
	Address  string
	// HostKey pins the node key for an enrollment ("": first key seen).
	HostKey string
}

func (t Target) key() string {
	if t.NodeID != "" {
		return "node:" + t.NodeID
	}
	return "enroll:" + t.EnrollID
}

// Verify checks the key a dialed node presented. Identify returns the
// node an enrolled key belongs to (enroll.Service.IdentifyKey).
type Identify func(ctx context.Context, leaf *x509.Certificate) (nodeID string, err error)

// Dialer keeps connections to controller_dials nodes and serves the
// node routes (Handler: the controller's node listener handler) over
// them, so the node runs the control protocol as the client.
type Dialer struct {
	Handler  http.Handler
	Cert     func() (*tls.Certificate, error) // enroll.Service.ControllerCertificate
	Identify Identify
	Logger   *slog.Logger
	// OnShutdown runs when the dialer stops (control.Service.BeginShutdown
	// releases held polls).
	OnShutdown func()
	// Seen receives the key fingerprint an enrollment target presented.
	Seen func(enrollID, fingerprint string)
	// Dial overrides the TCP dial (tests); nil: net.Dialer.
	Dial func(ctx context.Context, addr string) (net.Conn, error)
	Now  func() time.Time

	mu      sync.Mutex
	ctx     context.Context
	targets map[string]*target
	conns   map[net.Conn]*connInfo
	srv     *http.Server
	ln      *chanListener
	ready   chan struct{}
	once    sync.Once
}

type target struct {
	Target
	cancel context.CancelFunc
	kick   chan struct{}
	conns  map[net.Conn]bool // value: still unused (spare)
	stats  apiv1.ReachDirection
}

type connInfo struct {
	t      *target
	active bool
}

type ctxKey struct{}

// TargetFrom returns the target a request arrived over (Target{} and
// false on other listeners).
func TargetFrom(ctx context.Context) (Target, bool) {
	t, ok := ctx.Value(ctxKey{}).(Target)
	return t, ok
}

// Name implements lifecycle.Service.
func (d *Dialer) Name() string { return "controller.reach_dialer" }

func (d *Dialer) log() *slog.Logger {
	if d.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return d.Logger
}

func (d *Dialer) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Dialer) init() {
	d.once.Do(func() {
		d.ready = make(chan struct{})
		d.targets = map[string]*target{}
		d.conns = map[net.Conn]*connInfo{}
	})
}

// Ready is closed once Run started.
func (d *Dialer) Ready() <-chan struct{} {
	d.init()
	return d.ready
}

// Run serves controller-opened connections until ctx ends.
func (d *Dialer) Run(ctx context.Context) error {
	d.init()
	d.ln = newChanListener()
	d.srv = &http.Server{
		Handler: withTLS(d.Handler),
		// No header or idle timeouts: unused connections wait in the
		// node's pool until it sends its first request (the nodes are
		// authenticated by the handshake; TCP keepalives find dead ones).
		IdleTimeout: 0, // the node decides; the controller keeps them
		ErrorLog:    slog.NewLogLogger(d.log().Handler(), slog.LevelDebug),
		ConnContext: func(cctx context.Context, c net.Conn) context.Context {
			d.mu.Lock()
			ci := d.conns[c]
			d.mu.Unlock()
			cctx = control.WithControllerDialed(cctx)
			if rc, ok := c.(*reachConn); ok {
				cctx = context.WithValue(cctx, tlsKey{}, rc.state)
			}
			if ci != nil {
				cctx = context.WithValue(cctx, ctxKey{}, ci.t.Target)
			}
			return cctx
		},
		ConnState: d.connState,
	}
	d.mu.Lock()
	d.ctx = ctx
	d.mu.Unlock()
	close(d.ready)
	errc := make(chan error, 1)
	go func() { errc <- d.srv.Serve(d.ln) }()
	<-ctx.Done()
	if d.OnShutdown != nil {
		d.OnShutdown()
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = d.srv.Shutdown(sctx)
	_ = d.srv.Close()
	d.mu.Lock()
	for _, t := range d.targets {
		t.cancel()
	}
	d.targets = map[string]*target{}
	d.mu.Unlock()
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

// Sync replaces the targets: new ones start dialing, gone ones stop and
// their connections close, an address change restarts the target.
func (d *Dialer) Sync(ts []Target) {
	d.init()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx == nil || d.ctx.Err() != nil {
		return
	}
	want := map[string]Target{}
	for _, t := range ts {
		want[t.key()] = t
	}
	for k, t := range d.targets {
		if w, ok := want[k]; !ok || w != t.Target {
			t.cancel()
			for c := range t.conns {
				c.Close()
			}
			delete(d.targets, k)
		}
	}
	for k, w := range want {
		if _, ok := d.targets[k]; ok {
			continue
		}
		tctx, cancel := context.WithCancel(d.ctx)
		t := &target{Target: w, cancel: cancel, kick: make(chan struct{}, 1), conns: map[net.Conn]bool{}}
		t.stats.Address = w.Address
		d.targets[k] = t
		go d.loop(tctx, t)
	}
}

// Status returns the dial state of a node's or enrollment's target.
func (d *Dialer) Status(nodeID, enrollID string) (apiv1.ReachDirection, bool) {
	d.init()
	k := Target{NodeID: nodeID, EnrollID: enrollID}.key()
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.targets[k]
	if !ok {
		return apiv1.ReachDirection{}, false
	}
	st := t.stats
	st.Connections = len(t.conns)
	return st, true
}

func (d *Dialer) spares(t *target) (spare, total int) {
	for _, s := range t.conns {
		if s {
			spare++
		}
	}
	return spare, len(t.conns)
}

func (d *Dialer) loop(ctx context.Context, t *target) {
	backoff := time.Duration(0)
	const minDialGap = 50 * time.Millisecond
	for {
		d.mu.Lock()
		spare, total := d.spares(t)
		d.mu.Unlock()
		if spare >= Spares || total >= MaxConns {
			select {
			case <-ctx.Done():
				return
			case <-t.kick:
			}
			continue
		}
		at := d.now().UTC()
		conn, err := d.dial(ctx, t)
		d.mu.Lock()
		t.stats.LastAttempt = &at
		if err != nil {
			t.stats.Failures++
			t.stats.LastError = err.Error()
		} else {
			ok := d.now().UTC()
			t.stats.LastOK, t.stats.LastError, t.stats.Failures = &ok, "", 0
		}
		d.mu.Unlock()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			backoff = min(max(backoff*2, minBackoff), maxBackoff)
			wait := backoff/2 + time.Duration(mrand.Int64N(int64(backoff/2)+1))
			d.log().Debug("dialing node control listener failed", "target", t.key(), "address", t.Address, "err", err, "retry_in", wait.String())
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			continue
		}
		backoff = 0
		d.mu.Lock()
		if ctx.Err() != nil {
			d.mu.Unlock()
			conn.Close()
			return
		}
		t.conns[conn] = true
		d.conns[conn] = &connInfo{t: t}
		d.mu.Unlock()
		if !d.ln.push(conn) {
			conn.Close()
			return
		}
		// Pace fresh connections (a node that keeps closing them must not
		// make the controller spin).
		select {
		case <-ctx.Done():
			return
		case <-time.After(minDialGap):
		}
	}
}

func (d *Dialer) dial(ctx context.Context, t *target) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, dialTimeout+handshakeTimeout)
	defer cancel()
	var raw net.Conn
	var err error
	if d.Dial != nil {
		raw, err = d.Dial(dctx, t.Address)
	} else {
		raw, err = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext(dctx, "tcp", t.Address)
	}
	if err != nil {
		return nil, err
	}
	var leaf *x509.Certificate
	c := tls.Client(raw, &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{apiv1.ReachALPN},
		ServerName: enroll.ControllerName,
		// The node presents its CA-issued certificate or, before
		// approval, a self-signed one of its key: identity is checked
		// below against the enrolled key, not by chain.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("node sent no certificate")
			}
			leaf = cs.PeerCertificates[0]
			return nil
		},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return d.Cert() },
	})
	if err := c.HandshakeContext(dctx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("TLS handshake: %w", err)
	}
	if c.ConnectionState().NegotiatedProtocol != apiv1.ReachALPN {
		c.Close()
		return nil, errors.New("not an Eridian control listener (protocol " + apiv1.ReachALPN + " refused)")
	}
	// The node's verdict on our certificate (TLS 1.3 finishes on the
	// client first): its acknowledgment, or the alert it sent.
	_ = c.SetReadDeadline(time.Now().Add(handshakeTimeout))
	ack := make([]byte, len(helloAck))
	if _, err := io.ReadFull(c, ack); err != nil {
		c.Close()
		return nil, fmt.Errorf("node refused the controller: %w", err)
	}
	if string(ack) != helloAck {
		c.Close()
		return nil, errors.New("not an Eridian control listener (no acknowledgment)")
	}
	_ = c.SetReadDeadline(time.Time{})
	fp, err := enroll.Fingerprint(leaf.PublicKey)
	if err != nil {
		c.Close()
		return nil, err
	}
	switch {
	case t.NodeID != "":
		id, err := d.Identify(dctx, leaf)
		if err != nil {
			c.Close()
			return nil, fmt.Errorf("node key %s: %w", fp, err)
		}
		if id != t.NodeID {
			c.Close()
			return nil, fmt.Errorf("address %s answers as %s, not %s", t.Address, id, t.NodeID)
		}
	default:
		if t.HostKey != "" && apiv1.NormalizeFingerprint(t.HostKey) != fp {
			c.Close()
			return nil, fmt.Errorf("node key %s does not match the pinned host key", fp)
		}
		if d.Seen != nil {
			d.Seen(t.EnrollID, fp)
		}
	}
	// Wrapped: net/http closes TLS connections whose application protocol
	// it does not serve itself; the handshake state reaches handlers
	// through withTLS instead.
	return &reachConn{Conn: c, state: c.ConnectionState()}, nil
}

// connState tracks spares: a connection stops being one at its first
// request; a closed one leaves its target, which dials anew.
func (d *Dialer) connState(c net.Conn, st http.ConnState) {
	d.mu.Lock()
	ci := d.conns[c]
	var kick chan struct{}
	switch st {
	case http.StateActive:
		if ci != nil && !ci.active {
			ci.active = true
			ci.t.conns[c] = false
			kick = ci.t.kick
		}
	case http.StateClosed, http.StateHijacked:
		if ci != nil {
			delete(ci.t.conns, c)
			delete(d.conns, c)
			kick = ci.t.kick
		}
	}
	d.mu.Unlock()
	if kick != nil {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
}

// reachConn is a controller-opened TLS connection served as plain HTTP/1.1.
type reachConn struct {
	net.Conn
	state tls.ConnectionState
}

type tlsKey struct{}

// withTLS gives requests on controller-opened connections the TLS state
// of their handshake (r.TLS: the node's certificate, which the node
// routes authenticate).
func withTLS(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if st, ok := r.Context().Value(tlsKey{}).(tls.ConnectionState); ok && r.TLS == nil {
			r.TLS = &st
		}
		h.ServeHTTP(w, r)
	})
}

// chanListener is a net.Listener fed with dialed connections.
type chanListener struct {
	ch     chan net.Conn
	done   chan struct{}
	closed sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.closed.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return reachAddr{} }

type reachAddr struct{}

func (reachAddr) Network() string { return "reach" }
func (reachAddr) String() string  { return "controller-dialed" }
