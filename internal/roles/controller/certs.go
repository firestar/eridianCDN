package controller

import (
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"eridian/internal/certs"
	"eridian/internal/config"
	"eridian/internal/control"
	"eridian/internal/enroll"
)

// caWait bounds how long certificate key decryption waits for the cluster
// CA at startup.
const caWait = 30 * time.Second

// CertOptions wires the certificate service (card 27): writes rebuild
// snapshots, private keys are encrypted with a key derived from the
// cluster CA, issuance waits for edges to acknowledge challenges, and
// controller.acme (when set) enables managed certificates. With live
// (card ST2: clustersettings.Service.ACME) the ACME settings are read on
// every use, so changes apply without a restart.
func CertOptions(cfg *config.Config, ctl *control.Service, en *enroll.Service, log *slog.Logger, live ...func() *config.ACME) certs.Options {
	lg := log.With("component", "certificates")
	opts := certs.Options{Logger: lg, Changed: ctl.Notify, Acks: ctl,
		Key: func() ([]byte, error) {
			// The first snapshot is built while the cluster CA may still be
			// loading. Wait for it (bounded) rather than building edge
			// snapshots without their certificates: edges would drop them
			// and refuse every TLS handshake until the next rebuild.
			select {
			case <-en.Ready():
			case <-time.After(caWait):
			}
			ca, err := en.CA()
			if err != nil {
				return nil, err
			}
			return ca.DeriveKey(certs.KeyLabel)
		}}
	if len(live) > 0 && live[0] != nil {
		opts.LiveACME = liveACME(live[0], lg)
		return opts
	}
	opts.ACME = ACMEFrom(cfg.Controller.ACME, lg)
	return opts
}

// ACMEFrom builds the certificate service's ACME settings; nil when ACME
// is off, the terms are not accepted or the extra roots are unusable.
func ACMEFrom(a *config.ACME, lg *slog.Logger) *certs.ACME {
	if a == nil || !a.AcceptTerms || a.DirectoryURL == "" {
		return nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	pemData := []byte(a.CAPEM)
	if len(pemData) == 0 && a.CAFile != "" {
		var err error
		if pemData, err = os.ReadFile(a.CAFile); err != nil {
			lg.Error("controller.acme.ca_file unreadable; managed certificates disabled", "file", a.CAFile, "err", err)
			return nil
		}
	}
	if len(pemData) > 0 {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemData) {
			lg.Error("ACME extra roots hold no certificates; managed certificates disabled")
			return nil
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &certs.ACME{DirectoryURL: a.DirectoryURL, Email: a.Email,
		HTTPClient: &http.Client{Transport: tr, Timeout: 60 * time.Second}}
}

// liveACME caches the built settings until the source values change.
func liveACME(src func() *config.ACME, lg *slog.Logger) func() *certs.ACME {
	var (
		mu   sync.Mutex
		last *config.ACME
		out  *certs.ACME
	)
	return func() *certs.ACME {
		a := src()
		mu.Lock()
		defer mu.Unlock()
		if a == last {
			return out
		}
		last, out = a, ACMEFrom(a, lg)
		return out
	}
}
