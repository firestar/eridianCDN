package ops

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/store"
)

// Message is one plain-text email to one recipient.
type Message struct {
	To      string
	Subject string
	Body    string
	ID      string // Message-ID local part (unique per notification and user)
}

// Mailer sends messages.
type Mailer interface {
	Send(ctx context.Context, m Message) error
}

// permanentMail marks a delivery error retries cannot fix (5xx replies,
// bad configuration).
type permanentMail struct{ error }

func (p permanentMail) Unwrap() error { return p.error }

// SMTPMailer delivers over SMTP per controller.smtp. The password (file
// or stored credential) is read for every delivery, so rotating it needs
// no restart.
type SMTPMailer struct {
	Config config.SMTP
	// Secrets decrypts Config.PasswordRef (card ST2).
	Secrets SecretReader
}

// Send delivers m.
func (s *SMTPMailer) Send(ctx context.Context, m Message) error {
	c := s.Config
	from, err := mail.ParseAddress(c.From)
	if err != nil {
		return permanentMail{fmt.Errorf("smtp from address: %w", err)}
	}
	to, err := mail.ParseAddress(m.To)
	if err != nil {
		return permanentMail{fmt.Errorf("recipient address: %w", err)}
	}
	tlsConf := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	if c.CAPEM != "" || c.CAFile != "" {
		pem := []byte(c.CAPEM)
		if len(pem) == 0 {
			if pem, err = os.ReadFile(c.CAFile); err != nil {
				return permanentMail{fmt.Errorf("controller.smtp.ca_file: %w", err)}
			}
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return permanentMail{errors.New("the SMTP extra roots hold no PEM certificates")}
		}
		tlsConf.RootCAs = pool
	}
	var password string
	switch {
	case c.PasswordRef != "":
		if s.Secrets == nil {
			return permanentMail{errors.New("the stored SMTP password cannot be read")}
		}
		b, err := s.Secrets.Read(ctx, c.PasswordRef, apiv1.CredentialKindSMTPPassword)
		if err != nil {
			return permanentMail{fmt.Errorf("smtp.password: %w", err)}
		}
		var sec struct {
			Password string `json:"password"`
		}
		if json.Unmarshal(b, &sec) != nil {
			return permanentMail{errors.New("smtp.password: stored credential is unreadable")}
		}
		password = sec.Password
	case c.PasswordFile != "":
		b, err := os.ReadFile(c.PasswordFile)
		if err != nil {
			return permanentMail{fmt.Errorf("controller.smtp.password_file: %w", err)}
		}
		password = strings.TrimRight(string(b), "\r\n")
	}
	timeout := c.EffectiveTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.EffectivePort()))
	d := &net.Dialer{}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if c.Mode() == config.SMTPTLS {
		tc := tls.Client(conn, tlsConf)
		if err := tc.HandshakeContext(ctx); err != nil {
			return err
		}
		conn = tc
	}
	cl, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		return err
	}
	defer cl.Close()
	hello := c.HelloName
	if hello == "" {
		hello = "localhost"
	}
	if err := cl.Hello(hello); err != nil {
		return classify(err)
	}
	if c.Mode() == config.SMTPStartTLS {
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return permanentMail{errors.New("SMTP server does not offer STARTTLS (change Settings > Email > Security)")}
		}
		if err := cl.StartTLS(tlsConf); err != nil {
			return err
		}
	}
	if c.Username != "" {
		if err := cl.Auth(smtp.PlainAuth("", c.Username, password, c.Host)); err != nil {
			return classify(err)
		}
	}
	if err := cl.Mail(from.Address); err != nil {
		return classify(err)
	}
	if err := cl.Rcpt(to.Address); err != nil {
		return classify(err)
	}
	w, err := cl.Data()
	if err != nil {
		return classify(err)
	}
	if _, err := w.Write(compose(from, to, m, time.Now())); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return classify(err)
	}
	return cl.Quit()
}

// classify marks 5xx SMTP replies permanent.
func classify(err error) error {
	var te *textproto.Error
	if errors.As(err, &te) && te.Code >= 500 {
		return permanentMail{err}
	}
	return err
}

// compose builds an RFC 5322 message with a quoted-printable UTF-8 body.
// Header values come from our own texts with control characters removed.
func compose(from, to *mail.Address, m Message, at time.Time) []byte {
	var b bytes.Buffer
	host := "eridian.local"
	if _, h, ok := strings.Cut(from.Address, "@"); ok && h != "" {
		host = h
	}
	fmt.Fprintf(&b, "From: %s\r\n", from.String())
	fmt.Fprintf(&b, "To: %s\r\n", to.String())
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", clip(m.Subject, 200)))
	fmt.Fprintf(&b, "Date: %s\r\n", at.UTC().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\n", m.ID, host)
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n")
	b.WriteString("Auto-Submitted: auto-generated\r\n\r\n")
	qp := quotedprintable.NewWriter(&b)
	_, _ = qp.Write([]byte(strings.ReplaceAll(m.Body, "\n", "\r\n")))
	_ = qp.Close()
	b.WriteString("\r\n")
	return b.Bytes()
}

// emailPayload is an ops.email job's input.
type emailPayload struct {
	NotificationID string `json:"notification_id,omitempty"`
	UserID         string `json:"user_id"`
	Test           bool   `json:"test,omitempty"`
}

// runEmail sends one notification (or test) email.
func (s *Service) runEmail(ctx context.Context, st *store.Store, j store.Job) {
	var p emailPayload
	if err := json.Unmarshal(j.Payload, &p); err != nil {
		s.finishEmail(ctx, st, j, p, permanentMail{errors.New("malformed email payload")})
		return
	}
	mailer := s.mail()
	if mailer == nil {
		s.finishEmail(ctx, st, j, p, permanentMail{errors.New("email is not configured (Settings > Email)")})
		return
	}
	var (
		u    apiv1.User
		n    apiv1.Notification
		skip string
	)
	err := st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceUser, p.UserID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			skip = "user no longer exists"
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(res.Data, &u); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode user")
		}
		if !auth.Allowed(u, auth.PermClusterRead) {
			skip = "user may no longer read cluster state"
			return nil
		}
		if p.Test {
			return nil
		}
		var at int64
		var sk, sid string
		err = r.QueryRow("SELECT kind, severity, title, body, alert_id, subject_kind, subject_id, created_at FROM ops_notifications WHERE id = ?",
			p.NotificationID).Scan(&n.Kind, &n.Severity, &n.Title, &n.Body, &n.AlertID, &sk, &sid, &at)
		if err != nil {
			skip = "notification no longer exists"
			return nil
		}
		n.ID, n.CreatedAt = p.NotificationID, store.FromNanos(at)
		var opted bool
		if r.QueryRow("SELECT email FROM ops_inbox WHERE user_id = ?", p.UserID).Scan(&opted) != nil || !opted {
			skip = "user opted out of email"
		}
		return nil
	})
	if err != nil {
		s.finishEmail(ctx, st, j, p, err)
		return
	}
	if skip != "" {
		if err := st.Complete(ctx, j.ID, s.owner, mustJSON(map[string]string{"skipped": skip})); err == nil && p.NotificationID != "" {
			_ = st.Update(ctx, func(tx *store.Tx) error { return settleEmail(tx, p.NotificationID, false) })
		}
		return
	}
	m := Message{To: u.Email, ID: j.ID}
	if p.Test {
		m.Subject = "[Eridian] Test email"
		m.Body = "This is a test message from your Eridian controller. Email notifications are working."
	} else {
		m.Subject = "[Eridian] " + n.Title
		m.Body = n.Body + "\n\nSeverity: " + n.Severity + "\nTime: " + n.CreatedAt.Format(time.RFC3339)
		console := s.opts.ConsoleURL
		if s.opts.LiveConsoleURL != nil {
			console = s.opts.LiveConsoleURL()
		}
		if console != "" {
			m.Body += "\nConsole: " + strings.TrimSuffix(console, "/") + "/"
		}
	}
	s.finishEmail(ctx, st, j, p, mailer.Send(ctx, m))
}

// finishEmail records the outcome; transient errors retry with backoff.
func (s *Service) finishEmail(ctx context.Context, st *store.Store, j store.Job, p emailPayload, sendErr error) {
	if sendErr == nil {
		if err := st.Complete(ctx, j.ID, s.owner, nil); err != nil {
			return
		}
		_ = st.Update(ctx, func(tx *store.Tx) error {
			if p.NotificationID != "" {
				if err := settleEmail(tx, p.NotificationID, false); err != nil {
					return err
				}
			}
			return appendEvent(tx, "notification.email_sent", automationActor, emailSubject(p),
				map[string]any{"job_id": j.ID, "user_id": p.UserID, "test": p.Test})
		})
		return
	}
	msg := clip(sendErr.Error(), 512)
	var nj store.Job
	var err error
	var perm permanentMail
	if errors.As(sendErr, &perm) {
		nj, err = st.FailFinal(ctx, j.ID, s.owner, msg)
	} else {
		nj, err = st.Fail(ctx, j.ID, s.owner, msg, 0)
	}
	if err != nil || nj.State != store.JobFailed {
		return
	}
	s.log.Warn("notification email failed", "job_id", j.ID, "err", msg)
	_ = st.Update(ctx, func(tx *store.Tx) error {
		if p.NotificationID != "" {
			if err := settleEmail(tx, p.NotificationID, true); err != nil {
				return err
			}
		}
		return appendEvent(tx, "notification.email_failed", automationActor, emailSubject(p),
			map[string]any{"job_id": j.ID, "user_id": p.UserID, "error": clip(msg, 256)})
	})
}

func emailSubject(p emailPayload) apiv1.Subject {
	if p.NotificationID != "" {
		return apiv1.Subject{Kind: apiv1.ResourceNotification, ID: p.NotificationID}
	}
	return apiv1.Subject{Kind: apiv1.ResourceUser, ID: p.UserID}
}
