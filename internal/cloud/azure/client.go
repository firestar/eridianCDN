package azure

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// ARM API versions.
const (
	computeVersion       = "2024-07-01"
	skusVersion          = "2021-07-01"
	networkVersion       = "2024-05-01"
	resourcesVersion     = "2021-04-01"
	subscriptionsVersion = "2022-12-01"
	permissionsVersion   = "2022-04-01"
	pricesVersion        = "2023-01-01-preview"
	galleryVersionAPI    = "2023-07-03"
	marketplaceVersion   = "2021-01-01"
	// managementScope is the OAuth scope of Azure Resource Manager.
	managementScope = "https://management.azure.com/.default"
	maxBody         = 32 << 20
)

// apiError is an error answer from Entra ID (login), Resource Manager
// (arm), the Retail Prices API (prices), or a failed asynchronous
// operation (Status 0).
type apiError struct {
	Service string
	Status  int
	Code    string
	Message string
	// AADSTS is Entra ID's numeric sign-in error (from its description,
	// which is never passed on) to say which credential field is wrong.
	AADSTS string
}

var aadstsRe = regexp.MustCompile(`AADSTS(\d{4,9})`)

// loginHint names the credential field a rejected sign-in is about and
// how to fix it.
func loginHint(e *apiError) (field, hint string) {
	switch e.AADSTS {
	case "90002", "900023", "90013":
		return "data.tenant_id", "the directory (tenant) ID or domain was not found; copy it from Microsoft Entra ID → Overview"
	case "700016":
		return "data.client_id", "no application with this client ID exists in the directory; copy the Application (client) ID of the app registration"
	case "7000215", "7000222":
		return "data.client_secret", "paste the client secret's Value, not its Secret ID (Certificates & secrets shows both; the Value is shown only once), and check it has not expired"
	}
	return "", "check tenant_id and client_id, and paste the client secret's Value, not its Secret ID"
}

func (e *apiError) Error() string {
	return fmt.Sprintf("azure %s: %s: %s", e.Service, e.Code, e.Message)
}

func codeOf(err error) string {
	var e *apiError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func statusOf(err error) int {
	var e *apiError
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// Error codes by how the adapter treats them.
var (
	authCodes = set("AuthorizationFailed", "AuthenticationFailed", "InvalidAuthenticationToken",
		"InvalidAuthenticationTokenTenant", "ExpiredAuthenticationToken", "LinkedAuthorizationFailed",
		"LinkedAccessCheckFailed", "invalid_client", "unauthorized_client", "invalid_grant", "invalid_scope",
		"invalid_request", "access_denied", "RequestDisallowedByPolicy")
	preconditionCodes = set("SubscriptionNotFound", "SubscriptionNotRegistered", "MissingSubscriptionRegistration",
		"ReadOnlyDisabledSubscription", "DisallowedOperation", "ResourceGroupNotFound", "SubscriptionRequestsThrottled_Disabled")
	quotaCodes = set("QuotaExceeded", "ResourceQuotaExceeded", "PublicIPCountLimitReached", "OperationNotAllowedQuota",
		"MaxStorageAccountsCountPerSubscriptionExceeded", "NetworkInterfaceCountLimitReached", "DeploymentQuotaExceeded")
	retryCodes = set("TooManyRequests", "RetryableError", "InternalServerError", "ServiceUnavailable", "GatewayTimeout",
		"AnotherOperationInProgress", "OperationPreempted", "AllocationFailed", "ZonalAllocationFailed",
		"OverconstrainedAllocationRequest", "OverconstrainedZonalAllocationRequest", "NetworkingInternalOperationError",
		"InternalExecutionError", "InternalOperationError", "RetryableErrorDueToAnotherOperation", "Conflict",
		"temporarily_unavailable", "server_error", "OSProvisioningTimedOut", "ResourceGroupBeingDeleted",
		// Dependencies still being torn down (a NIC stays reserved for a
		// while after its VM is deleted).
		"NicReservedForAnotherVm", "InUseNetworkInterfaceCannotBeDeleted", "PublicIPAddressInUse",
		"InUseSubnetCannotBeDeleted")
	invalidCodes = set("InvalidParameter", "InvalidRequestContent", "InvalidRequestFormat", "InvalidTemplate",
		"InvalidTemplateDeployment", "BadRequest", "InvalidResourceReference", "NotFound", "ResourceNotFound",
		"SkuNotAvailable", "ImageNotFound", "PlatformImageNotFound", "InvalidResourceName", "PropertyChangeNotAllowed",
		"InvalidSubnetId", "SubnetNotFound", "VirtualNetworkNotFound", "InvalidResourceLocation", "LocationNotAvailableForResourceType",
		"VMMarketplaceInvalidInput", "MarketplacePurchaseEligibilityFailed", "ResourcePurchaseValidationFailed",
		"InvalidResourceType", "NoRegisteredProviderFound", "OperationNotAllowed", "InvalidApiVersionParameter",
		"BadRequestFormat", "UnsupportedResourceOperation", "ResourceTypeNotSupported")
)

func set(vs ...string) map[string]bool {
	m := make(map[string]bool, len(vs))
	for _, v := range vs {
		m[strings.ToLower(v)] = true
	}
	return m
}

func in(m map[string]bool, code string) bool { return m[strings.ToLower(code)] }

func retryable(err error) bool {
	if err == nil || cloud.IsPermanent(err) {
		return false
	}
	var e *apiError
	if errors.As(err, &e) {
		return e.Status == http.StatusTooManyRequests || e.Status >= 500 || (in(retryCodes, e.Code) && e.Status != 0)
	}
	var ae *apiv1.Error
	if errors.As(err, &ae) {
		return false
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// isQuota recognizes core and IP quota failures, which Azure often reports
// as OperationNotAllowed with a quota message.
func isQuota(e *apiError) bool {
	if in(quotaCodes, e.Code) {
		return true
	}
	m := strings.ToLower(e.Message)
	return strings.EqualFold(e.Code, "OperationNotAllowed") && (strings.Contains(m, "quota") || strings.Contains(m, "limit"))
}

// classify turns a transport or Azure error into the apiv1 error the engine
// sees, wrapped with cloud.Permanent when retrying cannot help. Sign-in
// failures never echo Entra ID's description.
func classify(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apiv1.NewError(apiv1.CodeDeadlineExceeded, "azure: request timed out")
	}
	var e *apiError
	if !errors.As(err, &e) {
		var ae *apiv1.Error
		if errors.As(err, &ae) {
			return err
		}
		return apiv1.Errorf(apiv1.CodeUnavailable, "azure: %s", trim(err.Error()))
	}
	msg := fmt.Sprintf("azure %s: %s: %s", e.Service, e.Code, trim(e.Message))
	switch {
	case e.Service == "login" && (e.Status == 400 || e.Status == 401 || e.Status == 403 || in(authCodes, e.Code)):
		field, hint := loginHint(e)
		ae := apiv1.Errorf(apiv1.CodePermissionDenied, "azure login: %s: the credentials were rejected; %s", e.Code, hint)
		if field != "" {
			ae = ae.WithField(field)
		}
		return cloud.Permanent(ae)
	case in(authCodes, e.Code) || e.Status == 401 || e.Status == 403:
		return cloud.Permanent(apiv1.NewError(apiv1.CodePermissionDenied, msg))
	case in(preconditionCodes, e.Code):
		return cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, msg))
	case isQuota(e):
		return cloud.Permanent(apiv1.NewError(apiv1.CodeResourceExhausted, msg))
	case e.Status == 429 || e.Status >= 500 || in(retryCodes, e.Code):
		return apiv1.NewError(apiv1.CodeUnavailable, msg)
	case in(invalidCodes, e.Code) || e.Status == 400 || e.Status == 404:
		return cloud.Permanent(apiv1.NewError(apiv1.CodeInvalidArgument, msg))
	default:
		// Unknown answers: let the engine's bounded job retries decide.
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

// armError decodes {"error":{"code","message","details":[…]}}. Wrapper
// codes (InvalidTemplateDeployment, DeploymentFailed) take the first
// detail's code when it is more specific, so quota and capacity failures
// are classified by their cause.
type armErrorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details []armErrorBody `json:"details"`
}

func (b armErrorBody) cause() (string, string) {
	code, msg := b.Code, b.Message
	for range 4 {
		w := strings.ToLower(code)
		if len(b.Details) == 0 || (w != "invalidtemplatedeployment" && w != "deploymentfailed" && w != "conflict" && w != "resourcedeploymentfailure" && w != "") {
			break
		}
		b = b.Details[0]
		if b.Code != "" {
			code, msg = b.Code, b.Message
		}
	}
	return code, msg
}

func decodeError(service string, status int, body []byte) *apiError {
	e := &apiError{Service: service, Status: status}
	var x struct {
		Error            json.RawMessage `json:"error"`
		Description      string          `json:"error_description"`
		Code             string          `json:"code"`
		Message          string          `json:"message"`
		LowerCaseMessage string          `json:"Message"`
	}
	if json.Unmarshal(body, &x) == nil {
		var inner armErrorBody
		if len(x.Error) > 0 && json.Unmarshal(x.Error, &inner) == nil {
			e.Code, e.Message = inner.cause()
		} else if len(x.Error) > 0 {
			// Entra ID: {"error":"invalid_client","error_description":…}
			_ = json.Unmarshal(x.Error, &e.Code)
			e.Message = "sign-in failed"
			if m := aadstsRe.FindStringSubmatch(x.Description); m != nil {
				e.AADSTS = m[1]
			}
		} else {
			e.Code, e.Message = x.Code, x.Message+x.LowerCaseMessage
		}
	}
	if e.Code == "" {
		e.Code, e.Message = fmt.Sprintf("HTTP%d", status), http.StatusText(status)
	}
	return e
}

// endpoints are the base URLs the adapter talks to.
type endpoints struct {
	login, management, prices string
}

// response is a decoded HTTP answer.
type response struct {
	status int
	header http.Header
	body   []byte
}

// client sends Azure requests with bounded retries of transient failures
// (429, 5xx, network). Every request it retries is idempotent: reads,
// PUTs of deterministically named resources and deployments, DELETEs.
type client struct {
	http      *http.Client
	ep        endpoints
	now       func() time.Time
	attempts  int
	backoff   time.Duration
	poll      time.Duration
	maxPoll   time.Duration
	userAgent string

	mu     sync.Mutex
	tokens map[string]cachedToken // by credential hash
}

type cachedToken struct {
	value   string
	expires time.Time
}

func (c *client) sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryAfter reads a Retry-After header in seconds, capped by maxPoll.
func (c *client) retryAfter(h http.Header, def time.Duration) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && s >= 0 {
		return min(max(time.Duration(s)*time.Second, def), c.maxPoll)
	}
	return def
}

func (c *client) send(ctx context.Context, service string, build func() (*http.Request, error), auth func(bool) (string, error)) (response, error) {
	var last error
	refreshed := false
	var wait time.Duration
	for attempt := 0; attempt < c.attempts; attempt++ {
		if attempt > 0 {
			d := c.backoff << (attempt - 1)
			d = max(d/2+rand.N(d/2+1), wait)
			if err := c.sleep(ctx, d); err != nil {
				return response{}, err
			}
		}
		req, err := build()
		if err != nil {
			return response{}, err
		}
		req = req.WithContext(ctx)
		req.Header.Set("User-Agent", c.userAgent)
		req.Header.Set("Accept", "application/json")
		if auth != nil {
			tok, err := auth(false)
			if err != nil {
				return response{}, err
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return response{}, ctx.Err()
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
		r := response{status: res.StatusCode, header: res.Header, body: b}
		if r.status/100 == 2 {
			return r, nil
		}
		e := decodeError(service, r.status, b)
		if r.status == http.StatusUnauthorized && auth != nil && !refreshed && in(set("InvalidAuthenticationToken", "ExpiredAuthenticationToken"), e.Code) {
			// The cached token expired early or was revoked: sign in again once.
			refreshed = true
			if _, err := auth(true); err != nil {
				return response{}, err
			}
			attempt--
			continue
		}
		last = e
		if !retryable(e) {
			return r, e
		}
		wait = c.retryAfter(res.Header, 0)
	}
	return response{}, last
}

// token returns a management-plane access token (client credentials
// grant), cached until five minutes before it expires.
func (c *client) token(ctx context.Context, ck string, cr Credential, refresh bool) (string, error) {
	c.mu.Lock()
	if t, ok := c.tokens[ck]; ok && !refresh && c.now().Before(t.expires) {
		c.mu.Unlock()
		return t.value, nil
	}
	c.mu.Unlock()
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {cr.ClientID},
		"client_secret": {cr.ClientSecret}, "scope": {managementScope}}
	body := []byte(form.Encode())
	endpoint := strings.TrimRight(c.ep.login, "/") + "/" + url.PathEscape(cr.TenantID) + "/oauth2/v2.0/token"
	r, err := c.send(ctx, "login", func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req, err
	}, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"` // number or string
	}
	if json.Unmarshal(r.body, &out) != nil || out.AccessToken == "" {
		return "", &apiError{Service: "login", Status: 502, Code: "server_error", Message: "malformed token response"}
	}
	secs, _ := strconv.Atoi(strings.Trim(string(out.ExpiresIn), `"`))
	if secs <= 0 {
		secs = 3600
	}
	ttl := time.Duration(secs)*time.Second - 5*time.Minute
	if ttl < time.Minute {
		ttl = time.Minute
	}
	c.mu.Lock()
	c.tokens[ck] = cachedToken{value: out.AccessToken, expires: c.now().Add(ttl)}
	c.mu.Unlock()
	return out.AccessToken, nil
}

// session is a parsed credential with its resolved subscription.
type session struct {
	ck   string
	cred Credential
	sub  string // subscription ID
	c    *client
}

func (s *session) auth(ctx context.Context) func(bool) (string, error) {
	return func(refresh bool) (string, error) { return s.c.token(ctx, s.ck, s.cred, refresh) }
}

// armURL builds a management URL from a resource path and query.
func (s *session) armURL(path string, q url.Values) string {
	return strings.TrimRight(s.c.ep.management, "/") + path + "?" + q.Encode()
}

// do sends one ARM request and decodes a JSON answer into out (when not
// nil). A 404 is returned as an *apiError with Status 404.
func (s *session) do(ctx context.Context, method, path string, q url.Values, in, out any) (response, error) {
	return s.doURL(ctx, method, s.armURL(path, q), in, out)
}

func (s *session) doURL(ctx context.Context, method, u string, in, out any) (response, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return response{}, err
		}
	}
	r, err := s.c.send(ctx, "arm", func() (*http.Request, error) {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, u, rd)
		if err == nil && body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, err
	}, s.auth(ctx))
	if err != nil {
		return r, err
	}
	if out != nil && len(bytes.TrimSpace(r.body)) > 0 {
		if err := json.Unmarshal(r.body, out); err != nil {
			return r, &apiError{Service: "arm", Status: 502, Code: "InternalServerError", Message: "malformed response: " + err.Error()}
		}
	}
	return r, nil
}

// Page bounds: ARM lists (SKUs of a location: a few pages) and Retail
// Prices pages; a longer list fails instead of being cut silently.
const (
	maxPages      = 200
	maxPricePages = 1000
)

// list follows nextLink pages, calling each with the raw value array.
func (s *session) list(ctx context.Context, path string, q url.Values, each func(json.RawMessage) error) error {
	u := s.armURL(path, q)
	for range maxPages {
		var page struct {
			Value    []json.RawMessage `json:"value"`
			NextLink string            `json:"nextLink"`
		}
		if _, err := s.doURL(ctx, http.MethodGet, u, nil, &page); err != nil {
			return err
		}
		for _, v := range page.Value {
			if err := each(v); err != nil {
				return err
			}
		}
		if page.NextLink == "" {
			return nil
		}
		if !s.sameHost(page.NextLink) {
			return &apiError{Service: "arm", Status: 502, Code: "InternalServerError", Message: "nextLink points outside Resource Manager"}
		}
		u = page.NextLink
	}
	return &apiError{Service: "arm", Status: 502, Code: "InternalServerError", Message: fmt.Sprintf("more than %d result pages", maxPages)}
}

// sameHost guards bearer tokens: polling and paging links are only
// followed on the management endpoint.
func (s *session) sameHost(link string) bool {
	a, err1 := url.Parse(link)
	b, err2 := url.Parse(s.c.ep.management)
	return err1 == nil && err2 == nil && a.Scheme == b.Scheme && strings.EqualFold(a.Host, b.Host)
}

// wait completes a long-running operation started by r: it polls the
// Azure-AsyncOperation URL (status Succeeded/Failed/Canceled) or the
// Location URL (202 until done) until ctx ends. A failed operation is an
// *apiError with Status 0 and the operation's error code.
func (s *session) wait(ctx context.Context, r response) error {
	if r.status != http.StatusAccepted && r.status != http.StatusCreated && r.status != http.StatusOK {
		return nil
	}
	op := r.header.Get("Azure-AsyncOperation")
	loc := r.header.Get("Location")
	if op == "" && (loc == "" || r.status != http.StatusAccepted) {
		return nil
	}
	interval := s.c.retryAfter(r.header, s.c.poll)
	for {
		if err := s.c.sleep(ctx, interval); err != nil {
			return err
		}
		if op != "" {
			if !s.sameHost(op) {
				return &apiError{Service: "arm", Status: 502, Code: "InternalServerError", Message: "operation URL points outside Resource Manager"}
			}
			var st struct {
				Status string       `json:"status"`
				Error  armErrorBody `json:"error"`
			}
			pr, err := s.doURL(ctx, http.MethodGet, op, nil, &st)
			if err != nil {
				return err
			}
			switch strings.ToLower(st.Status) {
			case "succeeded":
				return nil
			case "failed", "canceled", "cancelled":
				code, msg := st.Error.cause()
				if code == "" {
					code, msg = "OperationFailed", "operation "+strings.ToLower(st.Status)
				}
				return &apiError{Service: "arm", Code: code, Message: msg}
			}
			interval = s.c.retryAfter(pr.header, s.c.poll)
			continue
		}
		if !s.sameHost(loc) {
			return &apiError{Service: "arm", Status: 502, Code: "InternalServerError", Message: "operation URL points outside Resource Manager"}
		}
		pr, err := s.doURL(ctx, http.MethodGet, loc, nil, nil)
		if err != nil {
			return err
		}
		if pr.status != http.StatusAccepted {
			return nil
		}
		interval = s.c.retryAfter(pr.header, s.c.poll)
	}
}

// prices reads the public Retail Prices API (no credentials), following
// NextPageLink (100 items per page: a location's VM meters take dozens
// of pages).
func (c *client) retailPrices(ctx context.Context, filter string, each func(retailItem)) error {
	u := strings.TrimRight(c.ep.prices, "/") + "/api/retail/prices?" + url.Values{"api-version": {pricesVersion}, "$filter": {filter}}.Encode()
	base, _ := url.Parse(c.ep.prices)
	for range maxPricePages {
		r, err := c.send(ctx, "prices", func() (*http.Request, error) { return http.NewRequest(http.MethodGet, u, nil) }, nil)
		if err != nil {
			return err
		}
		var page struct {
			Items        []retailItem `json:"Items"`
			NextPageLink string       `json:"NextPageLink"`
		}
		if err := json.Unmarshal(r.body, &page); err != nil {
			return &apiError{Service: "prices", Status: 502, Code: "InternalServerError", Message: "malformed response: " + err.Error()}
		}
		for _, it := range page.Items {
			each(it)
		}
		if page.NextPageLink == "" {
			return nil
		}
		next, err := url.Parse(page.NextPageLink)
		if err != nil || base == nil || next.Host != base.Host {
			return &apiError{Service: "prices", Status: 502, Code: "InternalServerError", Message: "NextPageLink points elsewhere"}
		}
		u = page.NextPageLink
	}
	return &apiError{Service: "prices", Status: 502, Code: "InternalServerError", Message: fmt.Sprintf("more than %d price pages", maxPricePages)}
}

type retailItem struct {
	Currency      string      `json:"currencyCode"`
	RetailPrice   json.Number `json:"retailPrice"`
	ArmRegionName string      `json:"armRegionName"`
	ArmSkuName    string      `json:"armSkuName"`
	SkuName       string      `json:"skuName"`
	ProductName   string      `json:"productName"`
	MeterName     string      `json:"meterName"`
	Unit          string      `json:"unitOfMeasure"`
	Type          string      `json:"type"`
}
