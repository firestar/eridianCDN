// Package samples holds the code customers copy to sign URLs in their own
// applications (Go, Python and JavaScript), tested against the vectors of
// docs/edge-features-contract.md section 9.2. It uses nothing of Eridian.
package samples

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// SignedURL signs path (not percent-encoded, with the service's path
// prefix) until expires. prefix: path is a folder ending in "/"; the
// parameters then open every path below it. ip: an IPv4 address, or an IPv6
// /64 such as "2001:db8:1:2::/64"; empty for anyone.
func SignedURL(base, service, keyB64, path string, expires time.Time, query, ip string, prefix bool) (string, error) {
	key, err := base64.RawURLEncoding.DecodeString(keyB64)
	if err != nil {
		return "", err
	}
	exp, scope, signedQuery := strconv.FormatInt(expires.Unix(), 10), "path", query
	if prefix {
		scope, signedQuery = "prefix", ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(strings.Join([]string{"eridian-url-v1", service, exp, scope, path, ip, signedQuery}, "\n")))
	var params []string
	if query != "" {
		params = append(params, query)
	}
	params = append(params, "eri_exp="+exp)
	if prefix {
		params = append(params, "eri_prefix="+url.QueryEscape(path))
	}
	if ip != "" {
		params = append(params, "eri_ip="+url.QueryEscape(ip))
	}
	params = append(params, "eri_sig="+base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
	return base + (&url.URL{Path: path}).EscapedPath() + "?" + strings.Join(params, "&"), nil
}
