package linode

import (
	"net/http"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Error mapping. Linode answers {"errors":[{"reason","field"}]}; restapi
// extracts the reasons (never the token: it is redacted from every
// message). The reasons the API documents per status (techdocs "Errors"):
// 401 the token is invalid or expired, or (with the reason "Your OAuth
// token is not authorized to use this endpoint") it lacks the scope; 403 a
// restricted user lacks the grant; 429 the rate limit (Retry-After). The
// texts of the account-limit and sold-out reasons are not documented: they
// are recognised by keyword (unverified until a real account shows them)
// and otherwise stay invalid_argument with the API's own reason.

// Reason substrings (lower case).
var (
	scopeReasons    = []string{"not authorized to use this endpoint", "oauth scope", "scope"}
	limitReasons    = []string{"limit", "quota", "maximum number"}
	soldOutReasons  = []string{"sold out", "not available in", "unavailable in", "capacity", "no longer available"}
	labelTaken      = []string{"label must be unique", "already in use", "already exists"}
	interfaceErrors = []string{"interface_generation", "interfaces", "linode interfaces", "legacy"}
)

func has(s string, subs []string) bool {
	s = strings.ToLower(s)
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// classify turns a restapi error into the adapter's error: an *apiv1.Error
// with a clear text, permanent unless retrying can help.
func classify(err error) error {
	e, ok := restapi.AsError(err)
	if !ok {
		if err == nil || cloud.IsPermanent(err) {
			return err
		}
		return apiv1.NewError(apiv1.CodeUnavailable, "linode: "+err.Error())
	}
	mk := func(code apiv1.Code, msg string, permanent bool) error {
		ae := apiv1.NewError(code, "linode: "+msg+" ("+e.Error()+")").WithDetail("http_status", strconv.Itoa(e.Status))
		if permanent {
			return cloud.Permanent(ae)
		}
		return ae
	}
	switch {
	case e.Status == http.StatusUnauthorized && has(e.Message, scopeReasons):
		return mk(apiv1.CodePermissionDenied, "the API token lacks a scope this call needs; give the token "+strings.Join(RequiredScopes(), ", "), true)
	case e.Status == http.StatusUnauthorized:
		return mk(apiv1.CodeFailedPrecondition, "the API token was rejected (invalid, expired or revoked); make a new personal access token", true)
	case e.Status == http.StatusForbidden:
		return mk(apiv1.CodePermissionDenied, "the token's user is not allowed to do this (a restricted user needs the grants "+strings.Join(RequiredGrants(), ", ")+")", true)
	case e.Status == http.StatusTooManyRequests:
		return mk(apiv1.CodeResourceExhausted, "rate limited by the API; retrying later", false)
	case e.Status == http.StatusBadRequest && has(e.Message, soldOutReasons):
		return mk(apiv1.CodeResourceExhausted, "the plan is sold out in this region; pick another size or region", true)
	case e.Status == http.StatusBadRequest && has(e.Message, limitReasons):
		return mk(apiv1.CodeResourceExhausted, "an account limit was reached; ask Akamai support to raise it or delete unused resources", true)
	}
	return e.API()
}
