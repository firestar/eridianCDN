package ops_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/config"
	"meridian/internal/ops"
	"meridian/internal/ops/smtptest"
)

func optIn(t *testing.T, f *fixture, user, min string) {
	t.Helper()
	if _, err := f.svc.SetPreferences(f.ctx, user, apiv1.AlertPreferences{Schema: apiv1.SchemaAlertPreferences, Email: true, MinSeverity: min}); err != nil {
		t.Fatal(err)
	}
}

// TestEmailOverSTARTTLSWithRetry delivers heartbeat alerts to a local
// mail sink over STARTTLS with AUTH PLAIN (password read from a file,
// certificate trusted through ca_file). A temporary RCPT failure is
// retried with backoff; recipients follow opt-in and minimum severity.
func TestEmailOverSTARTTLSWithRetry(t *testing.T) {
	sink, err := smtptest.Start(smtptest.Options{StartTLS: true, Username: "meridian", Password: "s3cret-pass"})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	dir := t.TempDir()
	caFile, pwFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "smtp-password")
	if err := os.WriteFile(caFile, sink.CertPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pwFile, []byte("s3cret-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	smtp := &config.SMTP{Host: "127.0.0.1", Port: sink.Port(), From: "Meridian <alerts@example.com>", Username: "meridian",
		PasswordFile: pwFile, CAFile: caFile, Timeout: config.Duration(5 * time.Second)}
	f := newFixture(t, func(o *ops.Options) { o.SMTP, o.ConsoleURL = smtp, "https://meridian.example.com" })
	if s, _ := f.svc.Settings(f.ctx); !s.EmailConfigured {
		t.Fatal("email not reported configured")
	}
	ops1 := f.user("ops@example.com", apiv1.UserOperator)
	critOnly := f.user("crit@example.com", apiv1.UserViewer)
	f.user("quiet@example.com", apiv1.UserViewer) // not opted in
	optIn(t, f, ops1, apiv1.AlertWarning)
	optIn(t, f, critOnly, apiv1.AlertCritical)
	f.settings(func(s *apiv1.OpsSettings) { s.Heartbeat.Delivery = apiv1.DeliveryEmail })

	n := f.node("sfo-edge-01", "")
	f.clk.Add(61 * time.Second) // never reported: overdue after the threshold, warning
	sink.FailNextRcpt("451 4.3.0 mailbox busy, try later")
	f.eval()
	in := f.inbox(ops1)
	if len(in.Items) != 1 || in.Items[0].Email != apiv1.EmailQueued {
		t.Fatalf("inbox = %+v", in.Items)
	}
	f.work() // first attempt: 451
	jobs := f.jobs(ops.JobEmail)
	if len(jobs) != 1 || jobs[0].State != apiv1.JobQueued || !strings.Contains(jobs[0].LastError, "451") {
		t.Fatalf("email jobs after 451 = %+v", jobs)
	}
	f.clk.Add(2 * time.Second)
	f.work()
	msgs := sink.Wait(1, 5*time.Second)
	if len(msgs) != 1 {
		t.Fatalf("messages = %d", len(msgs))
	}
	m := msgs[0]
	if m.From != "alerts@example.com" || len(m.To) != 1 || m.To[0] != "ops@example.com" || !m.TLS || m.Auth != "meridian" {
		t.Fatalf("message envelope = %+v", m)
	}
	for _, want := range []string{"Subject: [Meridian] Heartbeat overdue: sfo-edge-01", "To: <ops@example.com>",
		"Content-Type: text/plain; charset=utf-8", "Severity: warning", "Console: https://meridian.example.com/"} {
		if !strings.Contains(m.Data, want) {
			t.Errorf("message lacks %q:\n%s", want, m.Data)
		}
	}
	if strings.Contains(m.Data, "s3cret") {
		t.Fatal("password leaked into the message")
	}
	if in := f.inbox(ops1); in.Items[0].Email != apiv1.EmailSent {
		t.Fatalf("notification email = %s", in.Items[0].Email)
	}
	if j, _ := f.svc.Job(f.ctx, jobs[0].ID); j.State != apiv1.JobSucceeded || j.Attempts != 2 {
		t.Fatalf("email job = %+v", j)
	}
	if f.countEvents("notification.email_sent") != 1 {
		t.Fatal("email_sent not audited")
	}
	for _, e := range f.events("") {
		if strings.Contains(string(e.Data), "s3cret") {
			t.Fatalf("secret in audit event %s", e.Type)
		}
	}

	// Heartbeats resume: recovery email; then a permanent 550 fails the
	// job at once, and a retry from the job history delivers it.
	f.heartbeat(n)
	sink.FailNextRcpt("550 5.1.1 no such user")
	f.eval()
	f.work()
	jobs = f.jobs(ops.JobEmail)
	if jobs[0].State != apiv1.JobFailed || jobs[0].Attempts != 1 || !jobs[0].Retryable {
		t.Fatalf("after 550 = %+v", jobs[0])
	}
	if in := f.inbox(ops1); in.Items[0].Email != apiv1.EmailFailed {
		t.Fatalf("notification email = %s", in.Items[0].Email)
	}
	if _, err := f.svc.RetryJob(f.ctx, f.owner, jobs[0].ID); err != nil {
		t.Fatal(err)
	}
	f.work()
	if msgs := sink.Wait(2, 5*time.Second); len(msgs) != 2 || !strings.Contains(msgs[1].Data, "Heartbeat resumed: sfo-edge-01") {
		t.Fatalf("messages = %d", len(msgs))
	}
	if in := f.inbox(ops1); in.Items[0].Email != apiv1.EmailSent {
		t.Fatalf("after retry: %s", in.Items[0].Email)
	}

	// Test email to the caller.
	if _, err := f.svc.TestEmail(f.ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: ops1}); err != nil {
		t.Fatal(err)
	}
	f.work()
	if msgs := sink.Wait(3, 5*time.Second); len(msgs) != 3 || !strings.Contains(msgs[2].Data, "Subject: [Meridian] Test email") {
		t.Fatalf("test email missing (%d messages)", len(msgs))
	}
}

// TestEmailRateLimitAndPlainRelay: beyond max_emails_per_hour
// notifications stay in-app (email suppressed). Plain SMTP to a loopback
// relay without authentication works with security none.
func TestEmailRateLimitAndPlainRelay(t *testing.T) {
	sink, err := smtptest.Start(smtptest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	smtp := &config.SMTP{Host: "127.0.0.1", Port: sink.Port(), Security: config.SMTPNone, From: "alerts@example.com"}
	f := newFixture(t, func(o *ops.Options) { o.SMTP = smtp })
	u := f.user("ops@example.com", apiv1.UserOperator)
	optIn(t, f, u, apiv1.AlertWarning)
	f.settings(func(s *apiv1.OpsSettings) { s.Heartbeat.Delivery, s.MaxEmailsPerHour = apiv1.DeliveryEmail, 1 })
	f.node("a", "")
	f.node("b", "")
	f.clk.Add(61 * time.Second)
	f.eval()
	f.work()
	in := f.inbox(u)
	states := map[string]int{}
	for _, n := range in.Items {
		states[n.Email]++
	}
	if states[apiv1.EmailSent] != 1 || states[apiv1.EmailSuppressed] != 1 {
		t.Fatalf("email states = %v", states)
	}
	if msgs := sink.Wait(1, 5*time.Second); len(msgs) != 1 || msgs[0].TLS || msgs[0].Auth != "" {
		t.Fatalf("messages = %+v", msgs)
	}
	// STARTTLS required but not offered: permanent failure, no plaintext.
	f2 := newFixture(t, func(o *ops.Options) {
		o.SMTP = &config.SMTP{Host: "127.0.0.1", Port: sink.Port(), From: "alerts@example.com"}
	})
	u2 := f2.user("ops@example.com", apiv1.UserOperator)
	if _, err := f2.svc.TestEmail(f2.ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: u2}); err != nil {
		t.Fatal(err)
	}
	f2.work()
	if j := f2.jobs(ops.JobEmail); j[0].State != apiv1.JobFailed || !strings.Contains(j[0].LastError, "STARTTLS") {
		t.Fatalf("starttls refusal = %+v", j[0])
	}
	if len(sink.Messages()) != 1 {
		t.Fatal("sent without STARTTLS")
	}
	// No SMTP configured: test email refused.
	f3 := newFixture(t, nil)
	if _, err := f3.svc.TestEmail(f3.ctx, f3.owner); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unconfigured: %v", err)
	}
}
