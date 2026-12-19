package config

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func smtpConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	c := Example([]apiv1.Role{apiv1.RoleController})
	c.DataDir = filepath.Join(dir, "data")
	c.Controller.SMTP = &SMTP{Host: "smtp.example.com", From: "Meridian <alerts@example.com>", Username: "meridian",
		PasswordFile: filepath.Join(dir, "smtp-password"), Timeout: Duration(10 * time.Second)}
	return c
}

func TestSMTPConfig(t *testing.T) {
	c := smtpConfig(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	back, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	s := back.Controller.SMTP
	if s.Mode() != SMTPStartTLS || s.EffectivePort() != 587 || s.EffectiveTimeout() != 10*time.Second {
		t.Fatalf("defaults: %s %d %s", s.Mode(), s.EffectivePort(), s.EffectiveTimeout())
	}
	if (&SMTP{Security: SMTPTLS}).EffectivePort() != 465 || (&SMTP{Security: SMTPNone}).EffectivePort() != 25 ||
		(&SMTP{}).EffectiveTimeout() != DefaultSMTPTimeout {
		t.Fatal("mode defaults")
	}
	// Plain relay on loopback with credentials is allowed.
	c = smtpConfig(t)
	c.Controller.SMTP.Host, c.Controller.SMTP.Security = "127.0.0.1", SMTPNone
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSMTPConfigProblems(t *testing.T) {
	for name, tc := range map[string]struct {
		mut   func(s *SMTP)
		field string
	}{
		"host":          {func(s *SMTP) { s.Host = "bad host" }, "controller.smtp.host"},
		"port":          {func(s *SMTP) { s.Port = 70000 }, "controller.smtp.port"},
		"security":      {func(s *SMTP) { s.Security = "ssl" }, "controller.smtp.security"},
		"plain auth":    {func(s *SMTP) { s.Security = SMTPNone }, "controller.smtp.security"},
		"from":          {func(s *SMTP) { s.From = "not an address" }, "controller.smtp.from"},
		"password pair": {func(s *SMTP) { s.PasswordFile = "" }, "controller.smtp.password_file"},
		"relative pw":   {func(s *SMTP) { s.PasswordFile = "pw" }, "controller.smtp.password_file"},
		"relative ca":   {func(s *SMTP) { s.CAFile = "ca.pem" }, "controller.smtp.ca_file"},
		"hello":         {func(s *SMTP) { s.HelloName = "a b" }, "controller.smtp.hello_name"},
		"timeout":       {func(s *SMTP) { s.Timeout = Duration(time.Hour) }, "controller.smtp.timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			c := smtpConfig(t)
			tc.mut(c.Controller.SMTP)
			if _, ok := problems(t, c.Validate())[tc.field]; !ok {
				t.Fatalf("want problem at %s, got %v", tc.field, c.Validate())
			}
		})
	}
}
