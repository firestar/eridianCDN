package acmedns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// cloudflare is the Cloudflare API v4 with an API token (Zone:Read,
// DNS:Edit). One TXT record per value.
type cloudflare struct {
	env   *env
	token string
}

type cfEnvelope struct {
	Success    bool            `json:"success"`
	Errors     []cfMessage     `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo *cfResultInfo   `json:"result_info,omitempty"`
}

// cfResultInfo is the paging of a list answer.
type cfResultInfo struct {
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	TotalPages int `json:"total_pages"`
	Count      int `json:"count"`
	TotalCount int `json:"total_count"`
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
	_, err := c.doEnv(ctx, method, path, body, out)
	return err
}

// doEnv is do that also returns the envelope (paging).
func (c *cloudflare) doEnv(ctx context.Context, method, path string, body any, out any) (cfEnvelope, error) {
	hdr := http.Header{"Authorization": {"Bearer " + c.token}}
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
		hdr.Set("Content-Type", "application/json")
	}
	var env cfEnvelope
	if _, err := c.env.call(ctx, method, c.env.ep.Cloudflare+path, hdr, b, &env, cfError); err != nil {
		return env, fmt.Errorf("cloudflare: %w", err)
	}
	if !env.Success {
		return env, fmt.Errorf("cloudflare: %s", cfError(mustMarshal(env)))
	}
	if out != nil && len(env.Result) > 0 {
		return env, json.Unmarshal(env.Result, out)
	}
	return env, nil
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
	Proxied *bool  `json:"proxied,omitempty"`
	Comment string `json:"comment,omitempty"`
}

func (c *cloudflare) list(ctx context.Context, z zoneRef, name string) ([]cfRecord, error) {
	return c.listType(ctx, z, name, "TXT")
}

func (c *cloudflare) listType(ctx context.Context, z zoneRef, name, typ string) ([]cfRecord, error) {
	var rs []cfRecord
	q := url.Values{"type": {typ}, "name": {strings.TrimSuffix(name, ".")}, "per_page": {"100"}}
	err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(z.ID)+"/dns_records?"+q.Encode(), nil, &rs)
	return rs, err
}

// Records returns the contents of name's typ records.
func (c *cloudflare) Records(ctx context.Context, z zoneRef, name, typ string) ([]string, error) {
	rs, err := c.listType(ctx, z, name, typ)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rs {
		if strings.EqualFold(r.Type, typ) {
			out = append(out, r.Content)
		}
	}
	return out, nil
}

// SetRecords makes name's typ records hold exactly values: one record per
// value, created DNS-only (proxied false) with the comment
// "eridian-managed"; records with other values are deleted.
func (c *cloudflare) SetRecords(ctx context.Context, z zoneRef, name, typ string, values []string, ttl int) error {
	have, err := c.listType(ctx, z, name, typ)
	if err != nil {
		return err
	}
	base := "/zones/" + url.PathEscape(z.ID) + "/dns_records"
	kept := map[string]bool{}
	for _, r := range have {
		if !strings.EqualFold(r.Type, typ) {
			continue
		}
		if slices.Contains(values, r.Content) && !kept[r.Content] {
			kept[r.Content] = true
			continue
		}
		if err := c.do(ctx, http.MethodDelete, base+"/"+url.PathEscape(r.ID), nil, nil); err != nil && statusOf(err) != 404 {
			return err
		}
	}
	proxied := false
	for _, v := range values {
		if kept[v] {
			continue
		}
		rec := cfRecord{Type: typ, Name: strings.TrimSuffix(name, "."), Content: v, TTL: ttl, Proxied: &proxied, Comment: managedComment}
		if err := c.do(ctx, http.MethodPost, base, rec, nil); err != nil {
			return err
		}
		kept[v] = true
	}
	return nil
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
