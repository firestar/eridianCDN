package enroll

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
)

// Node identity files, inside <data_dir>/node/identity (0700).
const (
	IdentityDir = "identity"
	keyFile     = "node.key"      // current private key (PKCS#8, 0600)
	nextKeyFile = "node.key.next" // rotation key until the controller accepted it
	certFile    = "node.crt"      // CA-issued certificate for node.key
	caFile      = "ca.crt"        // cluster CA (pinned by the invitation)
	stateFile   = "state.json"
)

// State is the node's persisted view of its enrollment.
type State struct {
	NodeID        string                `json:"node_id"`
	ControllerURL string                `json:"controller_url"`
	CAPin         string                `json:"ca_pin"`
	Fingerprint   string                `json:"fingerprint"`
	Membership    apiv1.MembershipState `json:"membership"`
	Delivery      apiv1.DeliveryState   `json:"delivery"`
	UpdatedAt     time.Time             `json:"updated_at"`
	// ControllerURLs are the controller URLs the controller pushed (card
	// ST5), preferred first; FileURL the file's controller_url then (a
	// later edit of the file wins again).
	ControllerURLs []string `json:"controller_urls,omitempty"`
	FileURL        string   `json:"file_url,omitempty"`
	// ControllerDialed records the enrollment ran over a connection the
	// controller opened (card PD1): the node then never dials the
	// controller itself until an approved snapshot says node_dials, even
	// when it also has a controller_url (hybrid node).
	ControllerDialed bool `json:"controller_dialed,omitempty"`
}

// Client is the agent side of enrollment. It owns the node key and
// certificate and keeps them current: it polls until approval, fetches the
// certificate, rotates it before expiry and stops using it once revoked.
type Client struct {
	Dir           string // identity directory
	ControllerURL string // https URL of the controller's node listener
	Logger        *slog.Logger
	Now           func() time.Time

	// Run loop timing (defaults: 15s, 5m, 1m, 30s).
	PendingPoll time.Duration // while awaiting approval
	StatusPoll  time.Duration // approved: revocation/status check
	MaxBackoff  time.Duration // cap for retrying unreachable controllers
	// Reverse supplies controller-opened connections (card PD1; nil: the
	// node always dials). Set before first use.
	Reverse  ReverseDialer
	IdlePoll time.Duration // not enrolled or revoked: re-read identity from disk

	mu     sync.Mutex
	loaded bool
	state  *State
	key    crypto.Signer
	self   *tls.Certificate // self-signed, identifies the key before a cert exists
	cert   *tls.Certificate // CA-issued
	ca     *x509.Certificate
	tr     *http.Transport
	// urlIdx selects the controller URL candidate in use (card ST5).
	urlIdx int
	// firstPin is the invitation's CA pin while no CA is stored yet.
	firstPin string
	// reverseHold > 0 forces controller-opened connections (reach
	// invitation and enrollment over the controller's connection).
	reverseHold atomic.Int32
	// httpsProxies are host:port of https:// proxies chosen for the
	// node's own dials (DialTLS dials them as proxies).
	httpsProxies sync.Map
}

// NewClient returns a client for the identity in dir.
func NewClient(dir, controllerURL string, log *slog.Logger) *Client {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Client{Dir: dir, ControllerURL: controllerURL, Logger: log}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) path(name string) string { return filepath.Join(c.Dir, name) }

// Load reads the identity from disk. A certificate that does not belong to
// the current key (crash during rotation) is dropped; the controller
// reissues it.
func (c *Client) Load() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loadLocked()
}

func (c *Client) loadLocked() error {
	c.state, c.key, c.self, c.cert, c.ca = nil, nil, nil, nil, nil
	c.loaded = true
	if b, err := os.ReadFile(c.path(keyFile)); err == nil {
		k, err := parseKeyPEM(b)
		if err != nil {
			return fmt.Errorf("node key %s: %w", c.path(keyFile), err)
		}
		if err := c.setKeyLocked(k); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b, err := os.ReadFile(c.path(stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil || st.NodeID == "" {
		return fmt.Errorf("node identity state %s is corrupt", c.path(stateFile))
	}
	if c.key == nil {
		return fmt.Errorf("node identity %s has no key", c.Dir)
	}
	c.state = &st
	if b, err := os.ReadFile(c.path(caFile)); err == nil {
		ca, err := parseCertPEM(b)
		if err != nil {
			return fmt.Errorf("cluster CA %s: %w", c.path(caFile), err)
		}
		if pin, _ := Fingerprint(ca.PublicKey); pin != st.CAPin {
			return fmt.Errorf("cluster CA %s does not match the pinned fingerprint", c.path(caFile))
		}
		c.ca = ca
	}
	if b, err := os.ReadFile(c.path(certFile)); err == nil {
		if cert, err := parseCertPEM(b); err == nil && samePublicKey(cert.PublicKey, c.key.Public()) {
			c.cert = &tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: c.key, Leaf: cert}
		} else {
			c.Logger.Warn("discarding node certificate that does not match the node key; it will be reissued")
			_ = os.Remove(c.path(certFile))
		}
	}
	return nil
}

func (c *Client) ensureLoaded() error {
	if c.loaded {
		return nil
	}
	return c.loadLocked()
}

func (c *Client) setKeyLocked(k crypto.Signer) error {
	self, err := selfSigned(k, c.now())
	if err != nil {
		return err
	}
	c.key, c.self = k, self
	return nil
}

// selfSigned wraps k in a throwaway certificate so the key can be presented
// over TLS before the CA has issued one. Only its public key matters.
func selfSigned(k crypto.Signer, now time.Time) (*tls.Certificate, error) {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "eridian-node"},
		NotBefore:    now.Add(-clockSkew),
		NotAfter:     now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	if err != nil {
		return nil, err
	}
	leaf, _ := x509.ParseCertificate(der)
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}, nil
}

func newKey() (crypto.Signer, []byte, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, nil, err
	}
	return k, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// State returns the persisted enrollment, if any.
func (c *Client) State() (State, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureLoaded(); err != nil || c.state == nil {
		return State{}, false
	}
	return *c.state, true
}

// Certificate returns the CA-issued certificate in use, or nil.
func (c *Client) Certificate() *x509.Certificate {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert == nil {
		return nil
	}
	return c.cert.Leaf
}

// PeerCredentials returns what node-to-node connections (card 10)
// authenticate with: the current CA-issued certificate with its key, the
// pinned cluster CA and the node ID. ok is false until the node holds an
// unexpired certificate.
func (c *Client) PeerCredentials() (*tls.Certificate, *x509.Certificate, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureLoaded(); err != nil || c.cert == nil || c.ca == nil || c.state == nil || !c.now().Before(c.cert.Leaf.NotAfter) {
		return nil, nil, "", false
	}
	return c.cert, c.ca, c.state.NodeID, true
}

// Reset deletes the node identity (key, certificate, CA, state).
func (c *Client) Reset() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range []string{stateFile, certFile, keyFile, nextKeyFile, caFile} {
		if err := os.Remove(c.path(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	c.loaded = false
	c.closeIdle()
	return c.loadLocked()
}

// TLSConfig returns a client configuration for the controller's node
// listener: it presents the node certificate (or the bare key before one is
// issued) and accepts only a controller certificate issued by the pinned
// cluster CA for ControllerName.
func (c *Client) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		// Verification happens in VerifyConnection against the pinned CA
		// and ControllerName, independent of the URL's host.
		InsecureSkipVerify: true,
		VerifyConnection:   c.verifyServer,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.currentLocked()
		},
	}
}

// verifyServer accepts only a leaf issued directly by the cluster CA for
// ControllerName. Before the CA is stored (first enrollment) the CA is taken
// from the presented chain and must match the invitation's pin.
func (c *Client) verifyServer(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("controller sent no certificate")
	}
	c.mu.Lock()
	ca, pin := c.ca, c.pinLocked()
	c.mu.Unlock()
	roots := x509.NewCertPool()
	if ca != nil {
		roots.AddCert(ca)
	} else {
		found := false
		for _, cert := range cs.PeerCertificates[1:] {
			if fp, _ := Fingerprint(cert.PublicKey); fp == pin && cert.IsCA {
				roots.AddCert(cert)
				found = true
			}
		}
		if !found {
			return errors.New("controller certificate is not issued by the cluster CA named in the invitation (fingerprint mismatch)")
		}
	}
	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots: roots, DNSName: ControllerName,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, CurrentTime: c.now(),
	})
	if err != nil {
		return fmt.Errorf("controller certificate rejected: %w", err)
	}
	return nil
}

func (c *Client) pinLocked() string {
	if c.state != nil {
		return c.state.CAPin
	}
	return c.firstPin
}

func (c *Client) transport() *http.Transport {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tr == nil {
		c.tr = &http.Transport{
			TLSClientConfig:     c.TLSConfig(),
			TLSHandshakeTimeout: 15 * time.Second,
			IdleConnTimeout:     90 * time.Second,
			MaxIdleConns:        2,
			Proxy:               http.ProxyFromEnvironment,
		}
		c.ApplyTransport(c.tr)
	}
	return c.tr
}

// closeIdle drops pooled connections so the next request handshakes with
// the current client certificate. Callers hold c.mu.
func (c *Client) closeIdle() {
	if c.tr != nil {
		c.tr.CloseIdleConnections()
	}
}

func (c *Client) url(p string) (string, error) {
	base := c.baseLocked()
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", apiv1.Errorf(apiv1.CodeInvalidArgument, "controller_url must be an https URL of the controller node listener, got %q", base)
	}
	return strings.TrimSuffix(u.String(), "/") + p, nil
}

// call sends a JSON request and decodes a JSON response or a typed error.
// Transport failures come back as unavailable.
func (c *Client) call(ctx context.Context, method, p string, body, out any) (int, error) {
	return c.callAs(ctx, method, p, apiv1.SchemaEnrollment, body, out)
}

// callAs is call decoding a response of schema.
func (c *Client) callAs(ctx context.Context, method, p, schema string, body, out any) (int, error) {
	c.mu.Lock()
	u, err := c.url(p)
	base := c.baseLocked()
	c.mu.Unlock()
	if err != nil {
		return 0, err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Transport: c.transport()}).Do(req)
	if err != nil {
		if ctx.Err() == nil {
			c.ControllerUnreachable(base)
		}
		return 0, apiv1.Wrap(apiv1.CodeUnavailable, err, "controller unreachable")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, apiv1.Wrap(apiv1.CodeUnavailable, err, "read controller response")
	}
	if resp.StatusCode >= 300 {
		var env apiv1.ErrorEnvelope
		if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code != "" {
			return resp.StatusCode, env.Error
		}
		return resp.StatusCode, apiv1.Errorf(apiv1.CodeUnavailable, "controller answered HTTP %d", resp.StatusCode)
	}
	if err := apiv1.Decode(data, schema, out); err != nil {
		return resp.StatusCode, err
	}
	return resp.StatusCode, nil
}

// EnrollInfo describes this node for the enrollment request.
type EnrollInfo struct {
	Hostname string
	Name     string
	Platform apiv1.Platform
	Roles    []apiv1.Role
	Version  string
}

// Enroll presents the invitation token and this node's key. A node key left
// from an interrupted attempt is reused, so retrying the same token after a
// lost response returns the same node. An existing enrollment is refused
// unless it was revoked (then a fresh key is generated).
func (c *Client) Enroll(ctx context.Context, token string, info EnrollInfo) (apiv1.Enrollment, error) {
	return c.enroll(ctx, token, info, false)
}

// EnrollReverse is Enroll over connections the controller opened (card
// PD1, reach.Enroller): every request uses them, and the stored state is
// marked ControllerDialed so the node keeps to them afterwards.
func (c *Client) EnrollReverse(ctx context.Context, token string, info EnrollInfo) (apiv1.Enrollment, error) {
	if c.Reverse == nil {
		return apiv1.Enrollment{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "no control listener")
	}
	c.reverseHold.Add(1)
	defer c.reverseHold.Add(-1)
	return c.enroll(ctx, token, info, true)
}

func (c *Client) enroll(ctx context.Context, token string, info EnrollInfo, controllerDialed bool) (apiv1.Enrollment, error) {
	tok, err := ParseToken(token)
	if err != nil {
		return apiv1.Enrollment{}, err
	}
	c.mu.Lock()
	if err := c.ensureLoaded(); err != nil {
		c.mu.Unlock()
		return apiv1.Enrollment{}, err
	}
	st := c.state
	c.mu.Unlock()
	if st != nil {
		if st.Membership != apiv1.MembershipRevoked && st.Membership != apiv1.MembershipDecommissioned {
			return apiv1.Enrollment{}, apiv1.Errorf(apiv1.CodeAlreadyExists,
				"this host is already enrolled as %s (%s); use --force to discard that identity", st.NodeID, st.Membership).
				WithDetail("node_id", st.NodeID)
		}
		c.Logger.Info("discarding revoked node identity before enrolling again", "node_id", st.NodeID)
		if err := c.Reset(); err != nil {
			return apiv1.Enrollment{}, err
		}
	}
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return apiv1.Enrollment{}, err
	}
	c.mu.Lock()
	if c.key == nil {
		k, pemKey, err := newKey()
		if err == nil {
			err = writeFileAtomic(c.path(keyFile), pemKey, 0o600)
		}
		if err == nil {
			err = c.setKeyLocked(k)
		}
		if err != nil {
			c.mu.Unlock()
			return apiv1.Enrollment{}, err
		}
	}
	c.firstPin = tok.CAPin
	c.closeIdle()
	c.mu.Unlock()

	req := apiv1.EnrollRequest{
		Schema: apiv1.SchemaEnrollRequest, Token: token, Hostname: info.Hostname, Name: info.Name,
		Platform: info.Platform, Roles: info.Roles, Version: info.Version,
	}
	var e apiv1.Enrollment
	if _, err := c.call(ctx, http.MethodPost, "/node/v1/enroll", req, &e); err != nil {
		return apiv1.Enrollment{}, err
	}
	ca, err := parseCertPEM([]byte(e.CA))
	if err != nil {
		return apiv1.Enrollment{}, apiv1.Wrap(apiv1.CodeInternal, err, "controller sent an invalid CA certificate")
	}
	if pin, _ := Fingerprint(ca.PublicKey); pin != tok.CAPin {
		return apiv1.Enrollment{}, apiv1.NewError(apiv1.CodePermissionDenied, "controller CA does not match the invitation")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if fp, _ := Fingerprint(c.key.Public()); fp != e.Fingerprint {
		return apiv1.Enrollment{}, apiv1.NewError(apiv1.CodeInternal, "controller recorded a different key fingerprint")
	}
	if err := writeFileAtomic(c.path(caFile), certPEMBytes(ca), 0o644); err != nil {
		return apiv1.Enrollment{}, err
	}
	c.ca = ca
	base := c.ControllerURL
	c.state = &State{NodeID: e.NodeID, ControllerURL: base, CAPin: tok.CAPin, ControllerDialed: controllerDialed}
	if err := c.applyLocked(e); err != nil {
		return apiv1.Enrollment{}, err
	}
	return e, nil
}

func certPEMBytes(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

// applyLocked records a status answer: membership, and a newly issued
// certificate after checking it belongs to our key and chains to the CA.
func (c *Client) applyLocked(e apiv1.Enrollment) error {
	if e.NodeID != c.state.NodeID {
		return apiv1.Errorf(apiv1.CodeInternal, "controller answered for node %s, expected %s", e.NodeID, c.state.NodeID)
	}
	if e.Certificate != "" {
		cert, err := parseCertPEM([]byte(e.Certificate))
		if err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "controller sent an invalid certificate")
		}
		if !samePublicKey(cert.PublicKey, c.key.Public()) {
			return apiv1.NewError(apiv1.CodeInternal, "issued certificate is not for this node's key")
		}
		roots := x509.NewCertPool()
		roots.AddCert(c.ca)
		if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: c.now(),
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "issued certificate does not verify")
		}
		if err := writeFileAtomic(c.path(certFile), certPEMBytes(cert), 0o644); err != nil {
			return err
		}
		c.cert = &tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: c.key, Leaf: cert}
		c.closeIdle()
	}
	switch e.Membership {
	case apiv1.MembershipRevoked, apiv1.MembershipDecommissioned:
		if c.cert != nil {
			c.cert = nil
			_ = os.Remove(c.path(certFile))
			c.closeIdle()
		}
	}
	c.state.Fingerprint, c.state.Membership, c.state.Delivery = e.Fingerprint, e.Membership, e.Delivery
	c.state.UpdatedAt = c.now().UTC()
	b, _ := json.MarshalIndent(c.state, "", "  ")
	return writeFileAtomic(c.path(stateFile), append(b, '\n'), 0o600)
}

// Refresh asks the controller for this node's status; once approved it
// returns (and stores) the certificate.
func (c *Client) Refresh(ctx context.Context) (apiv1.Enrollment, error) {
	if _, ok := c.State(); !ok {
		return apiv1.Enrollment{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "node is not enrolled")
	}
	var e apiv1.Enrollment
	if _, err := c.call(ctx, http.MethodGet, "/node/v1/enrollment", nil, &e); err != nil {
		return e, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return e, c.applyLocked(e)
}

// Rotate replaces the node key and certificate. The new key is written
// first (node.key.next) and reused on retry, so a lost response or crash
// never leaves the controller and node disagreeing for long: the next
// rotation or status call converges.
func (c *Client) Rotate(ctx context.Context) error {
	c.mu.Lock()
	if c.state == nil || c.cert == nil {
		c.mu.Unlock()
		return apiv1.NewError(apiv1.CodeFailedPrecondition, "rotation needs an issued certificate")
	}
	next, err := c.nextKeyLocked()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "eridian-node"}}, next)
	if err != nil {
		return err
	}
	req := apiv1.CertRequest{Schema: apiv1.SchemaCertRequest, CSR: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}))}
	var e apiv1.Enrollment
	if _, err := c.call(ctx, http.MethodPost, "/node/v1/certificate", req, &e); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.promoteNextLocked(next); err != nil {
		return err
	}
	return c.applyLocked(e)
}

func (c *Client) nextKeyLocked() (crypto.Signer, error) {
	if b, err := os.ReadFile(c.path(nextKeyFile)); err == nil {
		if k, err := parseKeyPEM(b); err == nil {
			return k, nil
		}
	}
	k, pemKey, err := newKey()
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(c.path(nextKeyFile), pemKey, 0o600); err != nil {
		return nil, err
	}
	return k, nil
}

// promoteNextLocked makes node.key.next the node key. The old certificate
// is dropped with it; the caller stores the new one.
func (c *Client) promoteNextLocked(next crypto.Signer) error {
	if err := os.Rename(c.path(nextKeyFile), c.path(keyFile)); err != nil {
		return err
	}
	_ = os.Remove(c.path(certFile))
	c.cert = nil
	c.closeIdle()
	return c.setKeyLocked(next)
}

// recoverRotation handles a controller that already switched to our
// pending key while we still use the old one (response lost after the
// grace period): adopt node.key.next and ask for its certificate.
func (c *Client) recoverRotation(ctx context.Context) (bool, error) {
	c.mu.Lock()
	b, err := os.ReadFile(c.path(nextKeyFile))
	if err != nil {
		c.mu.Unlock()
		return false, nil
	}
	next, err := parseKeyPEM(b)
	if err == nil {
		err = c.promoteNextLocked(next)
	}
	c.mu.Unlock()
	if err != nil {
		return false, err
	}
	c.Logger.Warn("adopting pending rotation key after the controller switched to it")
	_, err = c.Refresh(ctx)
	return true, err
}

// Run keeps the identity current until ctx ends. It never returns an error
// for controller problems: an unreachable or rejecting controller is logged
// and retried with bounded backoff, so the node's other services keep
// running.
func (c *Client) Run(ctx context.Context) error {
	pending, status, maxBackoff, idle := c.PendingPoll, c.StatusPoll, c.MaxBackoff, c.IdlePoll
	if pending <= 0 {
		pending = 15 * time.Second
	}
	if status <= 0 {
		status = 5 * time.Minute
	}
	if maxBackoff <= 0 {
		maxBackoff = time.Minute
	}
	if idle <= 0 {
		idle = 30 * time.Second
	}
	var (
		backoff     time.Duration
		said        string
		lastRefresh time.Time
	)
	once := func(key, msg string, level slog.Level, args ...any) {
		if said != key {
			said = key
			c.Logger.Log(ctx, level, msg, args...)
		}
	}
	fail := func(err error) time.Duration {
		backoff = min(max(backoff*2, time.Second), maxBackoff)
		c.Logger.Warn("enrollment check failed; retrying", "err", err, "retry_in", backoff.String())
		return backoff/2 + time.Duration(mrand.Int64N(int64(backoff/2)+1))
	}
	for {
		var wait time.Duration
		c.mu.Lock()
		reload := c.state == nil || c.state.Membership == apiv1.MembershipRevoked || c.state.Membership == apiv1.MembershipDecommissioned
		var err error
		if reload {
			err = c.loadLocked()
		}
		st := c.state
		cert := c.cert
		c.mu.Unlock()
		if cert != nil && !c.now().Before(cert.Leaf.NotAfter) {
			// Expired (node was offline too long): the next status call
			// presents the bare key and gets a fresh certificate.
			cert = nil
		}
		switch {
		case err != nil:
			c.Logger.Error("node identity unreadable", "dir", c.Dir, "err", err)
			wait = idle
		case st == nil:
			once("unenrolled", "node is not enrolled; run `eridian enroll --token <invitation token>` on this host", slog.LevelWarn)
			wait = idle
		case st.Membership == apiv1.MembershipRevoked || st.Membership == apiv1.MembershipDecommissioned:
			once("revoked", "node identity was revoked by the controller; enroll again with a new invitation", slog.LevelError,
				"node_id", st.NodeID, "membership", st.Membership)
			wait = idle
		case cert == nil || st.Membership != apiv1.MembershipApproved || c.now().Sub(lastRefresh) >= status:
			e, err := c.Refresh(ctx)
			if code := apiv1.CodeOf(err); code == apiv1.CodePermissionDenied {
				if ok, rerr := c.recoverRotation(ctx); ok {
					err = rerr
				}
			}
			if err != nil {
				wait = fail(err)
				break
			}
			backoff, lastRefresh = 0, c.now()
			switch e.Membership {
			case apiv1.MembershipPending:
				once("pending", "awaiting operator approval; confirm this fingerprint in the console", slog.LevelInfo,
					"node_id", e.NodeID, "fingerprint", e.Fingerprint)
				wait = pending
			case apiv1.MembershipApproved:
				if e.Certificate != "" {
					c.Logger.Info("node certificate issued", "node_id", e.NodeID, "not_after", e.NotAfter, "delivery", e.Delivery)
				}
				said = ""
				wait = 0
				if c.Certificate() == nil {
					wait = pending
				}
			}
		case !c.now().Before(renewAfter(cert.Leaf)):
			if err := c.Rotate(ctx); err != nil {
				lastRefresh = time.Time{} // re-check status (revoked?) before retrying
				wait = fail(err)
				break
			}
			backoff = 0
			c.Logger.Info("node certificate rotated", "node_id", st.NodeID, "not_after", c.Certificate().NotAfter)
		default:
			wait = min(status-c.now().Sub(lastRefresh), renewAfter(cert.Leaf).Sub(c.now()))
		}
		if wait <= 0 {
			wait = 10 * time.Millisecond
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			c.mu.Lock()
			c.closeIdle()
			c.mu.Unlock()
			return nil
		case <-t.C:
		}
	}
}
