package acmedns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// azureDNS is Azure DNS over Azure Resource Manager with a service
// principal (client credentials). A TXT record set holds every value.
type azureDNS struct {
	env                    *env
	tokens                 *tokenCache
	key                    string
	tenant, client, secret string
	sub, rg                string
}

const azureAPIVersion = "2018-05-01"

// azError reads an ARM error ({"error":{"code","message"}}) or an
// Entra ID token error ({"error":"...","error_description":"..."}).
func azError(b []byte) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	var arm struct{ Code, Message string }
	if json.Unmarshal(m["error"], &arm) == nil && arm.Code != "" {
		return arm.Code + ": " + arm.Message
	}
	var code, desc string
	_ = json.Unmarshal(m["error"], &code)
	_ = json.Unmarshal(m["error_description"], &desc)
	first, _, _ := strings.Cut(desc, "\r\n")
	return strings.TrimSpace(code + ": " + first)
}

func (a *azureDNS) token(ctx context.Context) (string, error) {
	if t, ok := a.tokens.get(a.key, a.env.now()); ok {
		return t, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {a.client}, "client_secret": {a.secret},
		"scope": {"https://management.azure.com/.default"}}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	u := a.env.ep.AzureLogin + "/" + url.PathEscape(a.tenant) + "/oauth2/v2.0/token"
	if _, err := a.env.call(ctx, http.MethodPost, u, http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, []byte(form.Encode()), &out, azError); err != nil {
		return "", fmt.Errorf("azure sign-in: %w", err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("azure sign-in: no access token")
	}
	a.tokens.put(a.key, out.AccessToken, a.env.now().Add(time.Duration(max(out.ExpiresIn-120, 30))*time.Second))
	return out.AccessToken, nil
}

func (a *azureDNS) zonePath(zone string) string {
	return a.env.ep.AzureARM + "/subscriptions/" + url.PathEscape(a.sub) + "/resourceGroups/" + url.PathEscape(a.rg) +
		"/providers/Microsoft.Network/dnsZones/" + url.PathEscape(zone)
}

func (a *azureDNS) do(ctx context.Context, method, u string, body any, out any) error {
	tok, err := a.token(ctx)
	if err != nil {
		return err
	}
	hdr := http.Header{"Authorization": {"Bearer " + tok}}
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
		hdr.Set("Content-Type", "application/json")
	}
	if _, err := a.env.call(ctx, method, u+"?api-version="+azureAPIVersion, hdr, b, out, azError); err != nil {
		return fmt.Errorf("azure dns: %w", err)
	}
	return nil
}

func (a *azureDNS) ZoneID(ctx context.Context, zone string) (string, error) {
	var out struct{ ID, Name string }
	if err := a.do(ctx, http.MethodGet, a.zonePath(zone), nil, &out); err != nil {
		if statusOf(err) == 404 {
			return "", fmt.Errorf("azure dns: zone %s is not in resource group %s of subscription %s", zone, a.rg, a.sub)
		}
		return "", err
	}
	return out.ID, nil
}

type azTXTSet struct {
	Properties struct {
		TTL        int `json:"TTL"`
		TXTRecords []struct {
			Value []string `json:"value"`
		} `json:"TXTRecords"`
	} `json:"properties"`
}

func (a *azureDNS) setURL(z zoneRef, name string) string {
	return a.zonePath(z.Name) + "/TXT/" + url.PathEscape(relName(name, z.Name))
}

func (a *azureDNS) current(ctx context.Context, z zoneRef, name string) ([]string, int, error) {
	var s azTXTSet
	if err := a.do(ctx, http.MethodGet, a.setURL(z, name), nil, &s); err != nil {
		if statusOf(err) == 404 {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	var vs []string
	for _, r := range s.Properties.TXTRecords {
		vs = append(vs, strings.Join(r.Value, ""))
	}
	return vs, s.Properties.TTL, nil
}

func (a *azureDNS) put(ctx context.Context, z zoneRef, name string, values []string, ttl int) error {
	var s azTXTSet
	s.Properties.TTL = ttl
	for _, v := range values {
		s.Properties.TXTRecords = append(s.Properties.TXTRecords, struct {
			Value []string `json:"value"`
		}{[]string{v}})
	}
	return a.do(ctx, http.MethodPut, a.setURL(z, name), s, nil)
}

func (a *azureDNS) Add(ctx context.Context, z zoneRef, name string, values []string, ttl int) error {
	have, _, err := a.current(ctx, z, name)
	if err != nil {
		return err
	}
	all := union(have, values)
	if len(have) > 0 && len(all) == len(have) {
		return nil
	}
	return a.put(ctx, z, name, all, ttl)
}

func (a *azureDNS) Remove(ctx context.Context, z zoneRef, name string, values []string) error {
	have, ttl, err := a.current(ctx, z, name)
	if err != nil || len(have) == 0 {
		return err
	}
	rest := minus(have, values)
	if len(rest) == len(have) {
		return nil
	}
	if len(rest) == 0 {
		if err := a.do(ctx, http.MethodDelete, a.setURL(z, name), nil, nil); err != nil && statusOf(err) != 404 {
			return err
		}
		return nil
	}
	return a.put(ctx, z, name, rest, ttl)
}

// azAddrSet is an A or AAAA record set.
type azAddrSet struct {
	Properties struct {
		TTL         int               `json:"TTL"`
		ARecords    []azAddr          `json:"ARecords,omitempty"`
		AAAARecords []azAddr          `json:"AAAARecords,omitempty"`
		Metadata    map[string]string `json:"metadata,omitempty"`
	} `json:"properties"`
}

type azAddr struct {
	IPv4 string `json:"ipv4Address,omitempty"`
	IPv6 string `json:"ipv6Address,omitempty"`
}

func (a *azureDNS) typeURL(z zoneRef, name, typ string) string {
	return a.zonePath(z.Name) + "/" + typ + "/" + url.PathEscape(relName(name, z.Name))
}

// Records returns the addresses of name's typ record set.
func (a *azureDNS) Records(ctx context.Context, z zoneRef, name, typ string) ([]string, error) {
	var s azAddrSet
	if err := a.do(ctx, http.MethodGet, a.typeURL(z, name, typ), nil, &s); err != nil {
		if statusOf(err) == 404 {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, r := range s.Properties.ARecords {
		out = append(out, r.IPv4)
	}
	for _, r := range s.Properties.AAAARecords {
		out = append(out, r.IPv6)
	}
	return out, nil
}

// SetRecords PUTs name's typ record set with values (metadata
// eridian=managed), or deletes it when values is empty.
func (a *azureDNS) SetRecords(ctx context.Context, z zoneRef, name, typ string, values []string, ttl int) error {
	if len(values) == 0 {
		if err := a.do(ctx, http.MethodDelete, a.typeURL(z, name, typ), nil, nil); err != nil && statusOf(err) != 404 {
			return err
		}
		return nil
	}
	var s azAddrSet
	s.Properties.TTL = ttl
	s.Properties.Metadata = map[string]string{"eridian": "managed"}
	for _, v := range values {
		if typ == "AAAA" {
			s.Properties.AAAARecords = append(s.Properties.AAAARecords, azAddr{IPv6: v})
		} else {
			s.Properties.ARecords = append(s.Properties.ARecords, azAddr{IPv4: v})
		}
	}
	return a.do(ctx, http.MethodPut, a.typeURL(z, name, typ), s, nil)
}
