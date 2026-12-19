package enroll

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"time"

	apiv1 "eridian/api/v1"
)

// ControllerName is the only DNS name in the controller's node-listener
// certificate. Agents verify the controller against the cluster CA and this
// name, not against the hostname in controller_url, so the controller can be
// reached under any address (IP, load balancer, NAT) without reissuing.
// The value is carried by every issued controller certificate and checked by
// nodes, so it stays stable across releases.
const ControllerName = "eridian-controller"

// CA file names inside Options.CADir.
const (
	CAKeyFile  = "ca.key"
	CACertFile = "ca.crt"
)

const (
	caValidity = 20 * 365 * 24 * time.Hour
	// clockSkew backdates NotBefore so nodes with slightly slow clocks
	// accept fresh certificates.
	clockSkew = 5 * time.Minute
)

// Fingerprint returns "sha256:<hex>" of the DER SubjectPublicKeyInfo of pub.
// It is the node identity shown to operators (api/v1.NodeIdentity) and the
// CA pin embedded in invitation tokens.
func Fingerprint(pub crypto.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", apiv1.Wrap(apiv1.CodeInvalidArgument, err, "unsupported public key")
	}
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// CA is the cluster certificate authority. Its key never leaves the
// controller's data directory.
type CA struct {
	Cert *x509.Certificate
	key  crypto.Signer
	pem  []byte
	pin  string
}

// PEM returns the CA certificate in PEM form.
func (c *CA) PEM() []byte { return c.pem }

// Pin returns the CA public-key fingerprint ("sha256:<hex>").
func (c *CA) Pin() string { return c.pin }

// Public and Sign make the CA a crypto.Signer for controller-issued
// tokens nodes verify against their pinned CA (route traces, card 17).
// The key itself never leaves this type.
func (c *CA) Public() crypto.PublicKey { return c.key.Public() }

// Sign signs digest with the CA key.
func (c *CA) Sign(r io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	return c.key.Sign(r, digest, opts)
}

// DeriveKey returns a 32-byte secret bound to the CA private key and label
// (HKDF-SHA256 over the PKCS#8 key). The controller encrypts TLS private
// keys at rest with it (card 27), so they are readable exactly where the CA
// key is: backups keep the CA key passphrase-protected.
func (c *CA) DeriveKey(label string) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(c.key)
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, der, nil, "eridian "+label, 32)
}

// Pool returns a pool holding only the CA certificate.
func (c *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c.Cert)
	return p
}

// LoadOrCreateCA loads the CA from dir, creating a new one when neither
// file exists. A half-present CA is an error: silently replacing it would
// strand every enrolled node.
func LoadOrCreateCA(dir string, now time.Time) (*CA, error) {
	keyPath, certPath := filepath.Join(dir, CAKeyFile), filepath.Join(dir, CACertFile)
	keyPEM, kerr := os.ReadFile(keyPath)
	certPEM, cerr := os.ReadFile(certPath)
	switch {
	case kerr == nil && cerr == nil:
		return parseCA(keyPEM, certPEM)
	case errors.Is(kerr, os.ErrNotExist) && errors.Is(cerr, os.ErrNotExist):
	case kerr != nil && !errors.Is(kerr, os.ErrNotExist):
		return nil, fmt.Errorf("read cluster CA key: %w", kerr)
	case cerr != nil && !errors.Is(cerr, os.ErrNotExist):
		return nil, fmt.Errorf("read cluster CA certificate: %w", cerr)
	default:
		return nil, fmt.Errorf("cluster CA in %s is incomplete (need both %s and %s); restore it from backup", dir, CAKeyFile, CACertFile)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "Eridian cluster CA", Organization: []string{"Eridian"}},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, err
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// Certificate first: a crash between the writes leaves only the public
	// half, which the next start reports instead of overwriting.
	if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return nil, err
	}
	return parseCA(keyPEM, certPEM)
}

// LoadCA loads an existing cluster CA from dir and never creates one. When
// neither file exists the error wraps os.ErrNotExist.
func LoadCA(dir string) (*CA, error) {
	keyPEM, kerr := os.ReadFile(filepath.Join(dir, CAKeyFile))
	certPEM, cerr := os.ReadFile(filepath.Join(dir, CACertFile))
	switch {
	case kerr == nil && cerr == nil:
		return parseCA(keyPEM, certPEM)
	case errors.Is(kerr, os.ErrNotExist) && errors.Is(cerr, os.ErrNotExist):
		return nil, fmt.Errorf("no cluster CA in %s: %w", dir, os.ErrNotExist)
	case kerr != nil && !errors.Is(kerr, os.ErrNotExist):
		return nil, fmt.Errorf("read cluster CA key: %w", kerr)
	case cerr != nil && !errors.Is(cerr, os.ErrNotExist):
		return nil, fmt.Errorf("read cluster CA certificate: %w", cerr)
	}
	return nil, fmt.Errorf("cluster CA in %s is incomplete (need both %s and %s)", dir, CAKeyFile, CACertFile)
}

// ParseCA parses a CA key and certificate (PEM) and checks they match.
func ParseCA(keyPEM, certPEM []byte) (*CA, error) { return parseCA(keyPEM, certPEM) }

// ParseCertificatePEM parses one PEM certificate.
func ParseCertificatePEM(b []byte) (*x509.Certificate, error) { return parseCertPEM(b) }

func parseCA(keyPEM, certPEM []byte) (*CA, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("cluster CA certificate: %w", err)
	}
	key, err := parseKeyPEM(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("cluster CA key: %w", err)
	}
	if !samePublicKey(cert.PublicKey, key.Public()) {
		return nil, errors.New("cluster CA key does not match its certificate")
	}
	if !cert.IsCA {
		return nil, errors.New("cluster CA certificate is not a CA")
	}
	pin, err := Fingerprint(cert.PublicKey)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), pin: pin}, nil
}

// issue signs a certificate for pub. Node certificates carry only
// ClientAuth; the controller's carries ServerAuth and ControllerName.
func (c *CA) issue(pub crypto.PublicKey, cn string, server bool, now time.Time, ttl time.Duration) (*x509.Certificate, error) {
	tmpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: cn, Organization: []string{"Eridian"}},
		NotBefore:    now.Add(-clockSkew),
		NotAfter:     now.Add(ttl),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if server {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.DNSNames = []string{ControllerName}
	}
	if tmpl.NotAfter.After(c.Cert.NotAfter) {
		tmpl.NotAfter = c.Cert.NotAfter
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.Cert, pub, c.key)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "sign certificate")
	}
	return x509.ParseCertificate(der)
}

// randomSerial returns a positive 127-bit serial number.
func randomSerial() *big.Int {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("enroll: random source failed: " + err.Error())
	}
	b[0] &= 0x7f
	b[0] |= 0x01 // never zero, fixed length
	return new(big.Int).SetBytes(b)
}

func serialHex(c *x509.Certificate) string { return hex.EncodeToString(c.SerialNumber.Bytes()) }

func certPEM(c *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
}

func parseCertPEM(b []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(blk.Bytes)
}

func parseKeyPEM(b []byte) (crypto.Signer, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PRIVATE KEY" {
		return nil, errors.New("no PEM PKCS#8 private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, errors.New("unsupported private key type")
	}
	return s, nil
}

func samePublicKey(a, b crypto.PublicKey) bool {
	da, err1 := x509.MarshalPKIXPublicKey(a)
	db, err2 := x509.MarshalPKIXPublicKey(b)
	return err1 == nil && err2 == nil && bytes.Equal(da, db)
}

// writeFileAtomic writes data to a temp file in the same directory, syncs
// it and renames it over path.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(perm); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
