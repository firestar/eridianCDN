package enroll

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	apiv1 "eridian/api/v1"
)

// Controller-opened connections (card PD1). A node behind which the
// controller cannot be dialed is reached by the controller instead: it
// connects to the node's control listener (internal/reach), and the node
// runs its usual HTTP requests (enrollment, control stream, origin
// credentials) as the client over those connections. ReverseDialer hands
// them out; the Client and the control agent use them through DialTLS.

// ReverseDialer supplies connections the controller opened to this node,
// already past a TLS handshake that verified the controller.
type ReverseDialer interface {
	// Take returns an unused connection, waiting until one arrives or ctx
	// ends. Connections whose handshake presented a node certificate
	// other than certID() are dropped (rotation, approval).
	Take(ctx context.Context, certID func() string) (net.Conn, error)
	// Ready reports a connection is available now.
	Ready() bool
	// Only reports the node must never dial the controller itself
	// (controller_dials mode).
	Only() bool
	// NodeDials reports an approved snapshot set node_dials mode (false
	// while no approved snapshot decided the mode).
	NodeDials() bool
}

// ReverseBase is the placeholder controller URL of a node that only has
// controller-opened connections (no controller_url): requests never
// resolve it.
const ReverseBase = "https://" + ControllerName

// CertID identifies a TLS certificate (SHA-256 of the leaf).
func CertID(c *tls.Certificate) string {
	if c == nil || len(c.Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(sum[:])
}

// CurrentCertificate is the certificate this node presents now: the
// CA-issued one while valid, else the self-signed one of its key.
func (c *Client) CurrentCertificate() (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureLoaded(); err != nil {
		return nil, err
	}
	return c.currentLocked()
}

func (c *Client) currentLocked() (*tls.Certificate, error) {
	if c.cert != nil && c.now().Before(c.cert.Leaf.NotAfter) {
		return c.cert, nil
	}
	if c.self == nil {
		return nil, errors.New("no node key")
	}
	return c.self, nil
}

// CurrentCertID is CertID of CurrentCertificate ("" without a key).
func (c *Client) CurrentCertID() string {
	cert, err := c.CurrentCertificate()
	if err != nil {
		return ""
	}
	return CertID(cert)
}

// ReverseOnly reports whether every request must use a controller-opened
// connection: controller_dials mode, no controller URL at all, an
// enrollment over the controller's connection in progress, or a node
// enrolled that way (State.ControllerDialed) whose mode no approved
// snapshot set to node_dials yet. The last rule needs no snapshot: a
// hybrid node (control_listener and controller_url) the private
// controller enrolled never dials out while pending or before its first
// snapshot after a restart.
func (c *Client) ReverseOnly() bool {
	if c.Reverse == nil {
		return false
	}
	if c.Reverse.Only() || c.reverseHold.Load() > 0 {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ensureLoaded()
	if c.state != nil && c.state.ControllerDialed && !c.Reverse.NodeDials() {
		return true
	}
	return len(c.candidatesLocked()) == 0
}

// useReverse reports whether the next connection is a controller-opened
// one: required (ReverseOnly), or one is waiting and no approved snapshot
// set node_dials (in node_dials mode the node dials even while the
// controller still dials it during the handover).
func (c *Client) useReverse() bool {
	rv := c.Reverse
	if rv == nil {
		return false
	}
	if c.ReverseOnly() {
		return true
	}
	return rv.Ready() && !rv.NodeDials()
}

// DialTLS opens a connection to the controller node listener: a
// controller-opened one when available or required, else a TLS
// connection to addr verified like TLSConfig. An https:// proxy that
// ApplyTransport's Proxy chose is dialed with a default TLS config.
func (c *Client) DialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	nd := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if _, ok := c.httpsProxies.Load(addr); ok {
		host, _, _ := net.SplitHostPort(addr)
		return (&tls.Dialer{NetDialer: nd, Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}).DialContext(ctx, network, addr)
	}
	if c.useReverse() {
		return c.Reverse.Take(ctx, c.CurrentCertID)
	}
	return (&tls.Dialer{NetDialer: nd, Config: c.TLSConfig()}).DialContext(ctx, network, addr)
}

// ApplyTransport routes tr's connections through DialTLS when the node
// accepts controller-opened connections. tr's proxy (HTTPS_PROXY) is kept
// for the node's own dials (node_dials mode of a hybrid node) and skipped
// when the request goes over a controller-opened connection.
func (c *Client) ApplyTransport(tr *http.Transport) {
	if c.Reverse == nil {
		return
	}
	tr.DialTLSContext = c.DialTLS
	proxy := tr.Proxy
	if proxy == nil {
		return
	}
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		if c.useReverse() {
			return nil, nil
		}
		u, err := proxy(r)
		if err == nil && u != nil && u.Scheme == "https" {
			// http.Transport dials an https proxy through DialTLSContext.
			port := u.Port()
			if port == "" {
				port = "443"
			}
			c.httpsProxies.Store(net.JoinHostPort(u.Hostname(), port), struct{}{})
		}
		return u, err
	}
}

// VerifyControllerChain checks a controller certificate chain presented
// to this node's control listener: against the stored cluster CA once
// enrolled, else against the CA pin of the enrollment in progress or
// bootstrapPin (control_listener.controller_ca).
func (c *Client) VerifyControllerChain(chain []*x509.Certificate, bootstrapPin string) error {
	if len(chain) == 0 {
		return errors.New("controller sent no certificate")
	}
	c.mu.Lock()
	_ = c.ensureLoaded()
	ca, pin := c.ca, c.pinLocked()
	c.mu.Unlock()
	if ca != nil {
		roots := x509.NewCertPool()
		roots.AddCert(ca)
		if _, err := chain[0].Verify(x509.VerifyOptions{Roots: roots, DNSName: ControllerName, CurrentTime: c.now(),
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
			return fmt.Errorf("controller certificate rejected: %w", err)
		}
		return nil
	}
	if pin == "" {
		pin = apiv1.NormalizeFingerprint(bootstrapPin)
	}
	if pin == "" {
		return errors.New("no cluster CA pinned: set control_listener.controller_ca before the first enrollment")
	}
	return VerifyController(chain, pin, c.now())
}

// ReachInvitation asks the controller, over a controller-opened
// connection, for the invitation of the enrollment that dialed this node
// (never over a connection the node opens).
func (c *Client) ReachInvitation(ctx context.Context) (apiv1.ReachInvitation, error) {
	var inv apiv1.ReachInvitation
	if c.Reverse == nil {
		return inv, apiv1.NewError(apiv1.CodeFailedPrecondition, "no control listener")
	}
	c.reverseHold.Add(1)
	defer c.reverseHold.Add(-1)
	_, err := c.callAs(ctx, http.MethodGet, "/node/v1/reach/invitation", apiv1.SchemaReachInvitation, nil, &inv)
	return inv, err
}
