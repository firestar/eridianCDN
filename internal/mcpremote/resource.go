package mcpremote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// tokenInfo is a verified access token and its live grant.
type tokenInfo struct {
	grantID, userID, clientID string
	scopes                    []string // token scopes ∩ grant scopes
	effective                 []string // ∩ the user's permissions now
	user                      apiv1.User
	expires                   time.Time
}

type tokenKey struct{}

// mcpHandler is the MCP endpoint: bearer verification (with RFC 9728
// challenges), an insufficient_scope challenge for tool calls the token's
// scopes cannot cover, then the SDK's Streamable HTTP handler with one
// session per client bound to the grant.
func (s *Service) mcpHandler() http.Handler {
	sdk := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		ti, _ := r.Context().Value(tokenKey{}).(*tokenInfo)
		if ti == nil {
			return nil
		}
		return s.newSession(r, ti)
	}, &mcp.StreamableHTTPOptions{
		Logger: s.log.With("component", "mcp.http"), SessionTimeout: sessionIdle, MaxRequestBodyBytes: maxMCPBody,
	})
	// RequireBearerToken puts the verified token into the SDK's context so
	// the SDK refuses a session ID presented with another grant's token
	// (session hijacking). Verification already happened in serveMCP.
	bind := sdkauth.RequireBearerToken(func(ctx context.Context, _ string, _ *http.Request) (*sdkauth.TokenInfo, error) {
		ti, _ := ctx.Value(tokenKey{}).(*tokenInfo)
		if ti == nil {
			return nil, sdkauth.ErrInvalidToken
		}
		return &sdkauth.TokenInfo{Scopes: ti.scopes, Expiration: ti.expires, UserID: ti.grantID,
			Extra: map[string]any{"user_id": ti.userID, "client_id": ti.clientID}}, nil
	}, &sdkauth.RequireBearerTokenOptions{ResourceMetadataURL: s.prmURL()})(sdk)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.serveMCP(w, r, bind) })
}

func (s *Service) serveMCP(w http.ResponseWriter, r *http.Request, next http.Handler) {
	w.Header().Set("Cache-Control", "no-store")
	if q := r.URL.Query(); q.Has("access_token") {
		s.challenge(w, http.StatusBadRequest, "invalid_request", "access tokens must not be sent in the query string", nil)
		return
	}
	tok, ok := bearer(r.Header.Get("Authorization"))
	if !ok {
		s.challenge(w, http.StatusUnauthorized, "", "authorization required", auth.DefaultGrants())
		return
	}
	ti, err := s.verify(r.Context(), tok, r)
	if err != nil {
		if apiv1.CodeOf(err) == apiv1.CodeUnavailable {
			httpapi503(w)
			return
		}
		s.log.Debug("MCP access token refused", "err", err, "client_ip", clientIP(r))
		s.challenge(w, http.StatusUnauthorized, "invalid_token", "the access token is invalid, expired or revoked", nil)
		return
	}
	if r.Method == http.MethodPost {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBody+1))
		if err != nil {
			http.Error(w, "request body unreadable", http.StatusBadRequest)
			return
		}
		if len(body) > maxMCPBody {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if need := s.stepUp(body, ti); need != nil {
			s.challenge(w, http.StatusForbidden, "insufficient_scope",
				"this tool needs more permissions than this authorization grants", need)
			return
		}
	}
	ctx := context.WithValue(r.Context(), tokenKey{}, ti)
	if r.Method == http.MethodGet {
		// The standalone event stream lasts the whole session: end it when
		// shutdown begins (BeginShutdown) or MCP is turned off (card ST2).
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		select {
		case <-s.stopping:
			httpapi503(w)
			return
		default:
		}
		off := s.offChan()
		go func() {
			select {
			case <-s.stopping:
				cancel()
			case <-off:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	next.ServeHTTP(w, r.WithContext(ctx))
}

func httpapi503(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, "controller is starting", http.StatusServiceUnavailable)
}

// challenge writes an RFC 6750 error with the RFC 9728 resource metadata
// URL and, when known, the scopes that would satisfy the request.
func (s *Service) challenge(w http.ResponseWriter, status int, code, desc string, scopes []string) {
	params := []string{fmt.Sprintf("resource_metadata=%q", s.prmURL())}
	if code != "" {
		params = append([]string{fmt.Sprintf("error=%q", code), fmt.Sprintf("error_description=%q", desc)}, params...)
	}
	if len(scopes) > 0 {
		params = append(params, fmt.Sprintf("scope=%q", strings.Join(scopes, " ")))
	}
	w.Header().Set("WWW-Authenticate", "Bearer "+strings.Join(params, ", "))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "error": map[string]any{"code": -32001, "message": desc}})
	_, _ = w.Write(b)
}

func bearer(h string) (string, bool) {
	scheme, tok, ok := strings.Cut(strings.TrimSpace(h), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok = strings.TrimSpace(tok)
	return tok, tok != ""
}

// verify validates an access token for this resource and its grant now.
// API credentials (erdk1_...) and tokens of other issuers or audiences
// fail here: the MCP endpoint accepts only its own tokens.
func (s *Service) verify(ctx context.Context, tok string, r *http.Request) (*tokenInfo, error) {
	st, err := s.ready(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	c, err := s.keys.verify(tok, s.issuer(), s.resource(), now)
	if err != nil {
		return nil, err
	}
	g, err := s.readGrant(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	if !g.live(now) || g.UserID != c.Subject || g.ClientID != c.ClientID || !sameResource(g.Resource, s.resource()) {
		return nil, errToken
	}
	scopes := intersect(strings.Fields(c.Scope), g.Scopes)
	p, err := s.opts.Auth.DelegatedPrincipal(ctx, g.UserID, g.ID, scopes)
	if err != nil {
		return nil, err
	}
	if now.Sub(store.FromNanos(g.Used)) >= lastUsedEvery || g.LastIP != truncate(clientIP(r), 64) {
		if err := st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE mcp_oauth_grants SET last_used_at = ?, last_used_ip = ? WHERE id = ? AND revoked_at = 0`,
				store.Nanos(now), truncate(clientIP(r), 64), g.ID)
			return err
		}); err != nil {
			s.log.Warn("could not record MCP grant use", "grant_id", g.ID, "err", err)
		}
	}
	return &tokenInfo{grantID: g.ID, userID: g.UserID, clientID: g.ClientID, scopes: scopes,
		effective: p.Session.Permissions, user: p.User, expires: time.Unix(c.Expires, 0)}, nil
}

// stepUp returns the scopes to challenge for when body is a tools/call of
// a tool whose permissions the user holds but the token's scopes lack
// (OAuth step-up). Otherwise nil: tools the user cannot use at all are
// refused by the tool layer with a structured error.
func (s *Service) stepUp(body []byte, ti *tokenInfo) []string {
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &msg) != nil || msg.Method != "tools/call" {
		return nil
	}
	perms, ok := s.reg.ToolPermissions(msg.Params.Name)
	if !ok {
		return nil
	}
	var missing []string
	for _, p := range perms {
		if !slices.Contains(ti.scopes, p) {
			if !auth.Allowed(ti.user, auth.Permission(p)) {
				return nil // the account itself lacks it: no new token helps
			}
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return append(slices.Clone(ti.scopes), missing...)
}
