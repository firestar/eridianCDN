package mcpremote

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

func testKeys(t *testing.T) (*keyring, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	k := &keyring{}
	if err := k.load(context.Background(), st, time.Now()); err != nil {
		t.Fatal(err)
	}
	return k, st
}

func TestAccessTokenValidation(t *testing.T) {
	k, st := testKeys(t)
	now := time.Now()
	const iss, res = "https://eridian.example.net", "https://eridian.example.net/mcp"
	good := accessClaims{Issuer: iss, Audience: audience{res}, Subject: apiv1.NewID(apiv1.PrefixUser), ClientID: "c",
		Scope: "cluster.read", ID: apiv1.NewID(apiv1.PrefixMCPGrant), IssuedAt: now.Unix(), Expires: now.Add(time.Hour).Unix()}
	sign := func(c accessClaims) string {
		tok, err := k.sign(c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	if c, err := k.verify(sign(good), iss, res, now); err != nil || c.ID != good.ID {
		t.Fatalf("good token: %v", err)
	}
	cases := map[string]func(c *accessClaims){
		"issuer":      func(c *accessClaims) { c.Issuer = "https://other.example" },
		"audience":    func(c *accessClaims) { c.Audience = audience{"https://eridian.example.net/api"} },
		"expired":     func(c *accessClaims) { c.Expires = now.Add(-time.Second).Unix() },
		"no expiry":   func(c *accessClaims) { c.Expires = 0 },
		"future iat":  func(c *accessClaims) { c.IssuedAt = now.Add(time.Hour).Unix() },
		"bad jti":     func(c *accessClaims) { c.ID = "apic_x" },
		"bad subject": func(c *accessClaims) { c.Subject = "" },
	}
	for name, mut := range cases {
		c := good
		mut(&c)
		if _, err := k.verify(sign(c), iss, res, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Audience lists are accepted when they name the resource.
	multi := good
	multi.Audience = audience{"https://x.example", res}
	if _, err := k.verify(sign(multi), iss, res, now); err != nil {
		t.Errorf("audience list: %v", err)
	}
	// alg none / HS256 and foreign keys are refused.
	tok := sign(good)
	parts := strings.Split(tok, ".")
	for _, h := range []string{`{"alg":"none","typ":"at+jwt","kid":"x"}`, `{"alg":"HS256","typ":"at+jwt"}`, `{"alg":"ES256","typ":"JWT","kid":"` + k.kid + `"}`} {
		forged := b64.EncodeToString([]byte(h)) + "." + parts[1] + "." + parts[2]
		if _, err := k.verify(forged, iss, res, now); err == nil {
			t.Errorf("header %s accepted", h)
		}
	}
	other, _ := testKeys(t)
	if _, err := k.verify(func() string { t, _ := other.sign(good); return t }(), iss, res, now); err == nil {
		t.Error("token of another key accepted")
	}
	// The key persists: a reload verifies earlier tokens.
	k2 := &keyring{}
	if err := k2.load(context.Background(), st, now); err != nil || k2.kid != k.kid {
		t.Fatalf("reload: %v", err)
	}
	if _, err := k2.verify(tok, iss, res, now); err != nil {
		t.Fatalf("reloaded key: %v", err)
	}
	var jw struct {
		Keys []map[string]string `json:"keys"`
	}
	b, _ := json.Marshal(k.jwks())
	if json.Unmarshal(b, &jw) != nil || len(jw.Keys) != 1 || jw.Keys[0]["d"] != "" || jw.Keys[0]["kid"] != k.kid {
		t.Fatalf("jwks: %s", b)
	}
}

func TestRedirectMatching(t *testing.T) {
	c := &client{RedirectURIs: []string{"http://127.0.0.1/cb", "https://app.example/cb", "http://localhost:8080/cb"}}
	for raw, want := range map[string]bool{
		"http://127.0.0.1/cb":         true,
		"http://127.0.0.1:49152/cb":   true, // RFC 8252: any port for loopback IP literals
		"http://127.0.0.1:49152/cb2":  false,
		"https://app.example/cb":      true,
		"https://app.example:444/cb":  false,
		"http://localhost:8080/cb":    true,
		"http://localhost:9090/cb":    false, // host names match exactly
		"http://[::1]:1/cb":           false,
		"https://app.example/cb?x=1":  false,
		"https://evil.example/cb":     false,
		"http://127.0.0.1.evil.io/cb": false,
	} {
		if got := c.redirectAllowed(raw); got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}

func TestPKCEAndResource(t *testing.T) {
	// Cross-checked with Python's hashlib/base64 (urlsafe, no padding).
	if got := pkceS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWbtjD8U"); got != "ni2_-JzzFzKOboZLZUvmxkRbjCz5_GgxgTXOeMplhwM" {
		t.Fatalf("S256: %s", got)
	}
	if validVerifier("short") || validVerifier(strings.Repeat("a", 129)) || validVerifier(strings.Repeat("a", 42)+"!") || !validVerifier(strings.Repeat("a", 43)) {
		t.Fatal("verifier bounds")
	}
	for got, want := range map[string]bool{"https://M.example/mcp": true, "HTTPS://m.example/mcp/": true, "https://m.example/MCP": false, "https://m.example": false} {
		if sameResource(got, "https://m.example/mcp") != want {
			t.Errorf("sameResource(%s)", got)
		}
	}
}
