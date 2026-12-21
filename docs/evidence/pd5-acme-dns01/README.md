# PD5 ACME DNS-01 + edge ports — browser evidence

Fixture: `go run ./tools/acmefixture -dir .fixture/acme2 -listen 127.0.0.82:7591`
(real controller, no node listener; local ACME CA and mock DNS provider APIs
plus a mock nameserver on 127.0.0.1; nothing external).

| File | What it shows |
|---|---|
| `desktop-domains.png` (1280 px) | Domain bindings with the Validation column (shop.example.test: DNS-01 via the `*.example.test` wildcard, Ready); certificates with per-domain challenges and readiness (`nettest` requested from the console over DNS-01 via RFC 2136 + Cloudflare, `wildcard` issued over DNS-01, `www` HTTP-01 Blocked: no online edge); DNS providers with test results |
| `desktop-challenge-editor.png` | Add-certificate challenge editor: select HTTP-01/DNS-01 per domain, searchable provider combobox with the single covering provider suggested, readiness per domain |
| `mobile-challenge-editor.png` (375 px) | Same editor stacked per domain on a phone; wildcard defaults to DNS-01; HTTP-01 domain Blocked with reason |
| `mobile-certificates.png` | Certificate rows with per-domain validation badges on a phone |

Also exercised (not pictured): API-02 option shows covering providers first,
Also exercised (not pictured): the provider combobox lists covering providers
first, others disabled with "not in its zones"; an Azure DNS provider was
added and tested on mobile
`www` certificate shows "Renewal failing: no online edge serves
www.example.test … (port 80 reachable by the CA)" and `nettest` is active v1.
