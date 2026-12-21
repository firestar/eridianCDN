// Package reach implements node reachability (card PD1): a private
// controller that nothing can dial into reaches nodes by dialing them.
//
// Node side: Listener is the node's control listener (mutual TLS,
// application protocol apiv1.ReachALPN, accepting only the cluster
// controller's certificate); the connections the controller opens to it
// wait in a Pool, from which the node's enrollment client and control
// agent take them (enroll.ReverseDialer) and run their usual requests as
// the HTTP client. Enroller enrolls a not yet enrolled node over such a
// connection.
//
// Controller side: Service stores the reach records (resource
// "node_reach") and controller-dialed enrollments, serves their API and
// keeps the Dialer's targets in sync; the Dialer opens and keeps
// connections to every controller_dials node and serves the node routes
// over them.
package reach

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
)

// MaxPooled bounds unused controller-opened connections held by a node.
const MaxPooled = 4

type pooled struct {
	conn   net.Conn
	certID string
	at     time.Time
	// stop ends the liveness watch and reports whether the connection
	// is still usable.
	stop func() bool
}

// Pool holds the connections the controller opened to this node until
// the node's HTTP clients take them (enroll.ReverseDialer).
type Pool struct {
	mu    sync.Mutex
	conns []*pooled
	// mode: 0 undecided (no approved snapshot yet), 1 node_dials,
	// 2 controller_dials.
	mode  atomic.Int32
	wait  chan struct{} // closed when a connection arrives
	last  atomic.Int64 // unix nanos of the last accepted connection
	taken atomic.Int64
}

// NewPool returns an empty pool.
func NewPool() *Pool { return &Pool{wait: make(chan struct{})} }

// SetMode records the node's reach mode (control.Agent.ReachMode): in
// controller_dials mode the node never dials the controller itself; ""
// means no approved snapshot decided it yet.
func (p *Pool) SetMode(m apiv1.ReachMode) {
	switch m {
	case apiv1.ReachControllerDials:
		p.mode.Store(2)
	case apiv1.ReachNodeDials:
		p.mode.Store(1)
	default:
		p.mode.Store(0)
	}
}

// Only implements enroll.ReverseDialer.
func (p *Pool) Only() bool { return p.mode.Load() == 2 }

// NodeDials implements enroll.ReverseDialer.
func (p *Pool) NodeDials() bool { return p.mode.Load() == 1 }

// Ready implements enroll.ReverseDialer.
func (p *Pool) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.conns) > 0
}

// LastAccepted is when the controller last opened a connection (zero:
// never since start).
func (p *Pool) LastAccepted() time.Time {
	if n := p.last.Load(); n > 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// Taken counts connections handed to HTTP clients.
func (p *Pool) Taken() int64 { return p.taken.Load() }

// Put adds a connection whose handshake presented certID. A goroutine
// watches it for closure by the controller until it is taken: the
// controller never sends before the node's first request.
func (p *Pool) Put(c net.Conn, certID string) {
	pc := &pooled{conn: c, certID: certID, at: time.Now()}
	done := make(chan struct{})
	dead := atomic.Bool{}
	finished := make(chan struct{})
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
		// Closed (or protocol violation) while pooled: drop it.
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
	p.conns = append(p.conns, pc)
	var drop *pooled
	if len(p.conns) > MaxPooled {
		drop, p.conns = p.conns[0], p.conns[1:]
	}
	close(p.wait)
	p.wait = make(chan struct{})
	p.mu.Unlock()
	p.last.Store(time.Now().UnixNano())
	if drop != nil {
		drop.stop()
		drop.conn.Close()
	}
}

func (p *Pool) remove(pc *pooled) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, x := range p.conns {
		if x == pc {
			p.conns = append(p.conns[:i], p.conns[i+1:]...)
			return
		}
	}
}

// Take implements enroll.ReverseDialer: the newest usable connection
// presenting certID(), waiting until one arrives or ctx ends.
func (p *Pool) Take(ctx context.Context, certID func() string) (net.Conn, error) {
	for {
		p.mu.Lock()
		var pc *pooled
		if n := len(p.conns); n > 0 {
			pc, p.conns = p.conns[n-1], p.conns[:n-1]
		}
		wait := p.wait
		p.mu.Unlock()
		if pc != nil {
			ok := pc.stop()
			if ok && (certID == nil || pc.certID == certID()) {
				p.taken.Add(1)
				return pc.conn, nil
			}
			// Closed meanwhile, or handshaken with a certificate the node
			// no longer presents (approval, rotation): the controller
			// opens a fresh one.
			pc.conn.Close()
			continue
		}
		select {
		case <-ctx.Done():
			return nil, &net.OpError{Op: "dial", Net: "reach", Err: errors.New("no controller-opened connection: " + ctx.Err().Error())}
		case <-wait:
		}
	}
}

// Close drops every pooled connection.
func (p *Pool) Close() {
	p.mu.Lock()
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, pc := range conns {
		pc.stop()
		pc.conn.Close()
	}
}
