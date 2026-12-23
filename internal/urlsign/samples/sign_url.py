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
