package linode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Validate checks that the token works and can write, without creating
// anything billable:
//
//  1. GET /profile: the token is accepted; the answer's X-OAuth-Scopes
//     header lists the token's scopes (documented under "Response
//     headers"; "*" is every scope with read_write). A required scope
//     missing fails the check; no header leaves every scope unverified.
//  2. A restricted user (profile restricted) needs the global grants
//     add_linodes and add_firewalls (GET /profile/grants; 204 = not
//     restricted). Grants that cannot be read are unverified.
//  3. A write that costs nothing: a Cloud Firewall eridian-check-<random>
//     is created and deleted again (firewalls are free). A refusal fails
//     the check with the API's reason.
//
// Creating a Linode cannot be tried without paying for it, so account
// limits, plan availability, payment verification and Akamai Identity and
// Access roles (create_linode) are listed as unverified, never as passed.
func (p *Provider) Validate(ctx context.Context, cred cloud.Credential) (cloud.Access, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.Access{}, err
	}
	c, err := p.client(a)
	if err != nil {
		return cloud.Access{}, err
	}
	var prof struct {
		Username   string `json:"username"`
		Restricted bool   `json:"restricted"`
	}
	h := &scopeHolder{}
	if err := c.Do(withScopes(ctx, h), http.MethodGet, "/profile", nil, nil, &prof); err != nil {
		return cloud.Access{}, classify(err)
	}
	acc := cloud.Access{ProviderAccount: prof.Username}
	h.mu.Lock()
	seen, scopes := h.seen, parseScopes(h.v)
	h.mu.Unlock()
	for _, s := range RequiredScopes() {
		switch {
		case !seen:
			acc.Unverified = append(acc.Unverified, "token scope "+s)
		case !scopeAllows(scopes, s):
			acc.Missing = append(acc.Missing, "token scope "+s)
		}
	}
	if prof.Restricted {
		var g struct {
			Global map[string]any `json:"global"`
		}
		status, err := c.DoStatus(ctx, http.MethodGet, "/profile/grants", nil, nil, &g)
		switch {
		case err != nil:
			for _, gr := range RequiredGrants() {
				acc.Unverified = append(acc.Unverified, "user grant "+gr)
			}
		case status == http.StatusNoContent:
		default:
			for _, gr := range RequiredGrants() {
				if v, _ := g.Global[gr].(bool); !v {
					acc.Missing = append(acc.Missing, "user grant "+gr)
				}
			}
		}
	}
	if len(acc.Missing) == 0 {
		if err := p.writeProbe(ctx, a); err != nil {
			return cloud.Access{}, err
		}
	}
	acc.Unverified = append(acc.Unverified,
		"linode creation (not tried: it is billed; account limits, plan availability, payment verification and Identity and Access roles such as create_linode are checked by Akamai only when a server is created)")
	for _, m := range acc.Missing {
		acc.Help = append(acc.Help, apiv1.CloudAccessHelp{Item: m, URL: "https://cloud.linode.com/profile/tokens",
			Text: "Cloud Manager > profile > API Tokens > Create a Personal Access Token with Linodes Read/Write, Firewalls Read/Write and Images Read Only; a restricted user also needs the global grants " + strings.Join(RequiredGrants(), " and ") + " (Account > Users & Grants)."})
	}
	return acc, nil
}

// writeProbe creates and deletes a firewall without devices (free).
func (p *Provider) writeProbe(ctx context.Context, a *account) error {
	c, err := p.client(a)
	if err != nil {
		return err
	}
	var rnd [5]byte
	_, _ = rand.Read(rnd[:])
	label := "eridian-check-" + hex.EncodeToString(rnd[:])
	var fw firewall
	// No tags: Linode keeps a tag after the last object carrying it is
	// deleted, so a tagged probe left an eridian-check tag in the account
	// on every check (card B8, real account).
	body := map[string]any{"label": label, "rules": map[string]any{"inbound_policy": "DROP", "outbound_policy": "DROP"}}
	if err := c.Do(ctx, http.MethodPost, "/networking/firewalls", nil, body, &fw); err != nil {
		return classify(err)
	}
	if err := c.Do(ctx, http.MethodDelete, "/networking/firewalls/"+itoa(fw.ID), nil, nil, nil); err != nil {
		p.log.Warn("linode: access check firewall not deleted; delete it by hand", "firewall", label, "err", classify(err))
	}
	return nil
}

// parseScopes splits the scopes header (spaces or commas).
func parseScopes(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == ',' })
}

// scopeAllows reports whether scopes grant want ("<area>:read_only" or
// "<area>:read_write"); "*" grants everything, read_write implies
// read_only.
func scopeAllows(scopes []string, want string) bool {
	if slices.Contains(scopes, "*") || slices.Contains(scopes, want) {
		return true
	}
	area, level, _ := strings.Cut(want, ":")
	return level == "read_only" && slices.Contains(scopes, area+":read_write")
}
