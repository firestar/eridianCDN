// Package restapi is the shared HTTP client of the token-API cloud
// adapters (contract v49: Hetzner Cloud, DigitalOcean, Vultr, Akamai
// Linode; OVHcloud's OpenStack APIs after Keystone). It gives every
// adapter the same behaviour:
//
//   - one base URL (https; plain http only on loopback for mocks) and no
//     redirects: a redirect is an error, so a credential is never sent to
//     another host;
//   - a timeout per request and a bounded response size;
//   - retries with backoff for retryable failures (network errors, 429
//     with Retry-After, 5xx), only for idempotent methods except 429,
//     which providers return before doing anything;
//   - HTTP status mapped to apiv1 codes, permanent ones marked with
//     cloud.Permanent;
//   - the token and any other secret removed from every error message;
//   - page- and cursor-based paging helpers with a page limit.
package restapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Defaults.
const (
	DefaultTimeout    = 30 * time.Second
	DefaultRetries    = 4
	DefaultBackoff    = 500 * time.Millisecond
	MaxBackoff        = 30 * time.Second
	DefaultMaxBody    = 32 << 20
	maxErrorBody      = 64 << 10
	DefaultMaxPages   = 1000
	maxRetryAfterWait = 2 * time.Minute
)

// Options configure a Client.
type Options struct {
	// Provider names the provider in errors ("hetzner").
	Provider apiv1.CloudProvider
	// BaseURL is the API root ("https://api.hetzner.cloud/v1").
	BaseURL string
	// Token is sent as "Authorization: Bearer <token>" unless Auth is set.
	Token string
	// Auth, when set, authenticates each request instead (OpenStack
	// X-Auth-Token). It must only set headers.
	Auth func(r *http.Request)
	// Secrets are more values to remove from errors (passwords, tokens
	// obtained at run time).
	Secrets []string
	// HTTPClient is the transport (nil: a default client). Its
	// CheckRedirect is replaced: redirects are always refused.
	HTTPClient *http.Client
	// Timeout bounds one request (default 30 s); Retries the retries of a
	// retryable failure (default 4; -1: none); Backoff the first wait
	// (doubling up to 30 s); MaxBody the response size (default 32 MiB).
	Timeout time.Duration
	Retries int
	Backoff time.Duration
	MaxBody int64
	// UserAgent defaults to "eridian-controller".
	UserAgent string
	// ErrorMessage extracts the provider's message from an error body
	// ("" for the generic extractor).
	ErrorMessage func(status int, body []byte) string
	// Sleep waits between retries (tests; nil: a timer honoring ctx).
	Sleep func(ctx context.Context, d time.Duration) error
}

// Client calls one provider API.
type Client struct {
	o    Options
	base *url.URL
	hc   *http.Client
}

// New checks the options and returns a client.
func New(o Options) (*Client, error) {
	u, err := url.Parse(strings.TrimSuffix(o.BaseURL, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("restapi: base URL %q is not an absolute URL", o.BaseURL)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
		return nil, fmt.Errorf("restapi: base URL %q must use https", o.BaseURL)
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Retries == 0 {
		o.Retries = DefaultRetries
	} else if o.Retries < 0 {
		o.Retries = 0
	}
	if o.Backoff <= 0 {
		o.Backoff = DefaultBackoff
	}
	if o.MaxBody <= 0 {
		o.MaxBody = DefaultMaxBody
	}
	if o.UserAgent == "" {
		o.UserAgent = "eridian-controller"
	}
	if o.Sleep == nil {
		o.Sleep = sleep
	}
	hc := &http.Client{}
	if o.HTTPClient != nil {
		cp := *o.HTTPClient
		hc = &cp
	}
	// Never follow a redirect: it could carry the credential elsewhere.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	hc.Timeout = 0 // per request through the context
	return &Client{o: o, base: u, hc: hc}, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Error is a failed call. Its message never contains a secret.
type Error struct {
	Provider   apiv1.CloudProvider
	Method     string
	Path       string
	Status     int // 0: no HTTP answer
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("%s API %s %s: %s", e.Provider, e.Method, e.Path, e.Message)
	}
	return fmt.Sprintf("%s API %s %s: HTTP %d: %s", e.Provider, e.Method, e.Path, e.Status, e.Message)
}

// Code maps the status to an apiv1 code.
func (e *Error) Code() apiv1.Code {
	switch {
	case e.Status == 0:
		return apiv1.CodeUnavailable
	case e.Status == http.StatusBadRequest || e.Status == http.StatusUnprocessableEntity:
		return apiv1.CodeInvalidArgument
	case e.Status == http.StatusUnauthorized:
		return apiv1.CodeFailedPrecondition // the credential was rejected
	case e.Status == http.StatusForbidden:
		return apiv1.CodePermissionDenied
	case e.Status == http.StatusNotFound:
		return apiv1.CodeNotFound
	case e.Status == http.StatusConflict:
		return apiv1.CodeConflict
	case e.Status == http.StatusTooManyRequests:
		return apiv1.CodeResourceExhausted
	case e.Status == http.StatusRequestTimeout || e.Status >= 500:
		return apiv1.CodeUnavailable
	case e.Status >= 300 && e.Status < 400:
		return apiv1.CodeFailedPrecondition // a redirect: refused
	}
	return apiv1.CodeFailedPrecondition
}

// Retryable reports whether retrying may help (network errors, 408,
// 423 locked, 429, 5xx except 501).
func (e *Error) Retryable() bool {
	switch {
	case e.Status == 0, e.Status == http.StatusRequestTimeout, e.Status == http.StatusLocked, e.Status == http.StatusTooManyRequests:
		return true
	case e.Status >= 500 && e.Status != http.StatusNotImplemented:
		return true
	}
	return false
}

// API returns err as an *apiv1.Error with the mapped code, marked
// permanent unless retryable. Adapters return it from Provider methods.
func (e *Error) API() error {
	ae := apiv1.NewError(e.Code(), e.Error()).WithDetail("http_status", strconv.Itoa(e.Status))
	if e.Retryable() {
		return ae
	}
	return cloud.Permanent(ae)
}

// AsError returns the *Error inside err.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

// Status returns the HTTP status of err (0 when none).
func Status(err error) int {
	if e, ok := AsError(err); ok {
		return e.Status
	}
	return 0
}

// Redact removes the client's secrets from s.
func (c *Client) Redact(s string) string {
	for _, sec := range append([]string{c.o.Token}, c.o.Secrets...) {
		if len(sec) >= 4 {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}

// idempotent methods may be retried after any retryable failure.
func idempotent(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodPut || m == http.MethodDelete || m == http.MethodOptions
}

// Do sends one request (retried as described in the package comment) and
// decodes a JSON answer into out (nil: discarded). in is sent as JSON when
// not nil. path is relative to the base URL ("/servers").
func (c *Client) Do(ctx context.Context, method, path string, q url.Values, in, out any) error {
	_, err := c.DoStatus(ctx, method, path, q, in, out)
	return err
}

// DoStatus is Do returning the HTTP status of the answer.
func (c *Client) DoStatus(ctx context.Context, method, path string, q url.Values, in, out any) (int, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return 0, fmt.Errorf("restapi: encode request: %w", err)
		}
	}
	u, err := c.url(path, q)
	if err != nil {
		return 0, err
	}
	wait := c.o.Backoff
	for attempt := 0; ; attempt++ {
		status, data, err := c.once(ctx, method, u, path, body)
		if err == nil {
			if out != nil && len(bytes.TrimSpace(data)) > 0 {
				if derr := json.Unmarshal(data, out); derr != nil {
					return status, &Error{Provider: c.o.Provider, Method: method, Path: path, Status: status,
						Message: "the answer is not the expected JSON"}
				}
			}
			return status, nil
		}
		e, _ := AsError(err)
		if ctx.Err() != nil || e == nil || !e.Retryable() || attempt >= c.o.Retries ||
			(!idempotent(method) && e.Status != http.StatusTooManyRequests) {
			return status, err
		}
		d := wait
		if e.RetryAfter > 0 {
			d = min(e.RetryAfter, maxRetryAfterWait)
		}
		if serr := c.o.Sleep(ctx, d); serr != nil {
			return status, err
		}
		wait = min(wait*2, MaxBackoff)
	}
}

// url joins path to the base; the result must stay on the base host.
func (c *Client) url(path string, q url.Values) (*url.URL, error) {
	if !strings.HasPrefix(path, "/") || strings.Contains(path, "//") || strings.ContainsAny(path, "?#\\") {
		return nil, fmt.Errorf("restapi: path %q must be absolute without a query", path)
	}
	u := *c.base
	u.Path = c.base.Path + path
	u.RawPath = ""
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	return &u, nil
}

func (c *Client) once(ctx context.Context, method string, u *url.URL, path string, body []byte) (int, []byte, error) {
	rctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(rctx, method, u.String(), rd)
	if err != nil {
		return 0, nil, &Error{Provider: c.o.Provider, Method: method, Path: path, Message: c.Redact(err.Error())}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.o.UserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.o.Auth != nil {
		c.o.Auth(req)
	} else if c.o.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.o.Token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		msg := err.Error()
		var ue *url.Error
		if errors.As(err, &ue) {
			msg = ue.Err.Error() // without the URL
		}
		return 0, nil, &Error{Provider: c.o.Provider, Method: method, Path: path, Message: c.Redact(msg)}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, nil, &Error{Provider: c.o.Provider, Method: method, Path: path, Status: resp.StatusCode,
			Message: "the API answered with a redirect; it is not followed so the credential stays with " + c.base.Host}
	}
	limit := c.o.MaxBody
	if resp.StatusCode >= 400 {
		limit = maxErrorBody
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp.StatusCode, nil, &Error{Provider: c.o.Provider, Method: method, Path: path, Status: 0, Message: c.Redact(err.Error())}
	}
	if int64(len(data)) > limit && resp.StatusCode < 400 {
		return resp.StatusCode, nil, &Error{Provider: c.o.Provider, Method: method, Path: path, Status: resp.StatusCode,
			Message: fmt.Sprintf("the answer is larger than %d bytes", limit)}
	}
	if resp.StatusCode >= 400 {
		msg := ""
		if c.o.ErrorMessage != nil {
			msg = c.o.ErrorMessage(resp.StatusCode, data)
		}
		if msg == "" {
			msg = Message(data)
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return resp.StatusCode, nil, &Error{Provider: c.o.Provider, Method: method, Path: path, Status: resp.StatusCode,
			Message: c.Redact(trim(msg)), RetryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	return resp.StatusCode, data, nil
}

// retryAfter parses Retry-After (seconds or an HTTP date).
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func trim(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// Message extracts a message from the error bodies of the supported
// providers: {"error":{"message"}} (Hetzner), {"message"} (DigitalOcean),
// {"error":"..."} (Vultr), {"errors":[{"reason","field"}]} (Linode) and
// {"<kind>":{"message"}} (OpenStack).
func Message(body []byte) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	str := func(raw json.RawMessage) string {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	if raw, ok := m["error"]; ok {
		if s := str(raw); s != "" {
			return s
		}
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Message != "" {
			if e.Code != "" {
				return e.Code + ": " + e.Message
			}
			return e.Message
		}
	}
	if raw, ok := m["errors"]; ok {
		var list []struct {
			Reason string `json:"reason"`
			Field  string `json:"field"`
		}
		if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
			var parts []string
			for _, e := range list {
				if e.Field != "" {
					parts = append(parts, e.Field+": "+e.Reason)
				} else {
					parts = append(parts, e.Reason)
				}
			}
			return strings.Join(parts, "; ")
		}
	}
	if s := str(m["message"]); s != "" {
		return s
	}
	for _, raw := range m { // OpenStack: {"badRequest": {"message": ...}}
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Message != "" {
			return e.Message
		}
	}
	return ""
}

// Pages calls fetch for pages 1, 2, … until it reports no more pages, at
// most max pages (default DefaultMaxPages; more is an error).
func Pages(ctx context.Context, max int, fetch func(ctx context.Context, page int) (more bool, err error)) error {
	if max <= 0 {
		max = DefaultMaxPages
	}
	for page := 1; ; page++ {
		if page > max {
			return fmt.Errorf("restapi: more than %d pages", max)
		}
		more, err := fetch(ctx, page)
		if err != nil || !more {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// Cursor calls fetch with "" and then each returned cursor until it is
// empty, at most max pages. A cursor repeated is an error (a loop).
func Cursor(ctx context.Context, max int, fetch func(ctx context.Context, cursor string) (next string, err error)) error {
	if max <= 0 {
		max = DefaultMaxPages
	}
	seen := map[string]bool{}
	cur := ""
	for n := 1; ; n++ {
		if n > max {
			return fmt.Errorf("restapi: more than %d pages", max)
		}
		next, err := fetch(ctx, cur)
		if err != nil || next == "" {
			return err
		}
		if seen[next] {
			return fmt.Errorf("restapi: the API repeated page cursor %q", next)
		}
		seen[next] = true
		cur = next
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}
