// Package smtptest is a local SMTP mail sink for tests and fixtures: it
// accepts mail on 127.0.0.1, keeps every message in memory and never
// relays. It speaks enough ESMTP for net/smtp clients: EHLO/HELO,
// optional STARTTLS (self-signed certificate) and AUTH PLAIN, MAIL, RCPT,
// DATA, RSET, NOOP and QUIT. Failures can be injected to test retries.
package smtptest

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"
)

// Message is one accepted message.
type Message struct {
	From string
	To   []string
	Data string // raw message, dot-unstuffed, CRLF line ends
	Auth string // username that authenticated ("" = none)
	TLS  bool   // delivered over STARTTLS
}

// Options configure a Server.
type Options struct {
	// StartTLS offers STARTTLS with a fresh self-signed certificate for
	// 127.0.0.1 and localhost (see Server.CertPEM).
	StartTLS bool
	// Username and Password, when set, are the only accepted AUTH PLAIN
	// credentials and mail without authentication is refused.
	Username, Password string
}

// Server is a running mail sink.
type Server struct {
	ln   net.Listener
	opts Options
	tls  *tls.Config
	cert []byte

	mu       sync.Mutex
	msgs     []Message
	failNext []string // replies for the next RCPT commands, e.g. "451 try later"
	notify   chan struct{}
	wg       sync.WaitGroup
	closed   bool
}

// Start listens on 127.0.0.1 with a random port.
func Start(opts Options) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, opts: opts, notify: make(chan struct{}, 1)}
	if opts.StartTLS {
		cert, pemBytes, err := selfSigned()
		if err != nil {
			ln.Close()
			return nil, err
		}
		s.tls, s.cert = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, pemBytes
	}
	s.wg.Add(1)
	go s.accept()
	return s, nil
}

// Addr returns host:port.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Port returns the listening port.
func (s *Server) Port() int { return s.ln.Addr().(*net.TCPAddr).Port }

// CertPEM returns the STARTTLS certificate (PEM) to trust, or nil.
func (s *Server) CertPEM() []byte { return s.cert }

// FailNextRcpt makes the next len(replies) RCPT commands answer with the
// given replies (e.g. "451 4.3.0 try again later" or "550 no such user").
func (s *Server) FailNextRcpt(replies ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNext = append(s.failNext, replies...)
}

// Messages returns the accepted messages so far.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.msgs...)
}

// Wait blocks until at least n messages arrived or timeout passed, and
// returns the messages.
func (s *Server) Wait(n int, timeout time.Duration) []Message {
	deadline := time.Now().Add(timeout)
	for {
		if m := s.Messages(); len(m) >= n || time.Now().After(deadline) {
			return m
		}
		select {
		case <-s.notify:
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Close stops the server.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	err := s.ln.Close()
	s.wg.Wait()
	return err
}

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serve(c)
		}()
	}
}

type session struct {
	c       net.Conn
	r       *bufio.Reader
	w       *bufio.Writer
	from    string
	to      []string
	user    string
	tls     bool
	greeted bool
}

func (ss *session) reply(line string) bool {
	ss.w.WriteString(line + "\r\n")
	return ss.w.Flush() == nil
}

func (s *Server) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	ss := &session{c: c, r: bufio.NewReader(c), w: bufio.NewWriter(c)}
	if !ss.reply("220 smtptest ESMTP ready") {
		return
	}
	for {
		line, err := ss.r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "HELO":
			ss.greeted, ss.from, ss.to = true, "", nil
			ext := []string{"250-smtptest", "250-8BITMIME"}
			if s.tls != nil && !ss.tls {
				ext = append(ext, "250-STARTTLS")
			}
			if s.opts.Username != "" {
				ext = append(ext, "250-AUTH PLAIN")
			}
			ext = append(ext, "250 SMTPUTF8")
			if strings.ToUpper(verb) == "HELO" {
				ext = []string{"250 smtptest"}
			}
			for _, e := range ext {
				ss.w.WriteString(e + "\r\n")
			}
			if ss.w.Flush() != nil {
				return
			}
		case "STARTTLS":
			if s.tls == nil || ss.tls {
				ss.reply("502 5.5.1 STARTTLS not available")
				continue
			}
			if !ss.reply("220 2.0.0 ready to start TLS") {
				return
			}
			tc := tls.Server(c, s.tls)
			if tc.Handshake() != nil {
				return
			}
			ss.c, ss.r, ss.w, ss.tls, ss.greeted = tc, bufio.NewReader(tc), bufio.NewWriter(tc), true, false
		case "AUTH":
			mech, resp, _ := strings.Cut(arg, " ")
			if !strings.EqualFold(mech, "PLAIN") || s.opts.Username == "" {
				ss.reply("504 5.5.4 unrecognized authentication type")
				continue
			}
			if resp == "" {
				ss.reply("334 ")
				l, err := ss.r.ReadString('\n')
				if err != nil {
					return
				}
				resp = strings.TrimRight(l, "\r\n")
			}
			raw, err := base64.StdEncoding.DecodeString(resp)
			parts := strings.Split(string(raw), "\x00")
			if err != nil || len(parts) != 3 || parts[1] != s.opts.Username || parts[2] != s.opts.Password {
				ss.reply("535 5.7.8 authentication credentials invalid")
				continue
			}
			ss.user = parts[1]
			ss.reply("235 2.7.0 authentication successful")
		case "MAIL":
			if !ss.greeted {
				ss.reply("503 5.5.1 say EHLO first")
				continue
			}
			if s.opts.Username != "" && ss.user == "" {
				ss.reply("530 5.7.0 authentication required")
				continue
			}
			ss.from, ss.to = addrArg(arg, "FROM:"), nil
			ss.reply("250 2.1.0 ok")
		case "RCPT":
			if ss.from == "" {
				ss.reply("503 5.5.1 need MAIL first")
				continue
			}
			s.mu.Lock()
			var fail string
			if len(s.failNext) > 0 {
				fail, s.failNext = s.failNext[0], s.failNext[1:]
			}
			s.mu.Unlock()
			if fail != "" {
				ss.reply(fail)
				continue
			}
			ss.to = append(ss.to, addrArg(arg, "TO:"))
			ss.reply("250 2.1.5 ok")
		case "DATA":
			if len(ss.to) == 0 {
				ss.reply("503 5.5.1 need RCPT first")
				continue
			}
			if !ss.reply("354 end data with <CR><LF>.<CR><LF>") {
				return
			}
			var b strings.Builder
			for {
				l, err := ss.r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" || l == ".\n" {
					break
				}
				l = strings.TrimSuffix(strings.TrimSuffix(l, "\n"), "\r")
				b.WriteString(strings.TrimPrefix(l, ".") + "\r\n")
			}
			s.mu.Lock()
			s.msgs = append(s.msgs, Message{From: ss.from, To: ss.to, Data: b.String(), Auth: ss.user, TLS: ss.tls})
			s.mu.Unlock()
			select {
			case s.notify <- struct{}{}:
			default:
			}
			ss.from, ss.to = "", nil
			ss.reply("250 2.0.0 queued")
		case "RSET":
			ss.from, ss.to = "", nil
			ss.reply("250 2.0.0 ok")
		case "NOOP":
			ss.reply("250 2.0.0 ok")
		case "QUIT":
			ss.reply("221 2.0.0 bye")
			return
		default:
			ss.reply("502 5.5.2 command not recognized")
		}
	}
}

func addrArg(arg, prefix string) string {
	arg = strings.TrimSpace(arg)
	if len(arg) >= len(prefix) && strings.EqualFold(arg[:len(prefix)], prefix) {
		arg = arg[len(prefix):]
	}
	if i := strings.IndexByte(arg, ' '); i >= 0 {
		arg = arg[:i] // drop ESMTP parameters
	}
	return strings.Trim(arg, "<>")
}

func selfSigned() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "smtptest"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:         true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("self-signed certificate: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pemBytes, nil
}
