package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"sync"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/enroll"
	"meridian/internal/httpapi"
)

// AgentEnrollPath is the preinstalled agent's enrollment endpoint.
const AgentEnrollPath = "/agent/v1/enroll"

// agentDriver pushes an invitation to a preinstalled agent's enrollment
// listener over mutual TLS: the controller pins the agent's node key
// (target host_key) and presents its CA-issued controller certificate,
// which the agent checks against its pinned cluster CA.
type agentDriver struct {
	cert func() (*tls.Certificate, error)
	now  func() time.Time
}

func (d *agentDriver) run(ctx context.Context, s *session) (outcome, error) {
	pin := apiv1.NormalizeFingerprint(s.Target.HostKey)
	var (
		mu   sync.Mutex
		seen string
	)
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		// The agent's certificate is self-signed for its node key; the
		// pinned key fingerprint is the only identity check.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("agent sent no certificate")
			}
			fp, err := enroll.Fingerprint(cs.PeerCertificates[0].PublicKey)
			if err != nil {
				return err
			}
			mu.Lock()
			seen = fp
			mu.Unlock()
			if fp != pin {
				return &hostKeyMismatch{got: fp}
			}
			return nil
		},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return d.cert() },
	}
	tr := &http.Transport{
		TLSClientConfig: cfg, TLSHandshakeTimeout: 15 * time.Second, DisableKeepAlives: true,
		DialContext: (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
	}
	defer tr.CloseIdleConnections()
	if err := s.Progress(apiv1.RemoteConnecting, "connecting to agent at "+s.Target.Address); err != nil {
		return outcome{}, err
	}
	body, _ := json.Marshal(apiv1.AgentEnrollRequest{Schema: apiv1.SchemaAgentEnrollRequest, Token: s.Token, Name: s.Name})
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, "https://"+s.Target.Address+AgentEnrollPath, bytes.NewReader(body))
	if err != nil {
		return outcome{}, permanent(apiv1.Wrap(apiv1.CodeInvalidArgument, err, "invalid target address"))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	mu.Lock()
	got := seen
	mu.Unlock()
	if got != "" && got != pin {
		return outcome{}, mismatchError(got)
	}
	if err == nil {
		s.Verified(got) // the handshake verified the pinned key
	}
	if err != nil {
		if ctx.Err() != nil {
			return outcome{}, ctx.Err()
		}
		return outcome{}, apiv1.Wrap(apiv1.CodeUnavailable, err, "agent unreachable at "+s.Target.Address)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return outcome{}, apiv1.Wrap(apiv1.CodeUnavailable, err, "read agent response")
	}
	if resp.StatusCode >= 300 {
		var env apiv1.ErrorEnvelope
		if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code != "" {
			e := env.Error
			switch e.Code {
			case apiv1.CodePermissionDenied, apiv1.CodeAlreadyExists, apiv1.CodeInvalidArgument, apiv1.CodeFailedPrecondition:
				return outcome{}, permanent(apiv1.Errorf(e.Code, "agent refused: %s", e.Message))
			}
			return outcome{}, apiv1.Errorf(e.Code, "agent: %s", e.Message)
		}
		return outcome{}, apiv1.Errorf(apiv1.CodeUnavailable, "agent answered HTTP %d", resp.StatusCode)
	}
	var e apiv1.Enrollment
	if err := apiv1.Decode(data, apiv1.SchemaEnrollment, &e); err != nil {
		return outcome{}, err
	}
	return outcome{Fingerprint: e.Fingerprint}, nil
}

// Acceptor is the preinstalled node's enrollment listener
// (lifecycle "node.accept_enroll", config accept_enrollment). It accepts a
// single POST /agent/v1/enroll from a client presenting a controller
// certificate of the pinned cluster CA, checks the invitation carries the
// same CA pin and enrolls through the node's controller_url. It serves the
// node key's self-signed certificate, so the controller can pin that key.
type Acceptor struct {
	Client *enroll.Client
	Listen string
	CAPin  string // "sha256:<hex>"
	Info   func() (enroll.EnrollInfo, error)
	Logger *slog.Logger
	Now    func() time.Time

	mu       sync.Mutex
	server   *httpapi.Server
	enrollMu sync.Mutex // one enrollment at a time
}

// Name implements lifecycle.Service.
func (a *Acceptor) Name() string { return "node.accept_enroll" }

func (a *Acceptor) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// BoundAddr returns the listener address once open (tests).
func (a *Acceptor) BoundAddr() net.Addr {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.server == nil {
		return nil
	}
	return a.server.BoundAddr()
}

// TLSConfig is the listener's TLS configuration.
func (a *Acceptor) TLSConfig() *tls.Config {
	pin := apiv1.NormalizeFingerprint(a.CAPin)
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		ClientAuth:     tls.RequireAnyClientCert,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return a.Client.IdentityCertificate() },
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			chain := make([]*x509.Certificate, 0, len(raw))
			for _, b := range raw {
				c, err := x509.ParseCertificate(b)
				if err != nil {
					return err
				}
				chain = append(chain, c)
			}
			return enroll.VerifyController(chain, pin, a.now())
		},
	}
}

// Run serves until ctx ends.
func (a *Acceptor) Run(ctx context.Context) error {
	log := a.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	fp, err := a.Client.EnsureKey()
	if err != nil {
		return err
	}
	log.Info("accepting controller-initiated enrollment; pin this node key as the target host_key", "fingerprint", fp, "listen", a.Listen)
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+AgentEnrollPath, a.handle)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeNotFound, "no route for %s %s", r.Method, r.URL.Path))
	})
	srv := &httpapi.Server{Label: a.Name(), Addr: a.Listen, Handler: mux, Logger: log, TLSConfig: a.TLSConfig()}
	a.mu.Lock()
	a.server = srv
	a.mu.Unlock()
	return srv.Run(ctx)
}

func (a *Acceptor) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable"))
		return
	}
	var req apiv1.AgentEnrollRequest
	if err := apiv1.Decode(body, apiv1.SchemaAgentEnrollRequest, &req); err != nil {
		httpapi.WriteError(w, err)
		return
	}
	tok, err := enroll.ParseToken(req.Token)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	if tok.CAPin != apiv1.NormalizeFingerprint(a.CAPin) {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodePermissionDenied, "invitation is for a different cluster than accept_enrollment.controller_ca"))
		return
	}
	a.enrollMu.Lock()
	defer a.enrollMu.Unlock()
	if st, ok := a.Client.State(); ok && st.Membership != apiv1.MembershipRevoked && st.Membership != apiv1.MembershipDecommissioned {
		httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeAlreadyExists, "this node is already enrolled as %s (%s)", st.NodeID, st.Membership).
			WithDetail("node_id", st.NodeID))
		return
	}
	info, err := a.Info()
	if err != nil {
		httpapi.WriteError(w, apiv1.Wrap(apiv1.CodeInternal, err, "describe node"))
		return
	}
	if req.Name != "" {
		info.Name = req.Name
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	e, err := a.Client.Enroll(ctx, req.Token, info)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	if a.Logger != nil {
		a.Logger.Info("enrolled by controller push; awaiting operator approval", "node_id", e.NodeID, "fingerprint", e.Fingerprint)
	}
	httpapi.WriteJSON(w, http.StatusCreated, e)
}
