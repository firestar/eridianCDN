# Signed links

A service with signed links answers only requests that carry a valid signature.
Everything else gets `403`. Use it for downloads or videos that your own
application hands out for a limited time.

Related: [operator guide](operator-guide.md#4h-protecting-a-service-v47) (IP and
country rules, rate limits, upgrade order), [design](edge-features-contract.md)
section 9.

## Turn it on

1. Upgrade the controller, the lookups and the edges first. An edge that is not
   upgraded stops serving the service.
2. Create a signing key: Service editor > Access > Signed links > Create a signing
   key. The console shows the key **once**. Copy it into your application. With the
   API: `POST /api/v1/credentials`, kind `edge.url_signing`, data
   `{"key": "<base64url of 32 to 64 random bytes>"}`.
3. Select the key in the service and publish. Release all servers at once: in a
   staged rollout, servers of later stages serve without signatures until their
   stage.

A whole service is signed or not. To protect one folder, publish it as its own
service with a longer path prefix. The service above it then refuses the folder.

## Make links

- Console: service page > Create link.
- API: `POST /api/v1/services/{id}/signed-links` with `path`, `expires_in_seconds`
  and optionally `query`, `scope` (`path` or `prefix`), `client_ip`, `host`.
- Command line, offline. The key comes from a file or standard input:

  ```sh
  eridian sign-url --service svc_... --key-file key.txt --path "/media/file one.mp4" \
      --expires-in 1h --base-url https://cdn.example.com
  ```

- Your application, with the code below. It needs the service ID, the key and
  nothing else from Eridian.

Check a link without opening it: service page > Check a request, or
`POST /api/v1/services/{id}/edge-check` with the whole URL. The answer names the
reason when it would be refused.

## Code

The three samples are the files in `internal/urlsign/samples`. Tests run them
against the values below, and the flow tests use the Go one for every link. Sign on
your server: a key in a browser or an app is public.

The path is not percent-encoded and starts with the path prefix of the service. The
query is given as it stands in the URL, percent-encoded.

### Python

```python
import base64, hashlib, hmac, time
from urllib.parse import quote


def signed_url(base, service, key_b64, path, ttl, query="", ip="", prefix=False):
    """Signs path (not percent-encoded, with the service's path prefix).

    prefix=True: path is a folder ending in "/"; the parameters then open
    every path below it. ip: an IPv4 address, or an IPv6 /64 such as
    "2001:db8:1:2::/64"; empty for anyone.
    """
    key = base64.urlsafe_b64decode(key_b64 + "=" * (-len(key_b64) % 4))
    exp = str(int(time.time()) + ttl)
    scope, signed_query = ("prefix", "") if prefix else ("path", query)
    msg = "\n".join(["eridian-url-v1", service, exp, scope, path, ip, signed_query])
    sig = base64.urlsafe_b64encode(hmac.new(key, msg.encode(), hashlib.sha256).digest())
    params = [query] if query else []
    params.append("eri_exp=" + exp)
    if prefix:
        params.append("eri_prefix=" + quote(path, safe=""))
    if ip:
        params.append("eri_ip=" + quote(ip, safe=""))
    params.append("eri_sig=" + sig.rstrip(b"=").decode())
    return base + quote(path) + "?" + "&".join(params)
```

### JavaScript (Node.js)

```js
// Node.js. Sign on your server: the key must never reach a browser.
const { createHmac } = require("node:crypto");

// Signs path (not percent-encoded, with the service's path prefix).
// prefix: path is a folder ending in "/"; the parameters then open every
// path below it. ip: an IPv4 address, or an IPv6 /64 such as
// "2001:db8:1:2::/64"; empty for anyone.
function signedUrl(base, service, keyB64, path, ttl, { query = "", ip = "", prefix = false } = {}) {
  const exp = String(Math.floor(Date.now() / 1000) + ttl);
  const [scope, signedQuery] = prefix ? ["prefix", ""] : ["path", query];
  const msg = ["eridian-url-v1", service, exp, scope, path, ip, signedQuery].join("\n");
  const sig = createHmac("sha256", Buffer.from(keyB64, "base64url")).update(msg, "utf8").digest("base64url");
  const params = query ? [query] : [];
  params.push("eri_exp=" + exp);
  if (prefix) params.push("eri_prefix=" + encodeURIComponent(path));
  if (ip) params.push("eri_ip=" + encodeURIComponent(ip));
  params.push("eri_sig=" + sig);
  return base + path.split("/").map(encodeURIComponent).join("/") + "?" + params.join("&");
}

module.exports = { signedUrl };
```

### Go

```go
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
```

### Test values

Key `AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8`, service
`svc_00000000000000000000000000`, expiry (`eri_exp`) `1800000000`:

| Link | `eri_sig` |
| --- | --- |
| path `/media/file one.mp4`, query `v=2` | `YCWemj_Mp4am64D6YT8IQIQDVMQGmu_hRZY11DI4PXU` |
| folder `/media/show/`, address `2001:db8:1:2::/64` | `RXdseLNXmd0h6Guei6kzUQicALOwbweW9PAf8quPtto` |

## Format

The parameters are `eri_exp` (Unix seconds), `eri_sig`, and optionally `eri_prefix`
and `eri_ip`. `eri_sig` is base64url without padding of HMAC-SHA256 over these seven
values, joined with one line feed, none at the end:

```
eridian-url-v1
<service ID>
<eri_exp>
path | prefix
<path, or the folder>
<address, or empty>
<query, or empty for a folder>
```

- The path is the decoded one. The query is the raw one without the `eri_`
  parameters, in the same order.
- For a folder link the query is not signed and may change.
- The host is not part of the signature, because a lookup sends the client to
  another host. The service ID is, so a link never opens another service.
- An address is an IPv4 address, or the /64 of an IPv6 address.

## What a client gets

| Reason in the `403` answer | Meaning |
| --- | --- |
| `signature_missing` | no signature |
| `signature_invalid` | changed, wrong key, another service, or a path outside the signed folder |
| `link_expired` | more than 60 seconds after `eri_exp` |
| `link_too_long` | valid for longer than the service allows (`max_lifetime_seconds`, 7 days by default) |
| `link_wrong_address` | bound to another address |
| `encoded_slash` | the path has a `%2F`; signed services refuse these |
| `dot_segment` | the path has a segment that is, or that some servers read as, `.` or `..`, such as `..;` or `%252e%252e` |

`503` instead of `403` means that the edge has no keys yet. See below.

All valid links to a file share one cached copy, and the origin never sees the
signature. Answers say `Cache-Control: private, max-age=N`, where N ends no later
than the link. Redirects from HTTP to HTTPS, to a folder's `/` and from a lookup to
an edge keep the signature. Redirects of path rules do not: the target needs its own
link.

## Change the key

A key in use cannot be replaced or deleted. That would break every link at once.

1. Add the new key as the second key. Publish.
2. Make the new key the first one and publish; the controller now signs with it.
   Switch your application to it.
3. Wait until the last old link has expired.
4. Remove the old key. Publish. Its links now get `signature_invalid`.

## Good to know

- **Anyone who has a link can use it** until it expires. One link cannot be taken
  back; removing its key ends all links of that key. Keep lifetimes short.
- Edges keep keys in memory only. **An edge that restarts while the controller is
  down answers 503 for signed services until the controller is back.** Edges that
  keep running are not affected, and lookups send clients to those.
- Links over plain HTTP can be read on the way. Use HTTPS, or redirect HTTP.
- Video players do not add a folder signature to segment requests by themselves;
  the page has to.
- A link bound to an address fails when the client's address changes, or when it
  uses IPv4 to the lookup and IPv6 to the edge.
- Links stay in browser history and `Referer`. For signed HTML pages set the header
  `Referrer-Policy: same-origin`.
- The origin itself is not protected. Close it to everyone but the edges.
- Signatures are not written to access logs, events or server logs.
