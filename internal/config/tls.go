package config

import (
	"net/url"
	"path/filepath"
	"strings"
)

// ACME configures managed certificates on the controller (card 27): the
// controller orders certificates from DirectoryURL with HTTP-01
// validation answered by the edges on their HTTP listeners.
type ACME struct {
	// DirectoryURL is the CA's ACME directory, e.g.
	// https://acme-v02.api.letsencrypt.org/directory (https; plain http
	// only on loopback for local test CAs).
	DirectoryURL string `json:"directory_url"`
	// Email is the account contact (optional, recommended).
	Email string `json:"email,omitempty"`
	// AcceptTerms must be true: the operator agrees to the CA's terms of
	// service.
	AcceptTerms bool `json:"accept_terms"`
	// CAFile is an absolute PEM file of extra roots to trust for the
	// directory (private ACME CAs).
	CAFile string `json:"ca_file,omitempty"`
	// CAPEM are extra roots uploaded in the console (acme.ca_pem, card
	// ST2); they win over CAFile.
	CAPEM string `json:"-"`
}

// validateACME checks controller.acme.
func (c *Config) validateACME(ve *ValidationError) {
	a := c.Controller.ACME
	if a == nil {
		return
	}
	if err := checkURL(a.DirectoryURL, true); err != nil {
		ve.add("controller.acme.directory_url", "%v", err)
	} else if u, _ := url.Parse(a.DirectoryURL); u.RawQuery != "" || u.Fragment != "" {
		ve.add("controller.acme.directory_url", "must not have a query or fragment")
	}
	if !a.AcceptTerms {
		ve.add("controller.acme.accept_terms", "must be true: confirm you accept the ACME CA's terms of service")
	}
	if a.Email != "" && (len(a.Email) > 254 || strings.ContainsAny(a.Email, " \t\r\n<>,;") || !strings.Contains(a.Email, "@") ||
		strings.HasPrefix(a.Email, "@") || strings.HasSuffix(a.Email, "@")) {
		ve.add("controller.acme.email", "must be an address such as ops@example.com")
	}
	if a.CAFile != "" && !filepath.IsAbs(a.CAFile) {
		ve.add("controller.acme.ca_file", "must be an absolute path, got %q", a.CAFile)
	}
}

// validateEdgeTLS checks the HTTP/3 listener and public HTTPS port. The
// QUIC listener is UDP: it may share tls_listen's port.
func (c *Config) validateEdgeTLS(ve *ValidationError) {
	e := c.Edge
	if e.QUICListen != "" {
		if e.TLSListen == "" {
			ve.add("edge.quic_listen", "requires tls_listen (HTTP/3 is advertised from HTTPS responses)")
		} else if err := checkListen(e.QUICListen); err != nil {
			ve.add("edge.quic_listen", "%v", err)
		}
	}
	if e.PublicHTTPSPort < 0 || e.PublicHTTPSPort > 65535 {
		ve.add("edge.public_https_port", "must be 1-65535 (0 = the listeners' own ports)")
	}
}
