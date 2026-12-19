package controller

import (
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net/http"
	"os"
	"time"

	"meridian/internal/certs"
	"meridian/internal/config"
	"meridian/internal/control"
	"meridian/internal/enroll"
)

// CertOptions wires the certificate service (card 27): writes rebuild
// snapshots, private keys are encrypted with a key derived from the
// cluster CA, issuance waits for edges to acknowledge challenges, and
// controller.acme (when set) enables managed certificates.
func CertOptions(cfg *config.Config, ctl *control.Service, en *enroll.Service, log *slog.Logger) certs.Options {
	lg := log.With("component", "certificates")
	opts := certs.Options{Logger: lg, Changed: ctl.Notify, Acks: ctl,
		Key: func() ([]byte, error) {
			ca, err := en.CA()
			if err != nil {
				return nil, err
			}
			return ca.DeriveKey(certs.KeyLabel)
		}}
	a := cfg.Controller.ACME
	if a == nil || !a.AcceptTerms {
		return opts
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if a.CAFile != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		pem, err := os.ReadFile(a.CAFile)
		if err != nil || !pool.AppendCertsFromPEM(pem) {
			lg.Error("controller.acme.ca_file unreadable or holds no certificates; managed certificates disabled", "file", a.CAFile, "err", err)
			return opts
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	opts.ACME = &certs.ACME{DirectoryURL: a.DirectoryURL, Email: a.Email,
		HTTPClient: &http.Client{Transport: tr, Timeout: 60 * time.Second}}
	return opts
}
