package gcp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/cloud"
)

const (
	cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
	jwtBearerGrant     = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	// computeServiceID is Compute Engine's service in the Cloud Billing
	// Catalog API.
	computeServiceID = "6F81-5844-456A"
	maxBody          = 32 << 20
)

// defaultEndpoint returns the public base URL of service: "oauth2" is the
// token URL itself, the others are REST roots ending in "/".
func defaultEndpoint(service string) string {
	switch service {
	case "oauth2":
		return "https://oauth2.googleapis.com/token"
	case "compute":
		return "https://compute.googleapis.com/compute/v1/"
	case "crm":
		return "https://cloudresourcemanager.googleapis.com/v1/"
	case "billing":
		return "https://cloudbilling.googleapis.com/v1/"
	}
	return "https://invalid.invalid/"
}

// apiError is an error answer from a Google API, an OAuth error, or a
// failed Compute Engine operation.
type apiError struct {
	Service string
	Status  int    // HTTP status (operation: httpErrorStatusCode)
	Reason  string // ErrorInfo / errors[].reason, operation error code, OAuth error
	State   string // google.rpc status, e.g. PERMISSION_DENIED
	Message string
}

func (e *apiError) code() string {
	switch {
	case e.Reason != "":
		return e.Reason
	case e.State != "":
		return e.State
	}
	return fmt.Sprintf("HTTP%d", e.Status)
}

func (e *apiError) Error() string {
	return fmt.Sprintf("gcp %s: %s: %s", e.Service, e.code(), e.Message)
}

func asAPI(err error) *apiError {
	var e *apiError
	if errors.As(err, &e) {
		return e
	}
	return nil
}

func reasonOf(err error) string {
	if e := asAPI(err); e != nil {
		return e.Reason
	}
	return ""
}

func statusOf(err error) int {
	if e := asAPI(err); e != nil {
		return e.Status
	}
	return 0
}

func set(vs ...string) map[string]bool {
	m := make(map[string]bool, len(vs))
	for _, v := range vs {
		m[v] = true
	}
	return m
}

// Error reasons by how the adapter treats them.
var (
	quotaReasons = set("quotaExceeded", "QUOTA_EXCEEDED", "ZONE_QUOTA_EXCEEDED", "REGION_QUOTA_EXCEEDED")
	retryReasons = set("rateLimitExceeded", "userRateLimitExceeded", "RATE_LIMIT_EXCEEDED", "backendError",
		"internalError", "INTERNAL_ERROR", "ZONE_RESOURCE_POOL_EXHAUSTED", "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS",
		"RESOURCE_POOL_EXHAUSTED", "resourceNotReady", "RESOURCE_NOT_READY", "UNAVAILABLE", "serviceUnavailable",
		"TIMEOUT", "malformed")
	authReasons = set("forbidden", "insufficientPermissions", "accessNotConfigured", "SERVICE_DISABLED",
		"ACCESS_TOKEN_SCOPE_INSUFFICIENT", "IAM_PERMISSION_DENIED", "authError", "unauthorized", "invalid_grant",
		"invalid_client", "unauthorized_client", "access_denied", "CONSUMER_INVALID", "USER_PROJECT_DENIED",
		"BILLING_DISABLED", "accountDisabled")
	invalidReasons = set("invalid", "invalidParameter", "badRequest", "required", "notFound", "RESOURCE_NOT_FOUND",
		"INVALID_FIELD_VALUE", "INVALID_ARGUMENT", "INVALID_USAGE", "UNSUPPORTED_OPERATION", "alreadyExists",
		"RESOURCE_ALREADY_EXISTS", "conflict", "IMAGE_NOT_FOUND", "UNSUPPORTED_DISK_TYPE")
)

func serviceDisabled(err error) bool {
	r := reasonOf(err)
	return r == "SERVICE_DISABLED" || r == "accessNotConfigured"
}

func retryable(err error) bool {
	if err == nil || cloud.IsPermanent(err) {
		return false
	}
	if e := asAPI(err); e != nil {
		if quotaReasons[e.Reason] {
			return false
		}
		return retryReasons[e.Reason] || e.Status >= 500 || e.Status == 429
	}
	var ae *apiv1.Error
	if errors.As(err, &ae) {
		return false
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// classify turns a transport or Google error into the apiv1 error the
// engine sees, wrapped with cloud.Permanent when retrying cannot help.
func classify(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apiv1.NewError(apiv1.CodeDeadlineExceeded, "gcp: request timed out")
	}
	e := asAPI(err)
	if e == nil {
		var ae *apiv1.Error
		if errors.As(err, &ae) {
			return err
		}
		return apiv1.Errorf(apiv1.CodeUnavailable, "gcp: %s", trim(err.Error()))
	}
	msg := fmt.Sprintf("gcp %s: %s: %s", e.Service, e.code(), trim(e.Message))
	switch {
	case quotaReasons[e.Reason]:
		return cloud.Permanent(apiv1.NewError(apiv1.CodeResourceExhausted, msg))
	case retryReasons[e.Reason] || e.Status >= 500 || e.Status == 429:
		return apiv1.NewError(apiv1.CodeUnavailable, msg)
	case e.Status == 401 || e.Status == 403 || authReasons[e.Reason] || e.State == "PERMISSION_DENIED" || e.State == "UNAUTHENTICATED":
		return cloud.Permanent(apiv1.Errorf(apiv1.CodePermissionDenied,
			"gcp %s: %s: the credentials were rejected or lack a permission (%s)", e.Service, e.code(), trim(e.Message)))
	case invalidReasons[e.Reason] || e.Status == 400 || e.Status == 404 || e.Status == 409:
		return cloud.Permanent(apiv1.NewError(apiv1.CodeInvalidArgument, msg))
	default:
		return apiv1.NewError(apiv1.CodeUnavailable, msg)
	}
}

func trim(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// googleError decodes a Google API error body.
func googleError(service string, status int, b []byte) error {
	var x struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Details []struct {
				Type   string `json:"@type"`
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	e := &apiError{Service: service, Status: status}
	if json.Unmarshal(b, &x) == nil {
		e.Message, e.State = x.Error.Message, x.Error.Status
		if len(x.Error.Errors) > 0 {
			e.Reason = x.Error.Errors[0].Reason
		}
		for _, d := range x.Error.Details {
			if d.Reason != "" && strings.HasSuffix(d.Type, "google.rpc.ErrorInfo") && (e.Reason == "" || d.Reason == "SERVICE_DISABLED") {
				e.Reason = d.Reason
			}
		}
	}
	if e.Message == "" {
		e.Message = http.StatusText(status)
	}
	return e
}

// flexInt decodes int64 fields Google encodes as JSON strings.
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	*f = flexInt(n)
	return err
}

type cachedToken struct {
	token   string
	expires time.Time
}

// client sends authenticated requests with bounded retries of transient
// failures (rate limits, 5xx, network). Every request it retries is
// idempotent: reads, deletes, operation waits, and instance inserts (the
// instance name derives from the engine token, so a repeat answers
// alreadyExists instead of creating another).
type client struct {
	http     *http.Client
	endpoint func(service string) string
	now      func() time.Time
	attempts int
	backoff  time.Duration

	mu     sync.Mutex
	tokens map[string]cachedToken // by credential hash
}

func (c *client) send(ctx context.Context, build func() (*http.Request, error), decode func(status int, body []byte) error) error {
	var last error
	for attempt := 0; attempt < c.attempts; attempt++ {
		if attempt > 0 {
			d := c.backoff << (attempt - 1)
			d = d/2 + mrand.N(d/2+1)
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
		}
		req, err := build()
		if err != nil {
			return err
		}
		res, err := c.http.Do(req.WithContext(ctx))
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = err
			continue
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
		res.Body.Close()
		if err != nil {
			last = err
			continue
		}
		last = decode(res.StatusCode, b)
		if !retryable(last) {
			return last
		}
	}
	return last
}

// assertion is the signed JWT exchanged for an access token
// (service-account flow, RFC 7523).
func (a *account) assertion(aud string, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	hdr := map[string]string{"alg": "RS256", "typ": "JWT"}
	if a.PrivateKeyID != "" {
		hdr["kid"] = a.PrivateKeyID
	}
	h, _ := json.Marshal(hdr)
	cl, _ := json.Marshal(map[string]any{"iss": a.ClientEmail, "scope": cloudPlatformScope, "aud": aud,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	si := enc.EncodeToString(h) + "." + enc.EncodeToString(cl)
	sum := sha256.Sum256([]byte(si))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return si + "." + enc.EncodeToString(sig), nil
}

// token returns a cached access token for the account, minting a new one
// when it expires (or refresh is set).
func (c *client) token(ctx context.Context, a *account, refresh bool) (string, error) {
	c.mu.Lock()
	if t, ok := c.tokens[a.ck]; ok && !refresh && c.now().Before(t.expires) {
		c.mu.Unlock()
		return t.token, nil
	}
	c.mu.Unlock()
	tokenURL := c.endpoint("oauth2")
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	err := c.send(ctx, func() (*http.Request, error) {
		assertion, err := a.assertion(tokenURL, c.now())
		if err != nil {
			return nil, err
		}
		form := url.Values{"grant_type": {jwtBearerGrant}, "assertion": {assertion}}
		req, err := http.NewRequest(http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req, nil
	}, func(status int, b []byte) error {
		if status/100 != 2 {
			var x struct {
				Error       string `json:"error"`
				Description string `json:"error_description"`
			}
			e := &apiError{Service: "oauth2", Status: status}
			if json.Unmarshal(b, &x) == nil {
				e.Reason, e.Message = x.Error, x.Description
			}
			if e.Message == "" {
				e.Message = http.StatusText(status)
			}
			return e
		}
		if err := json.Unmarshal(b, &out); err != nil || out.AccessToken == "" {
			return &apiError{Service: "oauth2", Status: 502, Reason: "malformed", Message: "malformed token response"}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 2*time.Minute {
		ttl = 2 * time.Minute
	}
	c.mu.Lock()
	c.tokens[a.ck] = cachedToken{token: out.AccessToken, expires: c.now().Add(ttl - time.Minute)}
	c.mu.Unlock()
	return out.AccessToken, nil
}

// do calls a Google REST API with the account's access token and decodes
// the JSON answer into out. A 401 refreshes the token once.
func (c *client) do(ctx context.Context, a *account, service, method, path string, q url.Values, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	u := c.endpoint(service) + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	call := func(tok string) error {
		return c.send(ctx, func() (*http.Request, error) {
			var r io.Reader
			if body != nil {
				r = bytes.NewReader(body)
			}
			req, err := http.NewRequest(method, u, r)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			return req, nil
		}, func(status int, b []byte) error {
			if status/100 != 2 {
				return googleError(service, status, b)
			}
			if out == nil || len(bytes.TrimSpace(b)) == 0 {
				return nil
			}
			if err := json.Unmarshal(b, out); err != nil {
				return &apiError{Service: service, Status: 502, Reason: "malformed", Message: "malformed response: " + err.Error()}
			}
			return nil
		})
	}
	tok, err := c.token(ctx, a, false)
	if err != nil {
		return err
	}
	err = call(tok)
	if statusOf(err) == 401 {
		if tok, err = c.token(ctx, a, true); err != nil {
			return err
		}
		err = call(tok)
	}
	return err
}

// operation is a Compute Engine zone operation.
type operation struct {
	Name                string `json:"name"`
	Status              string `json:"status"` // PENDING, RUNNING, DONE
	HTTPErrorStatusCode int    `json:"httpErrorStatusCode"`
	Error               *struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error"`
}

func (op operation) err() error {
	if op.Error == nil || len(op.Error.Errors) == 0 {
		return nil
	}
	e := op.Error.Errors[0]
	return &apiError{Service: "compute", Status: op.HTTPErrorStatusCode, Reason: e.Code, Message: e.Message}
}
