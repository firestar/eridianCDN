package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// MCP enables the remote MCP endpoint (card MCP5, controller.mcp): the MCP
// tools over Streamable HTTP at <public_url>/mcp, authorized with OAuth 2.1
// by the controller itself (issuer = public_url). Off unless Enabled.
type MCP struct {
	// Enabled turns the endpoint and the OAuth authorization server on.
	// Requires controller.public_url (https, or http to a loopback host for
	// local testing) without a path.
	Enabled bool `json:"enabled"`
	// AllowedOrigins are extra browser origins (scheme://host[:port]) that
	// may call the MCP and OAuth token endpoints. Requests carrying any
	// other Origin header are refused (403); public_url's origin is always
	// allowed and requests without Origin (non-browser clients) pass.
	AllowedOrigins []string `json:"allowed_origins,omitempty"`
	// AccessTokenTTL bounds access tokens (default 1h, 5m-24h).
	AccessTokenTTL Duration `json:"access_token_ttl,omitempty"`
	// RefreshTokenTTL is how long an unused authorization stays valid;
	// every refresh extends it (default 720h = 30 days, 1h-2160h).
	RefreshTokenTTL Duration `json:"refresh_token_ttl,omitempty"`
	// DynamicRegistration allows OAuth dynamic client registration (RFC
	// 7591) at /oauth/register (default true). With false only Clients can
	// connect.
	DynamicRegistration *bool `json:"dynamic_registration,omitempty"`
	// Clients are pre-registered public OAuth clients.
	Clients []MCPClient `json:"clients,omitempty"`
}

// MCPClient is a pre-registered public OAuth client (no secret; PKCE).
type MCPClient struct {
	// ID is the client_id the client sends: 3-64 of a-z 0-9 . _ -,
	// starting with a letter or digit.
	ID string `json:"id"`
	// Name is shown on the consent page.
	Name string `json:"name"`
	// RedirectURIs are the exact redirect URIs the client may use: https,
	// or http to a loopback host.
	RedirectURIs []string `json:"redirect_uris"`
}

// MCP token lifetime bounds.
const (
	DefaultMCPAccessTokenTTL  = time.Hour
	MinMCPAccessTokenTTL      = 5 * time.Minute
	MaxMCPAccessTokenTTL      = 24 * time.Hour
	DefaultMCPRefreshTokenTTL = 30 * 24 * time.Hour
	MinMCPRefreshTokenTTL     = time.Hour
	MaxMCPRefreshTokenTTL     = 90 * 24 * time.Hour
)

// AccessTTL returns the access token lifetime.
func (m *MCP) AccessTTL() time.Duration {
	if m.AccessTokenTTL == 0 {
		return DefaultMCPAccessTokenTTL
	}
	return time.Duration(m.AccessTokenTTL)
}

// RefreshTTL returns the refresh token lifetime.
func (m *MCP) RefreshTTL() time.Duration {
	if m.RefreshTokenTTL == 0 {
		return DefaultMCPRefreshTokenTTL
	}
	return time.Duration(m.RefreshTokenTTL)
}

// DynamicRegistrationEnabled reports whether /oauth/register accepts
// registrations.
func (m *MCP) DynamicRegistrationEnabled() bool {
	return m.DynamicRegistration == nil || *m.DynamicRegistration
}

// MCPEnabled reports whether the remote MCP endpoint is on.
func (c *Controller) MCPEnabled() bool { return c != nil && c.MCP != nil && c.MCP.Enabled }

var mcpClientID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,63}$`)

// CheckRedirectURI validates an OAuth redirect URI: absolute https, or
// http to a loopback host (native clients), no user info or fragment.
func CheckRedirectURI(raw string) error {
	if len(raw) > 2000 {
		return fmt.Errorf("must be at most 2000 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return fmt.Errorf("must be an absolute URL, got %q", raw)
	}
	if u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("must not contain user info or a fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return fmt.Errorf("must use https unless it points at a loopback host (127.0.0.1, ::1, localhost)")
		}
	default:
		return fmt.Errorf("must use https (or http to a loopback host)")
	}
	return nil
}

// CheckOrigin validates a browser origin: scheme://host[:port], https or
// http to a loopback host.
func CheckOrigin(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("must be an origin such as https://app.example.com, got %q", raw)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return fmt.Errorf("must use https (or http to a loopback host)")
	}
	return nil
}

// CheckConsoleOrigin validates a console origin (setting console.origins,
// card PD4): scheme://host[:port] with http (a LAN address) or https.
func CheckConsoleOrigin(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("must be a console address such as http://10.0.0.5:7400 or https://console.example.com, got %q", raw)
	}
	return nil
}

// validateMCP checks controller.mcp.
func (c *Config) validateMCP(ve *ValidationError) {
	m := c.Controller.MCP
	if m == nil {
		return
	}
	const p = "controller.mcp"
	if m.Enabled {
		pub := c.Controller.PublicURL
		switch u, err := url.Parse(pub); {
		case pub == "":
			ve.add(p+".enabled", "requires controller.public_url (the OAuth issuer and MCP resource URL)")
		case err != nil:
		case checkURL(pub, true) != nil:
			ve.add(p+".enabled", "requires an https controller.public_url (http only to a loopback host)")
		case u.Path != "" && u.Path != "/", u.RawQuery != "", u.Fragment != "":
			ve.add(p+".enabled", "requires a controller.public_url without a path, query or fragment")
		}
	}
	for i, o := range m.AllowedOrigins {
		if err := CheckOrigin(o); err != nil {
			ve.add(fmt.Sprintf("%s.allowed_origins[%d]", p, i), "%v", err)
		}
	}
	if t := time.Duration(m.AccessTokenTTL); t != 0 && (t < MinMCPAccessTokenTTL || t > MaxMCPAccessTokenTTL) {
		ve.add(p+".access_token_ttl", "must be between %s and %s, got %s", MinMCPAccessTokenTTL, MaxMCPAccessTokenTTL, t)
	}
	if t := time.Duration(m.RefreshTokenTTL); t != 0 && (t < MinMCPRefreshTokenTTL || t > MaxMCPRefreshTokenTTL) {
		ve.add(p+".refresh_token_ttl", "must be between %s and %s, got %s", MinMCPRefreshTokenTTL, MaxMCPRefreshTokenTTL, t)
	}
	if m.RefreshTTL() < m.AccessTTL() {
		ve.add(p+".refresh_token_ttl", "must not be shorter than access_token_ttl")
	}
	seen := map[string]bool{}
	for i, cl := range m.Clients {
		f := fmt.Sprintf("%s.clients[%d]", p, i)
		switch {
		case !mcpClientID.MatchString(cl.ID) || strings.HasPrefix(cl.ID, "mcpc_"):
			ve.add(f+".id", "must be 3-64 of a-z 0-9 . _ - starting with a letter or digit (not mcpc_...)")
		case seen[cl.ID]:
			ve.add(f+".id", "duplicate client id %q", cl.ID)
		}
		seen[cl.ID] = true
		if strings.TrimSpace(cl.Name) == "" || utf8.RuneCountInString(cl.Name) > 100 {
			ve.add(f+".name", "must be 1-100 characters")
		}
		if len(cl.RedirectURIs) == 0 || len(cl.RedirectURIs) > 10 {
			ve.add(f+".redirect_uris", "must list 1-10 redirect URIs")
		}
		for j, r := range cl.RedirectURIs {
			if err := CheckRedirectURI(r); err != nil {
				ve.add(fmt.Sprintf("%s.redirect_uris[%d]", f, j), "%v", err)
			}
		}
	}
}
