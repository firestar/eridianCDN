package mcpserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// Controller is what tools call. *Client (HTTP with an API credential)
// implements it for the stdio transport; the remote transport (card MCP5)
// may supply an implementation bound to its own caller.
type Controller interface {
	// Call performs one controller API request and decodes a 2xx JSON
	// answer into out (nil to discard; a *RawAnswer gets the bytes as they
	// are). Non-2xx answers are *apiv1.Error.
	Call(ctx context.Context, r Request, out any) error
	// Endpoint describes the destination, for status output.
	Endpoint() Endpoint
}

// Request is one controller API call. Path is fixed by the tool, with
// caller-supplied IDs escaped by PathEscape; it must be under /api/v1/ or
// be /healthz.
type Request struct {
	Method string
	Path   string
	Query  url.Values
	Body   any
	// Anonymous omits the credential (public routes: version, healthz).
	Anonymous bool
	// IfMatch sets the If-Match header (optimistic concurrency writes).
	IfMatch string
	// Raw, when set instead of Body, is sent as is (application/octet-stream
	// with Content-Length; share file uploads, contract v45).
	Raw []byte
	// Header adds request headers (If-None-Match, X-Eridian-*); it never
	// overrides Authorization, Content-Type or If-Match.
	Header http.Header
}

// RawAnswer receives an answer that is not JSON (a share file's bytes):
// pass it as Call's out.
type RawAnswer struct {
	Header http.Header
	Body   []byte
}

// decodeAnswer hands a 2xx answer to out.
func decodeAnswer(status int, h http.Header, data []byte, out any) error {
	if raw, ok := out.(*RawAnswer); ok {
		raw.Header, raw.Body = h, data
		return nil
	}
	if out == nil || status == http.StatusNoContent || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "controller answer is not the expected JSON")
	}
	return nil
}

// Endpoint describes where a Controller sends requests. It never holds
// the credential.
type Endpoint struct {
	URL       string `json:"url"`
	TLS       bool   `json:"tls"`
	CustomCA  string `json:"custom_ca,omitempty"` // CA bundle replacing the system roots
	Transport string `json:"transport"`           // "https" or "http-loopback"
}

// ClientOptions configure NewClient.
type ClientOptions struct {
	// BaseURL is the console/API base URL. It must be https, or http to a
	// loopback address (the controller's own host). No user info, query or
	// fragment; a path prefix (reverse proxy) is kept.
	BaseURL string
	// Credential is sent as Authorization: Bearer on every non-anonymous
	// request, and only to BaseURL.
	Credential Secret
	// CAFile optionally names a PEM bundle that replaces the system roots.
	CAFile string
	// Timeout bounds each request (default 30s).
	Timeout time.Duration
	// UserAgent prefixes the User-Agent header (default UserAgent).
	UserAgent string
}

// UserAgent is the product token of the MCP server's controller requests.
const UserAgent = "eridian-mcp"

// maxResponse bounds a controller answer.
const maxResponse = 8 << 20

// Client is the controller API client used by the stdio transport. It
// talks only to its base URL's origin: redirects are refused, environment
// proxies ignored and TLS always verified.
type Client struct {
	base     *url.URL
	cred     Secret
	hc       *http.Client
	ua       string
	endpoint Endpoint
}

var errRedirect = errors.New("redirect refused")

// ValidateBaseURL checks and normalizes a controller base URL.
func ValidateBaseURL(raw string) (*url.URL, error) {
	bad := func(why string) error {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "controller URL %q %s", raw, why).WithField("url")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument,
			"no controller URL: pass --url or set $%s to the console address (https://...)", EnvAPIURL).WithField("url")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" {
		return nil, bad("is not an absolute URL")
	}
	if u.User != nil {
		return nil, bad("must not contain user info")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, bad("must not contain a query or fragment")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "https":
	case "http":
		if !loopbackHost(u.Hostname()) {
			return nil, bad("must use https unless it points at this host (127.0.0.1, ::1 or localhost)")
		}
	default:
		return nil, bad("must use https")
	}
	if u.Path != "" && path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") && u.Path != "/" {
		return nil, bad("has an unclean path")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

func loopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// NewClient returns a client for o.BaseURL.
func NewClient(o ClientOptions) (*Client, error) {
	base, err := ValidateBaseURL(o.BaseURL)
	if err != nil {
		return nil, err
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: base.Hostname()}
	ep := Endpoint{URL: base.String(), TLS: base.Scheme == "https", Transport: "https"}
	if base.Scheme == "http" {
		ep.Transport = "http-loopback"
	}
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "CA file %s is not readable", o.CAFile).WithField("ca_file")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "CA file %s holds no PEM certificate", o.CAFile).WithField("ca_file")
		}
		tc.RootCAs = pool
		ep.CustomCA = o.CAFile
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ua := o.UserAgent
	if ua == "" {
		ua = UserAgent
	}
	tr := &http.Transport{
		Proxy:                 nil, // content and credentials go straight to the controller
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       tc,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
	}
	return &Client{
		base: base, cred: o.Credential, ua: ua, endpoint: ep,
		hc: &http.Client{
			Transport: tr, Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
		},
	}, nil
}

// Endpoint implements Controller.
func (c *Client) Endpoint() Endpoint { return c.endpoint }

// checkPath accepts only clean absolute API paths: callers escape IDs, so
// no element may climb out of /api/v1/ or change the origin.
func checkPath(p string) error {
	if p != "/healthz" && !strings.HasPrefix(p, "/api/v1/") {
		return apiv1.Errorf(apiv1.CodeInternal, "refusing controller path %q outside /api/v1/", p)
	}
	if strings.ContainsAny(p, "?#\\") || strings.Contains(p, "//") || path.Clean(p) != p {
		return apiv1.Errorf(apiv1.CodeInternal, "refusing unclean controller path %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if dec, err := url.PathUnescape(seg); err != nil || dec == "." || dec == ".." || strings.ContainsAny(dec, "/\\") {
			return apiv1.Errorf(apiv1.CodeInternal, "refusing controller path %q", p)
		}
	}
	return nil
}

// PathEscape escapes one path segment (an ID or name from tool input).
func PathEscape(s string) string { return url.PathEscape(s) }

// Call implements Controller.
func (c *Client) Call(ctx context.Context, r Request, out any) error {
	if err := checkPath(r.Path); err != nil {
		return err
	}
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	u := *c.base
	raw := c.base.EscapedPath() + r.Path
	u.Path, _ = url.PathUnescape(raw) // checkPath proved it unescapes
	u.RawPath = raw
	u.RawQuery = r.Query.Encode()
	body, ctype, err := r.encode()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "build request")
	}
	r.addHeaders(req)
	req.Header.Set("Accept", "application/json")
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if r.IfMatch != "" {
		req.Header.Set("If-Match", r.IfMatch)
	}
	ac, _ := AuditFrom(ctx)
	req.Header.Set("User-Agent", c.userAgent(ac))
	if ac.RequestID != "" {
		req.Header.Set("X-Request-Id", ac.RequestID)
	}
	if !r.Anonymous {
		if c.cred.Empty() {
			return errNoCredential
		}
		req.Header.Set("Authorization", "Bearer "+c.cred.Reveal())
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return c.transportError(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "controller answer interrupted")
	}
	if len(data) > maxResponse {
		return apiv1.NewError(apiv1.CodeResourceExhausted, "controller answer exceeds 8 MiB; narrow the request")
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return decodeAPIError(res.StatusCode, data)
	}
	return decodeAnswer(res.StatusCode, res.Header, data, out)
}

var errNoCredential = apiv1.Errorf(apiv1.CodeUnauthenticated,
	"no API credential is configured; set $%s or $%s and restart the MCP server", EnvCredentialFile, EnvCredential)

func (c *Client) userAgent(ac AuditContext) string {
	ua := c.ua
	if ac.Transport != "" || ac.Tool != "" {
		ua += " (" + strings.TrimSpace(ac.Transport+"; tool="+ac.Tool) + ")"
	}
	return ua
}

// transportError maps a failed round trip to a typed error. Messages name
// the destination, never request headers.
func (c *Client) transportError(err error) error {
	var (
		uerr  *url.Error
		cverr *tls.CertificateVerificationError
		herr  x509.HostnameError
		uaerr x509.UnknownAuthorityError
	)
	switch {
	case errors.Is(err, errRedirect):
		return apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"the controller at %s answered with a redirect; refusing to follow it (set the URL to the console's final https address)", c.endpoint.URL)
	case errors.As(err, &cverr), errors.As(err, &herr), errors.As(err, &uaerr):
		return apiv1.Errorf(apiv1.CodeUnavailable,
			"TLS verification of %s failed (%s); fix the certificate or set $%s to the CA that issued it", c.endpoint.URL, tlsReason(err), EnvCAFile).
			WithDetail("retryable", "false")
	case errors.Is(err, context.Canceled):
		return apiv1.Wrap(apiv1.CodeCanceled, err, "request canceled")
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &uerr) && uerr.Timeout()):
		return apiv1.Errorf(apiv1.CodeDeadlineExceeded, "the controller at %s did not answer in time", c.endpoint.URL)
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "cannot reach the controller at %s: %s", c.endpoint.URL, netReason(err))
}

func tlsReason(err error) string {
	var (
		herr  x509.HostnameError
		uaerr x509.UnknownAuthorityError
	)
	switch {
	case errors.As(err, &herr):
		return "certificate is not valid for this host name"
	case errors.As(err, &uaerr):
		return "certificate signed by an unknown authority"
	}
	return "certificate rejected"
}

func netReason(err error) string {
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err.Error()
	}
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		return uerr.Err.Error()
	}
	return "connection failed"
}

// decodeAPIError turns a non-2xx answer into *apiv1.Error, keeping the
// controller's code, field and details and adding the HTTP status.
func decodeAPIError(status int, data []byte) error {
	var env apiv1.ErrorEnvelope
	if json.Unmarshal(data, &env) == nil && env.Error != nil && env.Error.Code != "" {
		return env.Error.WithDetail("http_status", strconv.Itoa(status))
	}
	code := apiv1.CodeInternal
	for c := range knownCodes {
		if c.HTTPStatus() == status {
			code = c
			break
		}
	}
	return apiv1.Errorf(code, "controller answered HTTP %d %s", status, http.StatusText(status)).
		WithDetail("http_status", strconv.Itoa(status))
}

// knownCodes maps statuses back to codes for answers without an envelope
// (a reverse proxy error page). Order does not matter: each status here
// has one code.
var knownCodes = map[apiv1.Code]bool{
	apiv1.CodeInvalidArgument: true, apiv1.CodeUnauthenticated: true, apiv1.CodePermissionDenied: true,
	apiv1.CodeNotFound: true, apiv1.CodeConflict: true, apiv1.CodeRevisionMismatch: true, apiv1.CodeFailedPrecondition: true,
	apiv1.CodeUnsupportedSchema: true, apiv1.CodeResourceExhausted: true, apiv1.CodeUnavailable: true,
	apiv1.CodeDeadlineExceeded: true, apiv1.CodeNotImplemented: true,
}

// Get is a convenience for GET requests.
func Get(ctx context.Context, c Controller, p string, q url.Values, out any) error {
	return c.Call(ctx, Request{Method: http.MethodGet, Path: p, Query: q}, out)
}

// String describes the client without the credential.
func (c *Client) String() string { return fmt.Sprintf("eridian controller %s", c.endpoint.URL) }

// encode returns the request body and its content type (nil, "": none).
func (r Request) encode() (io.Reader, string, error) {
	switch {
	case r.Raw != nil:
		return bytes.NewReader(r.Raw), "application/octet-stream", nil
	case r.Body != nil:
		b, err := json.Marshal(r.Body)
		if err != nil {
			return nil, "", apiv1.Wrap(apiv1.CodeInternal, err, "encode request")
		}
		return bytes.NewReader(b), "application/json", nil
	}
	return nil, "", nil
}

// addHeaders copies r.Header onto req (the caller sets the protected
// headers afterwards, so these never override them).
func (r Request) addHeaders(req *http.Request) {
	for k, vs := range r.Header {
		switch http.CanonicalHeaderKey(k) {
		case "Authorization", "Content-Type", "If-Match", "Content-Length", "Host", "Cookie":
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
}
