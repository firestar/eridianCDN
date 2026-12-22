package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
)

// AuditContext identifies one tool call. It travels to the controller as
// X-Request-Id and in the User-Agent, is logged (to stderr) with the
// outcome, and comes back in every result's _meta under MetaAudit, so an
// operator can match an MCP call to the controller's audit events (whose
// actor is the credential's owner and, for denials, via_id the credential).
type AuditContext struct {
	RequestID    string `json:"request_id"`
	Tool         string `json:"tool"`
	Transport    string `json:"transport"`
	CredentialID string `json:"credential_id,omitempty"`
	ActorUserID  string `json:"actor_user_id,omitempty"`
}

// MetaAudit is the _meta key holding the AuditContext of a tool result.
const MetaAudit = "eridian/audit"

type auditKey struct{}

// WithAudit stores ac in ctx for Controller implementations.
func WithAudit(ctx context.Context, ac AuditContext) context.Context {
	return context.WithValue(ctx, auditKey{}, ac)
}

// AuditFrom returns the AuditContext of the current tool call.
func AuditFrom(ctx context.Context) (AuditContext, bool) {
	ac, ok := ctx.Value(auditKey{}).(AuditContext)
	return ac, ok
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "mcp_" + hex.EncodeToString(b[:])
}

// ErrorInfo is the structured form of a failed tool call. Code is the
// controller's stable error code (api/v1 errors.go); clients branch on it,
// never on Message. Hint says what the user or agent should do next.
type ErrorInfo struct {
	Code      apiv1.Code        `json:"code"`
	Message   string            `json:"message"`
	Field     string            `json:"field,omitempty"`
	Details   map[string]string `json:"details,omitempty"`
	Retryable bool              `json:"retryable"`
	Hint      string            `json:"hint,omitempty"`
}

// ErrorResult is the JSON text of a failed tool call (isError: true).
type ErrorResult struct {
	Error ErrorInfo    `json:"error"`
	Audit AuditContext `json:"audit"`
}

// toErrorInfo converts any error, keeping only *apiv1.Error messages:
// other errors (Go internals, wrapped causes) become a generic message so
// nothing unexpected — paths, headers, secrets — leaks.
func toErrorInfo(err error) ErrorInfo {
	env := apiv1.Envelope(err)
	e := env.Error
	info := ErrorInfo{Code: e.Code, Message: e.Message, Field: e.Field, Retryable: e.Code.Retryable()}
	for k, v := range e.Details {
		if k == "retryable" {
			info.Retryable = v == "true"
			continue
		}
		if info.Details == nil {
			info.Details = map[string]string{}
		}
		info.Details[k] = v
	}
	info.Hint = hintFor(info)
	return info
}

func hintFor(e ErrorInfo) string {
	switch e.Code {
	case apiv1.CodeUnauthenticated:
		return "The API credential is missing, invalid, expired or revoked. Do not retry: ask the user to create or rotate a credential in the console (Accounts > API credentials) and restart the MCP server."
	case apiv1.CodePermissionDenied:
		if p := e.Details["permission"]; p != "" {
			return "This needs " + p + ". Ask the user for a credential granted " + p + " (and an owner role that holds it); call eridian_discover to see what this credential can do."
		}
		return "The credential or its owner is not allowed to do this. Call eridian_identity to see the effective permissions."
	case apiv1.CodeNotFound:
		return "Nothing with that ID is visible to this credential: check the ID, or the owner's customer scope."
	case apiv1.CodeAlreadyExists:
		return "Something with that name, path or ID already exists. Do not repeat the call unchanged: read the existing one (message and details name it) and change that, or choose another name or path."
	case apiv1.CodeInvalidArgument:
		return "Fix the argument named in field and call again."
	case apiv1.CodeRevisionMismatch, apiv1.CodeConflict:
		return "The resource changed since it was read. Read it again, then retry with the current revision."
	case apiv1.CodeFailedPrecondition:
		return "The current state does not allow this; read the message, change the state first, then retry."
	case apiv1.CodeUnavailable, apiv1.CodeDeadlineExceeded:
		if e.Retryable {
			return "The controller is unreachable or busy. Retry later; call eridian_status to check connectivity."
		}
		return "Call eridian_status to check the controller URL and TLS settings."
	case apiv1.CodeResourceExhausted:
		return "Too many requests or too much data. Wait, or narrow the request (smaller limit, more filters)."
	}
	return ""
}

// tokenPattern finds API credential secrets in text.
var tokenPattern = regexp.MustCompile(regexp.QuoteMeta(apiv1.APICredentialTokenPrefix) + `[A-Za-z0-9_-]{8,}`)

// containsSecret reports whether b holds the configured secret or anything
// shaped like an API credential.
func containsSecret(b []byte, s Secret) bool { return s.containsBytes(b) || tokenPattern.Match(b) }

// errSecretInOutput replaces a result that would have carried a secret.
var errSecretInOutput = apiv1.NewError(apiv1.CodeInternal,
	"the result was withheld because it contained an API credential secret")

// errSecretInputInOutput replaces a result or error that would have
// echoed secret input (ToolSpec.SecretInputs).
var errSecretInputInOutput = apiv1.NewError(apiv1.CodeInternal,
	"the result was withheld because it would have repeated secret input")

// minSecretLen bounds the input values screened out of results: values of
// secret-named keys from 4 characters, any other string in secret input
// from 16 (shorter ones, such as a region, are not secret on their own).
const (
	minSecretNamedLen = 4
	minSecretLen      = 16
)

// secretValues collects the string values inside the SecretInputs
// properties of decoded arguments, raw and JSON-escaped, for screening.
func secretValues(args any, names []string) [][]byte {
	m, ok := args.(map[string]any)
	if !ok || len(names) == 0 {
		return nil
	}
	var out [][]byte
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				walk(k, x)
			}
		case []any:
			for _, x := range t {
				walk(key, x)
			}
		case string:
			if len(t) >= minSecretLen || (len(t) >= minSecretNamedLen && secretName(key)) {
				out = append(out, []byte(t))
				if q, _ := json.Marshal(t); len(q) > 2 && string(q[1:len(q)-1]) != t {
					out = append(out, q[1:len(q)-1])
				}
			}
		}
	}
	for _, n := range names {
		if v, ok := m[n]; ok {
			walk(n, v)
		}
	}
	return out
}

// holdsAny reports whether b contains any of vals.
func holdsAny(b []byte, vals [][]byte) bool {
	for _, v := range vals {
		if bytes.Contains(b, v) {
			return true
		}
	}
	return false
}

// errorResult renders err as an isError tool result.
func errorResult(err error, ac AuditContext) *mcp.CallToolResult {
	info := toErrorInfo(err)
	b, mErr := json.Marshal(ErrorResult{Error: info, Audit: ac})
	if mErr != nil || tokenPattern.Match(b) {
		b, _ = json.Marshal(ErrorResult{Error: toErrorInfo(errSecretInOutput), Audit: ac})
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
		Meta:    mcp.Meta{MetaAudit: ac},
	}
}

// IsCode reports whether err carries code.
func IsCode(err error, code apiv1.Code) bool {
	var e *apiv1.Error
	return errors.As(err, &e) && e.Code == code
}
