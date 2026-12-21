package acmedns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// cloudflare is the Cloudflare API v4 with an API token (Zone:Read,
// DNS:Edit). One TXT record per value.
type cloudflare struct {
	env   *env
	token string
}

type cfEnvelope struct {
	Success bool            `json:"success"`
	Errors  []cfMessage     `json:"errors"`
	Result  json.RawMessage `json:"result"`
}

type cfMessage struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func cfError(b []byte) string {
	var e cfEnvelope
	if json.Unmarshal(b, &e) != nil || len(e.Errors) == 0 {
		return ""
	}
	var parts []string
	for _, m := range e.Errors {
		parts = append(parts, fmt.Sprintf("%s (code %d)", m.Message, m.Code))
	}
	return strings.Join(parts, "; ")
}

func (c *cloudflare) do(ctx context.Context, method, path string, body any, out any) error {
	hdr := http.Header{"Authorization": {"Bearer " + c.token}}
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
		hdr.Set("Content-Type", "application/json")
	}
	var env cfEnvelope
	if _, err := c.env.call(ctx, method, c.env.ep.Cloudflare+path, hdr, b, &env, cfError); err != nil {
		return fmt.Errorf("cloudflare: %w", err)
	}
	if !env.Success {
		return fmt.Errorf("cloudflare: %s", cfError(mustMarshal(env)))
	}
	if out != nil && len(env.Result) > 0 {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

func mustMarshal(v any) []byte { b, _ := json.Marshal(v); return b }

func (c *cloudflare) ZoneID(ctx context.Context, zone string) (string, error) {
	var zs []struct{ ID, Name string }
	if err := c.do(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(zone), nil, &zs); err != nil {
		return "", err
	}
	for _, z := range zs {
		if strings.EqualFold(z.Name, zone) {
			return z.ID, nil
		}
	}
	return "", fmt.Errorf("cloudflare: zone %s is not in this account (or the token cannot read it)", zone)
}

type cfRecord struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl,omitempty"`
}

func (c *cloudflare) list(ctx context.Context, z zoneRef, name string) ([]cfRecord, error) {
	var rs []cfRecord
	q := url.Values{"type": {"TXT"}, "name": {strings.TrimSuffix(name, ".")}, "per_page": {"100"}}
	err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(z.ID)+"/dns_records?"+q.Encode(), nil, &rs)
	return rs, err
}

func (c *cloudflare) Add(ctx context.Context, z zoneRef, name string, values []string, ttl int) error {
	have, err := c.list(ctx, z, name)
	if err != nil {
		return err
	}
	for _, v := range values {
		exists := false
		for _, r := range have {
			exists = exists || unquoteTXT(r.Content) == v
		}
		if exists {
			continue
		}
		rec := cfRecord{Type: "TXT", Name: strings.TrimSuffix(name, "."), Content: v, TTL: ttl}
		if err := c.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(z.ID)+"/dns_records", rec, nil); err != nil {
			return err
		}
	}
	return nil
}

func (c *cloudflare) Remove(ctx context.Context, z zoneRef, name string, values []string) error {
	have, err := c.list(ctx, z, name)
	if err != nil {
		return err
	}
	for _, r := range have {
		v := unquoteTXT(r.Content)
		for _, want := range values {
			if v == want {
				if err := c.do(ctx, http.MethodDelete, "/zones/"+url.PathEscape(z.ID)+"/dns_records/"+url.PathEscape(r.ID), nil, nil); err != nil && statusOf(err) != 404 {
					return err
				}
				break
			}
		}
	}
	return nil
}
