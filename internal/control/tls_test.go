package control

import (
	"crypto/tls"
	"net"

	"meridian/internal/enroll"
)

func tlsListener(ln net.Listener, en *enroll.Service) net.Listener {
	return tls.NewListener(ln, en.ServerTLSConfig())
}

// tlsAnonymous connects without a client certificate.
func tlsAnonymous() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}
}
