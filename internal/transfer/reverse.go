package transfer

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
)

// Reversed peer connections (card PD3). Private networks dial out only:
// when a puller (a receiving share member, or a lookup reading an edge's
// index and status) cannot reach the serving node but the serving node can
// reach the puller, the controller reverses the link
// (ClusterSnapshot.peer_links). The serving node then opens mutual-TLS
// connections to the puller's peer listener (POST apiv1.PeerReversePath,
// HTTP/1.1 Upgrade to apiv1.PeerReverseProto; the puller verifies the
// caller's node certificate, the caller the puller's), the puller keeps
// them in a per-peer pool, and sends its ordinary peer requests over them
// with the serving node answering as the HTTP server: the same endpoints,
// authorization and protocol as a direct connection.
//
// Reverse is both sides: Routes adds the accepting endpoint to the peer
// listener, Transport gives pullers an http.Transport whose connections
// come from the pool, and Run keeps spare connections open to every peer
// this node serves reversed, answering them with Handler (the peer
// listener's endpoints).
type Reverse struct {
	Creds Credentials
	// Snapshots is the applied cluster snapshot (peer_links).
	Snapshots SnapshotSource
	// Handler serves the requests sent over connections this node opened.
	Handler http.Handler
	Log     *slog.Logger
	Now     func() time.Time
	// Dial overrides TCP dialing (tests).
	Dial func(ctx context.Context, addr string) (net.Conn, error)

	once  sync.Once
	ready chan struct{}

	mu      sync.Mutex
	links   map[string]apiv1.PeerLink
	pools   map[string]*revPool
	trs     map[string]*revTransport
	targets map[string]*revTarget
	conns   map[net.Conn]*revConnInfo
	ctx     context.Context
	srv     *http.Server
	ln      *revListener
}

// Reverse connection limits.
const (
	// RevSpares are the unused connections a serving node keeps open to
	// each reversed puller; RevMaxConns bounds all of them per puller.
	RevSpares   = 2
	RevMaxConns = 8
	// revPoolMax bounds unused connections a puller holds per peer.
	revPoolMax = 4
	// revWait is how long a request waits for a reversed connection.
	revWait = 10 * time.Second
	// revDialTimeout bounds one dial with handshake and upgrade.
	revDialTimeout = 15 * time.Second
	revMinBackoff  = time.Second
	revMaxBackoff  = time.Minute
)

type revTarget struct {
	peer, addr string
	cancel     context.CancelFunc
	kick       chan struct{}
	conns      map[net.Conn]bool // true: spare (no request yet)
	status     RevStatus
}

type revConnInfo struct {
	t      *revTarget
	active bool
}

type revTransport struct {
	key string
	tr  *http.Transport
}

// RevStatus is the state of the reversed connections this node opens to
// one puller.
type RevStatus struct {
	Peer, Address string
	LastOK        time.Time
	LastError     string
	Failures      int
	Connections   int
}

// Name implements lifecycle.Service.
func (v *Reverse) Name() string { return "agent.reverse" }

func (v *Reverse) init() {
	v.once.Do(func() {
		v.ready = make(chan struct{})
		v.links = map[string]apiv1.PeerLink{}
		v.pools = map[string]*revPool{}
		v.trs = map[string]*revTransport{}
		v.targets = map[string]*revTarget{}
		v.conns = map[net.Conn]*revConnInfo{}
		if v.Log == nil {
			v.Log = slog.New(slog.DiscardHandler)
		}
	})
}

func (v *Reverse) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Ready is closed once Run started.
func (v *Reverse) Ready() <-chan struct{} { v.init(); return v.ready }

// Run keeps the reversed connections of the snapshot's links until ctx
// ends.
func (v *Reverse) Run(ctx context.Context) error {
	v.init()
	ln := &revListener{ch: make(chan net.Conn), done: make(chan struct{})}
	h := v.Handler
	if h == nil {
		h = http.NotFoundHandler()
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if st, ok := r.Context().Value(revTLSKey{}).(tls.ConnectionState); ok && r.TLS == nil {
				r.TLS = &st
			}
			h.ServeHTTP(w, r)
		}),
		ErrorLog: slog.NewLogLogger(v.Log.Handler(), slog.LevelDebug),
		ConnContext: func(cctx context.Context, c net.Conn) context.Context {
			if rc, ok := c.(*revConn); ok {
				cctx = context.WithValue(cctx, revTLSKey{}, rc.state)
			}
			return cctx
		},
		ConnState: v.connState,
	}
	v.mu.Lock()
	v.ctx, v.srv, v.ln = ctx, srv, ln
	v.mu.Unlock()
	close(v.ready)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	for {
		ch := v.Snapshots.Changed()
		v.sync()
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = srv.Shutdown(sctx)
			cancel()
			_ = srv.Close()
			v.mu.Lock()
			for _, t := range v.targets {
				t.cancel()
			}
			v.targets = map[string]*revTarget{}
			pools := v.pools
			v.pools = map[string]*revPool{}
			for _, t := range v.trs {
				t.tr.CloseIdleConnections()
			}
			v.mu.Unlock()
			for _, p := range pools {
				p.close()
			}
			if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				return err
			}
			return nil
		case <-ch:
		case <-time.After(30 * time.Second):
		}
	}
}

// sync applies the snapshot's peer links: reversed pullers to dial,
// reversed servers to accept.
func (v *Reverse) sync() {
	snap, ok := v.Snapshots.Snapshot()
	links := map[string]apiv1.PeerLink{}
	if ok && snap.Node.Membership == apiv1.MembershipApproved {
		for _, l := range snap.PeerLinks {
			links[l.PeerID] = l
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.links = links
	for id, p := range v.pools {
		if links[id].PullMode() != apiv1.LinkReverse {
			delete(v.pools, id)
			go p.close()
		}
	}
	for id, t := range v.trs {
		if links[id].PullMode() != apiv1.LinkReverse {
			t.tr.CloseIdleConnections()
			delete(v.trs, id)
		}
	}
	if v.ctx == nil || v.ctx.Err() != nil {
		return
	}
	for id, t := range v.targets {
		l, ok := links[id]
		if !ok || l.ServeMode() != apiv1.LinkReverse || l.Address != t.addr {
			t.cancel()
			for c := range t.conns {
				c.Close()
			}
			delete(v.targets, id)
		}
	}
	for id, l := range links {
		if l.ServeMode() != apiv1.LinkReverse || l.Address == "" {
			continue
		}
		if _, ok := v.targets[id]; ok {
			continue
		}
		tctx, cancel := context.WithCancel(v.ctx)
		t := &revTarget{peer: id, addr: l.Address, cancel: cancel, kick: make(chan struct{}, 1), conns: map[net.Conn]bool{}}
		t.status.Peer, t.status.Address = id, l.Address
		v.targets[id] = t
		go v.loop(tctx, t)
	}
}

// Link is this node's delivered link with peer (zero value: direct).
func (v *Reverse) Link(peer string) apiv1.PeerLink {
	if v == nil {
		return apiv1.PeerLink{PeerID: peer}
	}
	v.init()
	v.mu.Lock()
	defer v.mu.Unlock()
	if l, ok := v.links[peer]; ok {
		return l
	}
	return apiv1.PeerLink{PeerID: peer}
}

// Status lists the reversed connections this node keeps open.
func (v *Reverse) Status() []RevStatus {
	v.init()
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]RevStatus, 0, len(v.targets))
	for _, t := range v.targets {
		st := t.status
		st.Connections = len(t.conns)
		out = append(out, st)
	}
	return out
}

// Pooled counts the unused reversed connections peer opened to this node.
func (v *Reverse) Pooled(peer string) int {
	v.init()
	v.mu.Lock()
	p := v.pools[peer]
	v.mu.Unlock()
	if p == nil {
		return 0
	}
	return p.size()
}

// ---- puller side ----

// Routes registers the accepting endpoint on the peer listener mux.
func (v *Reverse) Routes(mux *http.ServeMux) {
	v.init()
	mux.HandleFunc("POST "+apiv1.PeerReversePath, v.accept)
}

// PeerMux is the whole peer listener of a node that only pulls reversed
// (card PD3 gap: a lookup-only node): health (nil: none) and the
// accepting endpoint. It also answers the connections this node opens
// (none in practice: such a node serves nothing).
func (v *Reverse) PeerMux(health http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	if health != nil {
		mux.Handle("GET /healthz", health)
	}
	v.Routes(mux)
	v.Handler = mux
	return mux
}

func (v *Reverse) accept(w http.ResponseWriter, r *http.Request) {
	_, ca, _, ok := v.Creds.PeerCredentials()
	if !ok {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnavailable, "node is not enrolled"))
		return
	}
	if r.TLS == nil {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "peer certificate required"))
		return
	}
	peer, err := verifyPeer(r.TLS.PeerCertificates, ca, "", v.now())
	if err != nil {
		httpapi.WriteError(w, apiv1.Wrap(apiv1.CodeUnauthenticated, err, "peer certificate required"))
		return
	}
	v.mu.Lock()
	l := v.links[peer]
	v.mu.Unlock()
	if l.PullMode() != apiv1.LinkReverse {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodePermissionDenied, "not expecting reversed connections from %s", peer))
		return
	}
	if r.ProtoMajor != 1 || !strings.EqualFold(r.Header.Get("Upgrade"), apiv1.PeerReverseProto) {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeInvalidArgument, "expected an HTTP/1.1 upgrade to %s", apiv1.PeerReverseProto))
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInternal, "connection cannot be taken over"))
		return
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	if brw.Reader.Buffered() > 0 {
		conn.Close() // the server sends nothing before our first request
		return
	}
	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+apiv1.PeerReverseProto+"\r\n\r\n"); err != nil {
		conn.Close()
		return
	}
	v.mu.Lock()
	p := v.pools[peer]
	if p == nil {
		p = &revPool{wait: make(chan struct{})}
		v.pools[peer] = p
	}
	v.mu.Unlock()
	p.put(conn)
}

// ReverseHost is the URL host of requests sent over peer's reversed
// connections (never resolved).
func ReverseHost(peer string) string { return peer + ".reverse.invalid" }

// Transport returns the transport that sends requests to peer over the
// connections peer opened to this node; set gives its timeouts.
func (v *Reverse) Transport(peer string, set apiv1.TransportSettings) *http.Transport {
	v.init()
	key := fmt.Sprintf("%d/%d/%d", set.ResponseTimeoutSeconds, set.IdleTimeoutSeconds, set.MaxIdlePerPeer)
	v.mu.Lock()
	defer v.mu.Unlock()
	if t := v.trs[peer]; t != nil {
		if t.key == key {
			return t.tr
		}
		t.tr.CloseIdleConnections()
	}
	tr := &http.Transport{
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return v.take(ctx, peer) },
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("reversed peer connections are TLS only")
		},
		ResponseHeaderTimeout: time.Duration(set.ResponseTimeoutSeconds) * time.Second,
		IdleConnTimeout:       time.Duration(set.IdleTimeoutSeconds) * time.Second,
		MaxIdleConnsPerHost:   max(set.MaxIdlePerPeer, 1),
	}
	v.trs[peer] = &revTransport{key: key, tr: tr}
	return tr
}

// take returns one of peer's pooled connections, waiting up to revWait.
func (v *Reverse) take(ctx context.Context, peer string) (net.Conn, error) {
	v.mu.Lock()
	p := v.pools[peer]
	if p == nil {
		p = &revPool{wait: make(chan struct{})}
		v.pools[peer] = p
	}
	v.mu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, revWait)
	defer cancel()
	c, err := p.take(wctx)
	if err != nil {
		return nil, fmt.Errorf("peer %s opened no reversed connection to this node: %w", peer, err)
	}
	return c, nil
}

// revPool holds the connections one peer opened until requests take them.
type revPool struct {
	mu    sync.Mutex
	conns []*revPooled
	wait  chan struct{}
	done  bool
}

type revPooled struct {
	conn net.Conn
	stop func() bool
}

func (p *revPool) put(c net.Conn) {
	pc := &revPooled{conn: c}
	done, finished := make(chan struct{}), make(chan struct{})
	var dead atomic.Bool
	go func() {
		defer close(finished)
		var b [1]byte
		_, err := c.Read(b[:])
		select {
		case <-done:
			var ne net.Error
			if err == nil || !errors.As(err, &ne) || !ne.Timeout() {
				dead.Store(true)
			}
			return
		default:
		}
		dead.Store(true)
		p.remove(pc)
		c.Close()
	}()
	pc.stop = func() bool {
		close(done)
		_ = c.SetReadDeadline(time.Now())
		<-finished
		_ = c.SetReadDeadline(time.Time{})
		return !dead.Load()
	}
	p.mu.Lock()
	if p.done {
		p.mu.Unlock()
		pc.stop()
		c.Close()
		return
	}
	p.conns = append(p.conns, pc)
	var drop *revPooled
	if len(p.conns) > revPoolMax {
		drop, p.conns = p.conns[0], p.conns[1:]
	}
	close(p.wait)
	p.wait = make(chan struct{})
	p.mu.Unlock()
	if drop != nil {
		drop.stop()
		drop.conn.Close()
	}
}

func (p *revPool) remove(pc *revPooled) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, x := range p.conns {
		if x == pc {
			p.conns = append(p.conns[:i], p.conns[i+1:]...)
			return
		}
	}
}

func (p *revPool) size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.conns)
}

func (p *revPool) take(ctx context.Context) (net.Conn, error) {
	for {
		p.mu.Lock()
		var pc *revPooled
		if n := len(p.conns); n > 0 {
			pc, p.conns = p.conns[n-1], p.conns[:n-1]
		}
		wait, done := p.wait, p.done
		p.mu.Unlock()
		if pc != nil {
			if pc.stop() {
				return pc.conn, nil
			}
			pc.conn.Close()
			continue
		}
		if done {
			return nil, net.ErrClosed
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

func (p *revPool) close() {
	p.mu.Lock()
	conns := p.conns
	p.conns, p.done = nil, true
	close(p.wait)
	p.wait = make(chan struct{})
	p.mu.Unlock()
	for _, pc := range conns {
		pc.stop()
		pc.conn.Close()
	}
}

// ---- serving side ----

func (v *Reverse) loop(ctx context.Context, t *revTarget) {
	backoff := time.Duration(0)
	for {
		v.mu.Lock()
		spare := 0
		for _, s := range t.conns {
			if s {
				spare++
			}
		}
		total := len(t.conns)
		v.mu.Unlock()
		if spare >= RevSpares || total >= RevMaxConns {
			select {
			case <-ctx.Done():
				return
			case <-t.kick:
			}
			continue
		}
		conn, err := v.dial(ctx, t)
		v.mu.Lock()
		if err != nil {
			t.status.Failures++
			t.status.LastError = err.Error()
		} else {
			t.status.LastOK, t.status.LastError, t.status.Failures = v.now().UTC(), "", 0
		}
		v.mu.Unlock()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			backoff = min(max(backoff*2, revMinBackoff), revMaxBackoff)
			wait := backoff/2 + time.Duration(mrand.Int64N(int64(backoff/2)+1))
			v.Log.Debug("opening reversed peer connection failed", "peer", t.peer, "address", t.addr, "err", err, "retry_in", wait.String())
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			continue
		}
		backoff = 0
		v.mu.Lock()
		if ctx.Err() != nil {
			v.mu.Unlock()
			conn.Close()
			return
		}
		t.conns[conn] = true
		v.conns[conn] = &revConnInfo{t: t}
		ln := v.ln
		v.mu.Unlock()
		if !ln.push(conn) {
			conn.Close()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// dial opens one reversed connection to t: mutual TLS accepting only
// t.peer's node certificate, then the upgrade.
func (v *Reverse) dial(ctx context.Context, t *revTarget) (net.Conn, error) {
	if _, _, _, ok := v.Creds.PeerCredentials(); !ok {
		return nil, errNoCredentials
	}
	dctx, cancel := context.WithTimeout(ctx, revDialTimeout)
	defer cancel()
	var raw net.Conn
	var err error
	if v.Dial != nil {
		raw, err = v.Dial(dctx, t.addr)
	} else {
		raw, err = (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext(dctx, "tcp", t.addr)
	}
	if err != nil {
		return nil, err
	}
	cfg := clientTLS(v.Creds, t.peer, v.now)
	cfg.NextProtos = []string{"http/1.1"}
	tc := tls.Client(raw, cfg)
	if err := tc.HandshakeContext(dctx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("TLS handshake: %w", err)
	}
	if dl, ok := dctx.Deadline(); ok {
		_ = tc.SetDeadline(dl)
	}
	req, _ := http.NewRequest(http.MethodPost, "https://"+t.addr+apiv1.PeerReversePath, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", apiv1.PeerReverseProto)
	if err := req.Write(tc); err != nil {
		tc.Close()
		return nil, err
	}
	br := bufio.NewReader(tc)
	res, err := http.ReadResponse(br, req)
	if err != nil {
		tc.Close()
		return nil, fmt.Errorf("upgrade: %w", err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		res.Body.Close()
		tc.Close()
		return nil, fmt.Errorf("peer refused the reversed connection: HTTP %d %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	_ = tc.SetDeadline(time.Time{})
	return &revConn{Conn: tc, r: br, state: tc.ConnectionState()}, nil
}

// connState tracks spares: a connection stops being one at its first
// request; a closed one leaves its target, which dials anew.
func (v *Reverse) connState(c net.Conn, st http.ConnState) {
	v.mu.Lock()
	ci := v.conns[c]
	var kick chan struct{}
	switch st {
	case http.StateActive:
		if ci != nil && !ci.active {
			ci.active = true
			if _, ok := ci.t.conns[c]; ok {
				ci.t.conns[c] = false
			}
			kick = ci.t.kick
		}
	case http.StateClosed, http.StateHijacked:
		if ci != nil {
			delete(ci.t.conns, c)
			delete(v.conns, c)
			kick = ci.t.kick
		}
	}
	v.mu.Unlock()
	if kick != nil {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
}

// revConn is a reversed connection served as plain HTTP/1.1; reads drain
// what the upgrade's reader buffered first.
type revConn struct {
	net.Conn
	r     *bufio.Reader
	state tls.ConnectionState
}

func (c *revConn) Read(p []byte) (int, error) {
	if c.r != nil && c.r.Buffered() > 0 {
		return c.r.Read(p)
	}
	return c.Conn.Read(p)
}

type revTLSKey struct{}

// revListener is a net.Listener fed with dialed connections.
type revListener struct {
	ch     chan net.Conn
	done   chan struct{}
	closed sync.Once
}

func (l *revListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *revListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *revListener) Close() error {
	l.closed.Do(func() { close(l.done) })
	return nil
}

func (l *revListener) Addr() net.Addr { return revAddr{} }

type revAddr struct{}

func (revAddr) Network() string { return "reverse" }
func (revAddr) String() string  { return "peer-reversed" }
