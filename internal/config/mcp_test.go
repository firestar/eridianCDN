package config

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

func mcpConfig(t *testing.T) *Config {
	t.Helper()
	c := Example([]apiv1.Role{apiv1.RoleController})
	c.DataDir = filepath.Join(t.TempDir(), "data")
	c.Controller.PublicURL = "https://eridian.example.net"
	c.Controller.MCP = &MCP{Enabled: true, AllowedOrigins: []string{"https://agent.example"},
		Clients: []MCPClient{{ID: "desk-agent", Name: "Desk agent", RedirectURIs: []string{"http://127.0.0.1/callback", "https://app.example/cb"}}}}
	return c
}

func TestMCPConfig(t *testing.T) {
	c := mcpConfig(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	back, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	m := back.Controller.MCP
	if !back.Controller.MCPEnabled() || m.AccessTTL() != time.Hour || m.RefreshTTL() != 30*24*time.Hour || !m.DynamicRegistrationEnabled() {
		t.Fatalf("defaults: %+v", m)
	}
	// Off unless enabled; a disabled section needs no public_url.
	c = mcpConfig(t)
	c.Controller.MCP.Enabled, c.Controller.PublicURL = false, ""
	if err := c.Validate(); err != nil || c.Controller.MCPEnabled() {
		t.Fatal(err)
	}
	// Loopback http public_url is accepted (local testing).
	c = mcpConfig(t)
	c.Controller.PublicURL = "http://127.0.0.1:7400"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMCPConfigProblems(t *testing.T) {
	for name, tc := range map[string]struct {
		mut   func(c *Config)
		field string
	}{
		"no public url":   {func(c *Config) { c.Controller.PublicURL = "" }, "controller.mcp.enabled"},
		"http public url": {func(c *Config) { c.Controller.PublicURL = "http://eridian.example.net" }, "controller.mcp.enabled"},
		"path public url": {func(c *Config) { c.Controller.PublicURL = "https://eridian.example.net/console" }, "controller.mcp.enabled"},
		"origin path":     {func(c *Config) { c.Controller.MCP.AllowedOrigins = []string{"https://a.example/x"} }, "controller.mcp.allowed_origins[0]"},
		"origin http":     {func(c *Config) { c.Controller.MCP.AllowedOrigins = []string{"http://a.example"} }, "controller.mcp.allowed_origins[0]"},
		"access ttl":      {func(c *Config) { c.Controller.MCP.AccessTokenTTL = Duration(time.Minute) }, "controller.mcp.access_token_ttl"},
		"refresh ttl":     {func(c *Config) { c.Controller.MCP.RefreshTokenTTL = Duration(365 * 24 * time.Hour) }, "controller.mcp.refresh_token_ttl"},
		"refresh < access": {func(c *Config) {
			c.Controller.MCP.AccessTokenTTL, c.Controller.MCP.RefreshTokenTTL = Duration(12*time.Hour), Duration(2*time.Hour)
		}, "controller.mcp.refresh_token_ttl"},
		"client id":       {func(c *Config) { c.Controller.MCP.Clients[0].ID = "Bad ID" }, "controller.mcp.clients[0].id"},
		"reserved prefix": {func(c *Config) { c.Controller.MCP.Clients[0].ID = "mcpc_x12" }, "controller.mcp.clients[0].id"},
		"duplicate id": {func(c *Config) {
			c.Controller.MCP.Clients = append(c.Controller.MCP.Clients, c.Controller.MCP.Clients[0])
		}, "controller.mcp.clients[1].id"},
		"client name":   {func(c *Config) { c.Controller.MCP.Clients[0].Name = " " }, "controller.mcp.clients[0].name"},
		"no redirects":  {func(c *Config) { c.Controller.MCP.Clients[0].RedirectURIs = nil }, "controller.mcp.clients[0].redirect_uris"},
		"http redirect": {func(c *Config) { c.Controller.MCP.Clients[0].RedirectURIs[1] = "http://app.example/cb" }, "controller.mcp.clients[0].redirect_uris[1]"},
		"fragment":      {func(c *Config) { c.Controller.MCP.Clients[0].RedirectURIs[1] = "https://app.example/cb#x" }, "controller.mcp.clients[0].redirect_uris[1]"},
		"custom scheme": {func(c *Config) { c.Controller.MCP.Clients[0].RedirectURIs[1] = "myapp://cb" }, "controller.mcp.clients[0].redirect_uris[1]"},
	} {
		t.Run(name, func(t *testing.T) {
			c := mcpConfig(t)
			tc.mut(c)
			if _, ok := problems(t, c.Validate())[tc.field]; !ok {
				t.Fatalf("want problem at %s, got %v", tc.field, c.Validate())
			}
		})
	}
}
