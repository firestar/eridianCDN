package certs

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"slices"
	"time"

	apiv1 "meridian/api/v1"
)

// maxChain bounds the certificates in one chain.
const maxChain = 10

// material is a validated certificate chain with its private key, in
// normalized PEM (chain: CERTIFICATE blocks, leaf first; key: PKCS#8).
type material struct {
	chainPEM string
	keyPEM   string
	leaf     *x509.Certificate
}

func invalid(field, format string, args ...any) error {
	return apiv1.Errorf(apiv1.CodeInvalidArgument, format, args...).WithField(field)
}

// parseMaterial checks a chain and key before they can become a version:
// PEM certificates only (leaf first, each signed by the next when
// intermediates are given), the key matches the leaf, the leaf has DNS
// names (host names or one-label wildcards), allows server
// authentication and is valid at now.
func parseMaterial(chainPEM, keyPEM []byte, now time.Time) (*material, error) {
	var (
		chain []*x509.Certificate
		out   bytes.Buffer
		rest  = chainPEM
	)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return nil, invalid("certificate_pem", "certificate_pem must hold only CERTIFICATE blocks, found %q", b.Type)
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, invalid("certificate_pem", "certificate %d does not parse: %v", len(chain)+1, err)
		}
		if chain = append(chain, c); len(chain) > maxChain {
			return nil, invalid("certificate_pem", "at most %d certificates in a chain", maxChain)
		}
		_ = pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: b.Bytes})
	}
	if len(chain) == 0 || len(bytes.TrimSpace(rest)) > 0 {
		return nil, invalid("certificate_pem", "certificate_pem must be PEM certificates (leaf first, then intermediates)")
	}
	for i := 0; i+1 < len(chain); i++ {
		if err := chain[i].CheckSignatureFrom(chain[i+1]); err != nil {
			return nil, invalid("certificate_pem", "certificate %d is not signed by certificate %d: put the leaf first, then its issuers", i+1, i+2)
		}
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, invalid("private_key_pem", "private_key_pem must be a PEM private key")
	}
	key, err := parseKey(kb)
	if err != nil {
		return nil, invalid("private_key_pem", "private key does not parse: %v", err)
	}
	if _, err := tls.X509KeyPair(out.Bytes(), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mustPKCS8(key)})); err != nil {
		return nil, invalid("private_key_pem", "private key does not match the certificate: %v", err)
	}
	leaf := chain[0]
	if len(leaf.DNSNames) == 0 {
		return nil, invalid("certificate_pem", "certificate has no DNS names (subjectAltName)")
	}
	for _, n := range leaf.DNSNames {
		if err := apiv1.ValidateCertName(apiv1.NormalizeDomain(n), true); err != nil {
			return nil, invalid("certificate_pem", "certificate name %q is not a host name or one-label wildcard", n)
		}
	}
	if len(leaf.ExtKeyUsage) > 0 && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny) {
		return nil, invalid("certificate_pem", "certificate does not allow TLS server authentication")
	}
	switch {
	case !now.Before(leaf.NotAfter):
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339)).WithField("certificate_pem")
	case now.Add(5 * time.Minute).Before(leaf.NotBefore):
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate is not valid before %s", leaf.NotBefore.UTC().Format(time.RFC3339)).WithField("certificate_pem")
	}
	return &material{chainPEM: out.String(), leaf: leaf,
		keyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mustPKCS8(key)}))}, nil
}

func parseKey(b *pem.Block) (crypto.Signer, error) {
	var (
		k   any
		err error
	)
	switch b.Type {
	case "PRIVATE KEY":
		k, err = x509.ParsePKCS8PrivateKey(b.Bytes)
	case "EC PRIVATE KEY":
		k, err = x509.ParseECPrivateKey(b.Bytes)
	case "RSA PRIVATE KEY":
		k, err = x509.ParsePKCS1PrivateKey(b.Bytes)
	default:
		return nil, fmt.Errorf("unsupported PEM type %q", b.Type)
	}
	if err != nil {
		return nil, err
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("unsupported key type %T", k)
	}
	return s, nil
}

func mustPKCS8(k crypto.Signer) []byte {
	b, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		panic(err) // parseKey only returns marshalable keys
	}
	return b
}

// Fingerprint is the lowercase hex SHA-256 of a DER certificate.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// renewAfter is when a managed certificate with this validity is renewed:
// a third of its lifetime before expiry, at most 30 days.
func renewAfter(notBefore, notAfter time.Time) time.Time {
	before := min(notAfter.Sub(notBefore)/3, 30*24*time.Hour)
	return notAfter.Add(-before)
}

// version describes m as version n installed at now.
func (m *material) version(n int, now time.Time, managed bool) *apiv1.CertificateVersion {
	names := make([]string, 0, len(m.leaf.DNSNames))
	for _, d := range m.leaf.DNSNames {
		names = append(names, apiv1.NormalizeDomain(d))
	}
	v := &apiv1.CertificateVersion{Version: n, Fingerprint: Fingerprint(m.leaf.Raw), Serial: hex.EncodeToString(m.leaf.SerialNumber.Bytes()),
		Issuer: issuerName(m.leaf), DNSNames: names, NotBefore: m.leaf.NotBefore.UTC(), NotAfter: m.leaf.NotAfter.UTC(), InstalledAt: now.UTC()}
	if managed {
		r := renewAfter(v.NotBefore, v.NotAfter)
		v.RenewAfter = &r
	}
	return v
}

func issuerName(c *x509.Certificate) string {
	if c.Issuer.CommonName != "" {
		return truncate(c.Issuer.CommonName, 128)
	}
	return truncate(c.Issuer.String(), 128)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
