package config

import (
	"net"
	"net/mail"
	"path/filepath"
	"time"
)

// SMTP configures email notifications (card 37, controller.smtp). The
// password is read from PasswordFile when a message is sent; it is never
// stored in the database or returned by the API.
type SMTP struct {
	Host string `json:"host"`
	// Port defaults to 587 for starttls, 465 for tls and 25 for none.
	Port int `json:"port,omitempty"`
	// Security is starttls (default: upgrade or fail), tls (implicit TLS)
	// or none (plain; only to a loopback relay when authenticating).
	Security string `json:"security,omitempty"`
	// From is the sender address, e.g. "Eridian <alerts@example.com>".
	From     string `json:"from"`
	Username string `json:"username,omitempty"`
	// PasswordFile is an absolute path to a file holding the password
	// (trailing newline ignored); readable only by the controller's user.
	PasswordFile string `json:"password_file,omitempty"`
	// HelloName is the EHLO name (default: localhost).
	HelloName string `json:"hello_name,omitempty"`
	// CAFile is an absolute PEM file of extra roots to trust for the
	// server's certificate.
	CAFile string `json:"ca_file,omitempty"`
	// Timeout bounds one delivery (default 30s, 1s-5m).
	Timeout Duration `json:"timeout,omitempty"`
	// PasswordRef is the stored credential (kind smtp.password) holding the
	// password; set from the cluster settings (card ST2), never the file.
	// It wins over PasswordFile.
	PasswordRef string `json:"-"`
	// CAPEM are extra roots uploaded in the console (smtp.ca_pem, card
	// ST2); they win over CAFile.
	CAPEM string `json:"-"`
}

// SMTP security modes.
const (
	SMTPStartTLS = "starttls"
	SMTPTLS      = "tls"
	SMTPNone     = "none"
)

// SMTP timeout bounds.
const (
	DefaultSMTPTimeout = 30 * time.Second
	MinSMTPTimeout     = time.Second
	MaxSMTPTimeout     = 5 * time.Minute
)

// Mode returns the effective security mode.
func (s *SMTP) Mode() string {
	if s.Security == "" {
		return SMTPStartTLS
	}
	return s.Security
}

// EffectivePort returns the port, defaulted by mode.
func (s *SMTP) EffectivePort() int {
	if s.Port != 0 {
		return s.Port
	}
	switch s.Mode() {
	case SMTPTLS:
		return 465
	case SMTPNone:
		return 25
	}
	return 587
}

// EffectiveTimeout returns the delivery timeout.
func (s *SMTP) EffectiveTimeout() time.Duration {
	if s.Timeout == 0 {
		return DefaultSMTPTimeout
	}
	return time.Duration(s.Timeout)
}

// validateSMTP checks controller.smtp.
func (c *Config) validateSMTP(ve *ValidationError) {
	s := c.Controller.SMTP
	if s == nil {
		return
	}
	const p = "controller.smtp"
	if !validHostname(s.Host) && net.ParseIP(s.Host) == nil {
		ve.add(p+".host", "must be a host name or IP address")
	}
	if s.Port < 0 || s.Port > 65535 {
		ve.add(p+".port", "must be 1-65535 (0 = default for security)")
	}
	switch s.Mode() {
	case SMTPStartTLS, SMTPTLS:
	case SMTPNone:
		if s.Username != "" && !isLoopback(s.Host) {
			ve.add(p+".security", "none sends the password in clear text; use starttls or tls, or a loopback relay")
		}
	default:
		ve.add(p+".security", "must be starttls, tls or none")
	}
	if a, err := mail.ParseAddress(s.From); err != nil || a.Address == "" {
		ve.add(p+".from", "must be an address such as \"Eridian <alerts@example.com>\"")
	}
	if (s.Username == "") != (s.PasswordFile == "" && s.PasswordRef == "") {
		ve.add(p+".password_file", "username and password go together")
	} else if s.PasswordFile != "" && !filepath.IsAbs(s.PasswordFile) {
		ve.add(p+".password_file", "must be an absolute path")
	}
	if s.CAFile != "" && !filepath.IsAbs(s.CAFile) {
		ve.add(p+".ca_file", "must be an absolute path")
	}
	if s.HelloName != "" && !validHostname(s.HelloName) {
		ve.add(p+".hello_name", "must be a host name")
	}
	if t := time.Duration(s.Timeout); t != 0 && (t < MinSMTPTimeout || t > MaxSMTPTimeout) {
		ve.add(p+".timeout", "must be between %s and %s, got %s", MinSMTPTimeout, MaxSMTPTimeout, t)
	}
}
