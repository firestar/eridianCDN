package reach

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
)

// handshakeTimeout bounds a controller's TLS handshake on the listener.
const handshakeTimeout = 15 * time.Second

// Identity is what the node control listener needs from the node's
// enrollment client (enroll.Client).
type Identity interface {
	EnsureKey() (string, error)
	CurrentCertificate() (*tls.Certificate, error)
	VerifyControllerChain(chain []*x509.Certificate, bootstrapPin string) error
}

// Listener is the node control listener ("node.control_listener"): it
// accepts TLS connections from the cluster controller only (its
// certificate is verified against the pinned cluster CA, or ControllerCA
// before the first enrollment), presents the node's current certificate
// and hands each connection to Pool.
type Listener struct {
	Addr         string
	ControllerCA string // "sha256:<hex>" bootstrap pin (control_listener.controller_ca)
	Identity     Identity
	Pool         *Pool
	Logger       *slog.Logger

	mu       sync.Mutex
	bound    net.Addr
	accepted int64
	rejected int64
	lastErr  string
	started  chan struct{}
	once     sync.Once
}

// Name implements lifecycle.Service.
func (l *Listener) Name() string { return "node.control_listener" }

func (l *Listener) log() *slog.Logger {
	if l.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l.Logger
}

func (l *Listener) init() { l.once.Do(func() { l.started = make(chan struct{}) }) }

// Started is closed once the listener is bound.
func (l *Listener) Started() <-chan struct{} {
	l.init()
	return l.started
}

// BoundAddr is the bound address (nil before Run binds).
func (l *Listener) BoundAddr() net.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bound
}

// Stats reports accepted and rejected connections and the last rejection.
func (l *Listener) Stats() (accepted, rejected int64, lastErr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.accepted, l.rejected, l.lastErr
}

// TLSConfig is the listener's TLS configuration for one connection; the
// certificate it presented is recorded in *certID.
func (l *Listener) TLSConfig(certID *string) *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		NextProtos:             []string{apiv1.ReachALPN},
		ClientAuth:             tls.RequireAnyClientCert,
		SessionTicketsDisabled: true,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			c, err := l.Identity.CurrentCertificate()
			if err == nil {
				*certID = enroll.CertID(c)
			}
			return c, err
		},
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			chain := make([]*x509.Certificate, 0, len(raw))
			for _, b := range raw {
				c, err := x509.ParseCertificate(b)
				if err != nil {
					return err
				}
				chain = append(chain, c)
			}
			return l.Identity.VerifyControllerChain(chain, l.ControllerCA)
		},
	}
}

// Run serves until ctx ends.
func (l *Listener) Run(ctx context.Context) error {
	l.init()
	// The node key exists before the first connection, so an operator can
	// pin it (reach enrollment host_key, `eridian identity`).
	fp, err := l.Identity.EnsureKey()
	if err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", l.Addr)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.bound = ln.Addr()
	l.mu.Unlock()
	close(l.started)
	l.log().Info("control listener open; the controller connects here for controller_dials", "listen", ln.Addr().String(), "fingerprint", fp)
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	defer l.Pool.Close()
	for {
		raw, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			l.log().Warn("control listener accept failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go l.handshake(ctx, raw)
	}
}

func (l *Listener) handshake(ctx context.Context, raw net.Conn) {
	var certID string
	c := tls.Server(raw, l.TLSConfig(&certID))
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	err := c.HandshakeContext(hctx)
	if err == nil && c.ConnectionState().NegotiatedProtocol != apiv1.ReachALPN {
		err = errors.New("client did not offer " + apiv1.ReachALPN)
	}
	if err == nil {
		// TLS 1.3 clients finish before the server verified them: the
		// acknowledgment tells the controller the node accepted it.
		_ = c.SetWriteDeadline(time.Now().Add(handshakeTimeout))
		if _, err = c.Write([]byte(helloAck)); err == nil {
			err = c.SetWriteDeadline(time.Time{})
		}
	}
	if err != nil {
		c.Close()
		l.mu.Lock()
		l.rejected++
		l.lastErr = err.Error()
		l.mu.Unlock()
		l.log().Debug("control listener refused a connection", "remote", raw.RemoteAddr().String(), "err", err)
		return
	}
	l.mu.Lock()
	l.accepted++
	l.mu.Unlock()
	l.Pool.Put(c, certID)
}

// helloAck is the node's first bytes on a controller-opened connection
// (protocol apiv1.ReachALPN): the controller reads them before sending
// any request.
const helloAck = "eridian-reach/1 ok\n"
