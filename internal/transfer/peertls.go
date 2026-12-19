package transfer

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	apiv1 "meridian/api/v1"
)

// Credentials is the node identity peers authenticate with
// (enroll.Client.PeerCredentials): the CA-issued node certificate, the
// pinned cluster CA and the node ID. ok is false until the node is
// approved and holds a certificate.
type Credentials interface {
	PeerCredentials() (cert *tls.Certificate, ca *x509.Certificate, nodeID string, ok bool)
}

var errNoCredentials = errors.New("node has no certificate yet")

// verifyPeer checks that leaf was issued by ca to a node (CN = node ID,
// client-auth certificate as issued at enrollment) and returns the node
// ID. want, when set, must match.
func verifyPeer(certs []*x509.Certificate, ca *x509.Certificate, want string, now time.Time) (string, error) {
	if len(certs) == 0 {
		return "", errors.New("peer sent no certificate")
	}
	if ca == nil {
		return "", errNoCredentials
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	leaf := certs[0]
	// Node certificates carry ClientAuth only (enrollment); both ends of a
	// peer connection present one.
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return "", fmt.Errorf("peer certificate rejected: %w", err)
	}
	id := leaf.Subject.CommonName
	if apiv1.ValidateID(id, apiv1.PrefixNode) != nil {
		return "", fmt.Errorf("peer certificate does not name a node (CN %q)", id)
	}
	if want != "" && id != want {
		return "", fmt.Errorf("peer certificate is for %s, expected %s", id, want)
	}
	return id, nil
}

// VerifyPeer checks a peer's certificate chain like the peer endpoints do
// (cluster CA, client-auth node certificate) and returns its node ID; want,
// when set, must match. Used by other peer-listener features (card 13).
func VerifyPeer(certs []*x509.Certificate, ca *x509.Certificate, want string, now time.Time) (string, error) {
	return verifyPeer(certs, ca, want, now)
}

// ClientTLS is the client configuration for calling peer node want: it
// presents this node's certificate and accepts only want's.
func ClientTLS(c Credentials, want string, now func() time.Time) *tls.Config {
	return clientTLS(c, want, now)
}

// ServerTLS returns the peer listener's TLS configuration: it presents the
// node certificate and requests (does not require) a client certificate,
// so /healthz stays reachable; /peer/v1 handlers require a verified one.
func ServerTLS(c Credentials) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequestClientCert,
		NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			cert, _, _, ok := c.PeerCredentials()
			if !ok {
				return nil, errNoCredentials
			}
			return cert, nil
		},
	}
}

// clientTLS returns a client configuration that presents this node's
// certificate and accepts only peer node want, issued by the cluster CA.
func clientTLS(c Credentials, want string, now func() time.Time) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		// Peers are identified by node ID in the CA-issued certificate,
		// not by the address's host name.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			_, ca, _, ok := c.PeerCredentials()
			if !ok {
				return errNoCredentials
			}
			_, err := verifyPeer(cs.PeerCertificates, ca, want, now())
			return err
		},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, _, _, ok := c.PeerCredentials()
			if !ok {
				return nil, errNoCredentials
			}
			return cert, nil
		},
	}
}
