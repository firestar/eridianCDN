package publish

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	apiv1 "meridian/api/v1"
)

// CertFile is a PEM certificate chain and its private key on disk
// (edge.certificates).
type CertFile struct {
	CertFile string
	KeyFile  string
}

// ErrNoCertificate fails a TLS handshake whose server name no certificate
// covers (including handshakes without SNI): the edge never answers with a
// certificate for another domain.
var ErrNoCertificate = errors.New("no certificate for the requested server name")

// errNoHTTP3 refuses QUIC handshakes for names without an http3 service.
var errNoHTTP3 = errors.New("HTTP/3 is not enabled for the requested server name")

// fileReload bounds how often local certificate files are checked for
// changes (renewed by an external tool).
const fileReload = 10 * time.Second

// EdgeTLS selects the edge's certificate and protocols per SNI name (card
// 27). Certificates come from the snapshot (managed and imported
// certificates of the services delivered here, NodeCertificate) and from
// local edge.certificates files, which are re-read when they change; a
// file that stops loading keeps its last good certificate. For a name it
// prefers, in order: a snapshot certificate a service for that name
// references, any snapshot certificate, a local file — each first among
// those currently valid, else the first covering one. ALPN offers h2 only
// when an https service for the name enables http2; the QUIC listener
// accepts only names with an http3 service.
type EdgeTLS struct {
	Snapshots Snapshots // nil: local files only
	Files     []CertFile
	// Names, when set, replaces the services as the source of which SNI
	// names are accepted (card 13b, lookup HTTPS): ok false refuses the
	// handshake, certIDs are the snapshot certificates preferred for the
	// name. ALPN is then HTTP/1.1 only.
	Names func(name string) (certIDs []string, ok bool)
	Now   func() time.Time
	Log   *slog.Logger

	mu        sync.Mutex
	parsed    map[string]*tls.Certificate // snapshot certificates by fingerprint
	files     []fileCert
	lastCheck time.Time
}

type fileCert struct {
	CertFile
	certMod, keyMod time.Time
	cert            *tls.Certificate
}

func (t *EdgeTLS) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *EdgeTLS) log() *slog.Logger {
	if t.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return t.Log
}

func loadPair(cf CertFile) (*tls.Certificate, error) {
	c, err := tls.LoadX509KeyPair(cf.CertFile, cf.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("certificate %s: %w", cf.CertFile, err)
	}
	return withLeaf(&c, cf.CertFile)
}

func withLeaf(c *tls.Certificate, what string) (*tls.Certificate, error) {
	if c.Leaf == nil {
		leaf, err := x509.ParseCertificate(c.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("certificate %s: %w", what, err)
		}
		c.Leaf = leaf
	}
	if len(c.Leaf.DNSNames) == 0 {
		return nil, fmt.Errorf("certificate %s has no DNS names", what)
	}
	return c, nil
}

func modTimes(cf CertFile) (time.Time, time.Time) {
	var a, b time.Time
	if fi, err := os.Stat(cf.CertFile); err == nil {
		a = fi.ModTime()
	}
	if fi, err := os.Stat(cf.KeyFile); err == nil {
		b = fi.ModTime()
	}
	return a, b
}

// Load reads the local certificate files; any that fails is an error
// (configuration problem at start).
func (t *EdgeTLS) Load() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.files = t.files[:0]
	for _, cf := range t.Files {
		cm, km := modTimes(cf)
		c, err := loadPair(cf)
		if err != nil {
			return err
		}
		t.files = append(t.files, fileCert{CertFile: cf, certMod: cm, keyMod: km, cert: c})
	}
	t.lastCheck = t.now()
	return nil
}

// reloadLocked re-reads changed files at most every fileReload.
func (t *EdgeTLS) reloadLocked() {
	now := t.now()
	if now.Sub(t.lastCheck) < fileReload && !now.Before(t.lastCheck) {
		return
	}
	t.lastCheck = now
	for i := range t.files {
		f := &t.files[i]
		cm, km := modTimes(f.CertFile)
		if cm.Equal(f.certMod) && km.Equal(f.keyMod) {
			continue
		}
		c, err := loadPair(f.CertFile)
		if err != nil {
			// Half-written renewal or bad file: keep serving the last good
			// certificate and retry at the next check.
			t.log().Warn("certificate file changed but does not load; keeping the previous certificate", "file", f.CertFile.CertFile, "err", err)
			continue
		}
		f.cert, f.certMod, f.keyMod = c, cm, km
		t.log().Info("certificate file reloaded", "file", f.CertFile.CertFile, "not_after", c.Leaf.NotAfter)
	}
}

// hostInfo is what the snapshot says about one SNI name.
type hostInfo struct {
	certIDs      []string // referenced by services for the name
	http2, http3 bool
	refused      bool // Names rejected the name
	snapCerts    map[string]apiv1.NodeCertificate
	snapOrder    []string
}

func (t *EdgeTLS) host(name string) hostInfo {
	var h hostInfo
	if t.Names != nil {
		ids, ok := t.Names(name)
		if !ok {
			h.refused = true
			return h
		}
		h.certIDs = ids
	}
	if t.Snapshots == nil {
		return h
	}
	snap, ok := t.Snapshots.Snapshot()
	if !ok {
		return h
	}
	h.snapCerts = map[string]apiv1.NodeCertificate{}
	for _, c := range snap.Certificates {
		h.snapCerts[c.CertificateID] = c
		h.snapOrder = append(h.snapOrder, c.CertificateID)
	}
	if t.Names != nil {
		return h
	}
	for _, sv := range snap.Services {
		if !sv.Binds(apiv1.ListenerHTTPS) || !servesHost(&sv, name) {
			continue
		}
		if sv.TLS != nil {
			h.http2 = h.http2 || sv.TLS.HTTP2
			h.http3 = h.http3 || sv.TLS.HTTP3
			if sv.TLS.CertificateID != "" {
				h.certIDs = append(h.certIDs, sv.TLS.CertificateID)
			}
		}
	}
	return h
}

func servesHost(sv *apiv1.NodeService, name string) bool {
	for _, d := range sv.Domains {
		if d == name {
			return true
		}
	}
	for _, d := range sv.EdgeHosts {
		if d == name {
			return true
		}
	}
	return false
}

// parsedLocked returns the parsed snapshot certificate (cached by
// fingerprint).
func (t *EdgeTLS) parsedLocked(c apiv1.NodeCertificate) *tls.Certificate {
	if t.parsed == nil {
		t.parsed = map[string]*tls.Certificate{}
	}
	if p, ok := t.parsed[c.Fingerprint]; ok {
		return p
	}
	pair, err := tls.X509KeyPair([]byte(c.CertificatePEM), []byte(c.PrivateKeyPEM))
	var p *tls.Certificate
	if err == nil {
		p, err = withLeaf(&pair, c.CertificateID)
	}
	if err != nil {
		t.log().Error("delivered certificate does not load; not used", "certificate", c.CertificateID, "version", c.Version, "err", err)
		p = nil
	}
	t.parsed[c.Fingerprint] = p
	if len(t.parsed) > 4096 {
		t.parsed = map[string]*tls.Certificate{c.Fingerprint: p}
	}
	return p
}

// certificate picks the certificate for name and reports the protocols.
func (t *EdgeTLS) certificate(name string) (*tls.Certificate, hostInfo) {
	h := t.host(name)
	if h.refused {
		return nil, h
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reloadLocked()
	var cands []*tls.Certificate
	seen := map[string]bool{}
	add := func(id string) {
		if c, ok := h.snapCerts[id]; ok && !seen[id] {
			seen[id] = true
			if p := t.parsedLocked(c); p != nil {
				cands = append(cands, p)
			}
		}
	}
	for _, id := range h.certIDs {
		add(id)
	}
	for _, id := range h.snapOrder {
		add(id)
	}
	for _, f := range t.files {
		cands = append(cands, f.cert)
	}
	now := t.now()
	var fallback *tls.Certificate
	for _, c := range cands {
		if !apiv1.CertificateCovers(c.Leaf.DNSNames, name) {
			continue
		}
		if !now.Before(c.Leaf.NotBefore) && now.Before(c.Leaf.NotAfter) {
			return c, h
		}
		if fallback == nil {
			fallback = c
		}
	}
	return fallback, h
}

// ServerConfig is the HTTPS (TCP) listener configuration: TLS 1.2+, the
// certificate and ALPN chosen per SNI name.
func (t *EdgeTLS) ServerConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			name := apiv1.NormalizeDomain(hello.ServerName)
			if name == "" {
				return nil, ErrNoCertificate
			}
			c, h := t.certificate(name)
			if c == nil {
				return nil, ErrNoCertificate
			}
			protos := []string{"http/1.1"}
			if h.http2 {
				protos = []string{"h2", "http/1.1"}
			}
			return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*c}, NextProtos: protos}, nil
		},
	}
}

// QUICConfig is the HTTP/3 listener configuration: TLS 1.3, ALPN h3, only
// for names an http3 service is bound to.
func (t *EdgeTLS) QUICConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{"h3"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			name := apiv1.NormalizeDomain(hello.ServerName)
			if name == "" {
				return nil, ErrNoCertificate
			}
			c, h := t.certificate(name)
			if !h.http3 {
				return nil, errNoHTTP3
			}
			if c == nil {
				return nil, ErrNoCertificate
			}
			return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{*c}, NextProtos: []string{"h3"}}, nil
		},
	}
}

// TLSConfig loads local files and returns a server configuration (TLS
// 1.2+, HTTP/1.1) that picks the certificate covering the SNI name: an
// exact DNS name, or a one-label wildcard ("*.example.com").
func TLSConfig(files []CertFile) (*tls.Config, error) {
	if len(files) == 0 {
		return nil, errors.New("no certificates configured")
	}
	t := &EdgeTLS{Files: files}
	if err := t.Load(); err != nil {
		return nil, err
	}
	return t.ServerConfig(), nil
}

func covers(names []string, host string) bool { return apiv1.CertificateCovers(names, host) }
