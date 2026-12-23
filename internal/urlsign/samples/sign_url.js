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
