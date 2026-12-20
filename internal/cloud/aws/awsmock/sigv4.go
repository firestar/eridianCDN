package awsmock

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// An independent AWS Signature Version 4 implementation (header form) the
// mock re-signs requests with: a request passes only if the adapter's
// signer and this one agree (TestSigV4Vector pins the adapter's signer to
// AWS's published vector).

const amzDate = "20060102T150405Z"

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func uriEncode(s string, path bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && path:
			b.WriteByte(c)
		default:
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	ks := make([]string, 0, len(q))
	for k := range q {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var parts []string
	for _, k := range ks {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k, false)+"="+uriEncode(v, false))
		}
	}
	return strings.Join(parts, "&")
}

// sign sets Authorization on req (which already carries X-Amz-Date and
// the other signed headers) for body.
func sign(req *http.Request, body []byte, accessKey, secret, region, service string, now time.Time) {
	now = now.UTC()
	date := now.Format(amzDate)
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	hdrs := map[string]string{"host": host}
	for name, vs := range req.Header {
		ln := strings.ToLower(name)
		if ln == "content-type" || strings.HasPrefix(ln, "x-amz-") {
			hdrs[ln] = strings.Join(strings.Fields(strings.Join(vs, ",")), " ")
		}
	}
	names := make([]string, 0, len(hdrs))
	for n := range hdrs {
		names = append(names, n)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n + ":" + hdrs[n] + "\n")
	}
	signed := strings.Join(names, ";")
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	if p, err := url.PathUnescape(path); err == nil {
		path = uriEncode(p, true)
	}
	creq := strings.Join([]string{req.Method, path, canonicalQuery(req.URL.Query()), ch.String(), signed, sha256Hex(body)}, "\n")
	scope := now.Format("20060102") + "/" + region + "/" + service + "/aws4_request"
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", date, scope, sha256Hex([]byte(creq))}, "\n")
	kd := hmacSHA256([]byte("AWS4"+secret), now.Format("20060102"))
	kd = hmacSHA256(kd, region)
	kd = hmacSHA256(kd, service)
	kd = hmacSHA256(kd, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kd, sts))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+accessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}
