package routing

import (
	"crypto/tls"

	"meridian/internal/publish"
)

// ServerTLS loads the lookup HTTPS listener configuration (card 13b,
// lookup.tls_listen): TLS 1.2+, HTTP/1.1, accepted only for SNI names
// that are zone hostnames of https routes (TLSNames). The certificate is
// the route's delivered certificate (NodeRoute.certificate_id, card 27)
// when it covers the name, else another delivered or local one (files,
// re-read when they change) that does. Handshakes without SNI, for other
// names or without a covering certificate fail (publish.ErrNoCertificate):
// a lookup never presents a certificate for a name it does not route. A
// local file that does not load is an error.
func (l *Lookup) ServerTLS(files []publish.CertFile) (*tls.Config, error) {
	l.init()
	et := &publish.EdgeTLS{Snapshots: l.Snapshots, Files: files, Names: l.TLSNames, Now: l.Now, Log: l.Log.With("component", "lookup_tls")}
	if err := et.Load(); err != nil {
		return nil, err
	}
	return et.ServerConfig(), nil
}
