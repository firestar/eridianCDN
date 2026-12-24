# DNS D8: end-to-end flows, fuzzing, load and security review (release 1.3.0)

Branch `r16-d8` from `r16-dns` 60bc7c6. Nothing here touched real DNS,
registrars, clouds or secrets: every process runs on 127.0.0.1, the DNS
provider is `internal/acmedns/dnstest`, the parent zone is a fake one and the
ACME CA is `acmetest`.

## How to run

    go build -trimpath -ldflags "-X eridian/internal/buildinfo.version=1.2.1" -o .fixture/eridian-1.2.1 ./cmd/eridian   # in a 1.2.1 checkout (9ca80b8)
    go run ./tools/flowtestnet -only 19 -old-node .fixture/eridian-1.2.1          # ~14 min
    go test ./internal/nameserver -run '^$' -fuzz '^FuzzHandle$' -fuzztime 10m
    go test ./internal/nameserver -run '^$' -fuzz '^FuzzRecordValue$' -fuzztime 5m
    go test ./internal/dnshost -run '^$' -fuzz '^FuzzZoneFile$' -fuzztime 10m
    go test ./api/v1 -run '^$' -fuzz '^FuzzPunycodeDecode$' -fuzztime 5m

Flow 19 (`tools/flowtestnet/dns_flows.go`, helpers `dns_lab.go`) runs real
`eridian` processes: four edges, two lookups, later a controller-dialed
lookup and a 1.2.1 lookup. Its controller is `tools/flowtestnet/dnsctl`: the
real controller services (`controller.ServicesExtra`) with two lab
substitutions only, the DNS provider API base URL (the mock) and the
controller's outbound DNS resolver (fake parent zone, public addresses
mapped to loopback ports), so delegation and move checks never query real
DNS. Part 19u (upgrade) uses the stock 1.2.1 and new binaries; the
controller reaches the mock as `api.cloudflare.com` through an HTTPS proxy
(`HTTPS_PROXY`, lab CA in `SSL_CERT_FILE`) that refuses every other host.

Results: `flow19.json` / `flow19.log` (run 5, parts 19h..19l) and
`flow19u.json` / `flow19u.log` (upgrade part).

## Scenarios (card D8 deliverable 1)

| # | Scenario | Checks | Result |
|---|---|---|---|
| 1 | Domain on two nameservers, edits in console API and MCP, answers change on both over UDP and TCP | 19.10-19.13 | PASS |
| 2 | Controller down: nameservers keep answering, also after a node restart; changes arrive when it returns | 19.20-19.22 | PASS |
| 3 | One nameserver down: clients resolve, alert raised, then resolved | 19.30-19.32 | PASS (alert after 6m58s = 5 min grace + offline detection + tick; resolved 1 min after return) |
| 4 | Zone + wildcard certificate entirely on a hosted domain, file fetched over HTTPS using only Eridian DNS | 19.40-19.42 | PASS |
| 5 | Move from a mock provider: import, compare, switch, move back | 19.50-19.53 | PASS |
| 6 | Private controller that cannot be dialled; 1.2.1 node in the fleet cannot be chosen and is unaffected | 19.60-19.62 | PASS |
| 7 | Upgrade 1.2.1 -> this build with Cloudflare-managed zones: no DNS record changes | 19.70-19.72 | PASS |
| - | Open resolver, amplification, record injection, secrets | 19.80-19.84 | PASS |
| - | Query flood on a small server (edge + lookup keep working, memory bounded) | 19.90-19.92 | PASS |

Totals: run 5 (19h..19l) 28 checks PASS; upgrade run 3 checks PASS. Run 5
reported one FAIL in 19u (a harness wait on fallback-site edges without a
public address); fixed in the harness and rerun alone: PASS.

Upgrade (19u): a whole 1.2.1 cluster (stock binary, controller, four edges,
two lookups), a Cloudflare provider (the mock through the proxy) managing
two zone routes' records (6 sets) plus a manual A and MX: 10 records, 8
writes. Controller replaced by this build, 150 s of reconcile passes: same
10 records (IDs, values, TTL, proxied, comments), writes 8 -> 8, 6 of 6 in
sync. All six servers replaced: still the same, every server reports the
nameserver feature with it off, no DNS domain, no open alert.

## Fuzzing and load (deliverable 2)

| Target | What | Run | Result |
|---|---|---|---|
| `nameserver.FuzzHandle` (D1) | packet path: any bytes, UDP/TCP; no panic, answers parse, response to the query's ID, RA clear, UDP <= 1232 | 10 min, 39.3 M execs | PASS |
| `nameserver.FuzzRecordValue` (new) | API value -> normalize (idempotent) -> parse -> RR -> pack/unpack; TXT wire bytes equal the text, strings <= 255 | 5 min, 13.9 M execs | PASS |
| `dnshost.FuzzZoneFile` (new) | zone file parser: no panic, bounded errors, normalized sets, export -> parse round trip unchanged, no directive lines in exports | 2 min + 10 min, 8.8 M + 16.1 M execs | first 5 s found F5 (fixed, corpus entry kept); then PASS |
| `apiv1.FuzzPunycodeDecode` (D0) | IDN decoder | 5 min, 9.7 M execs | PASS |

Load (19.9x): sfo-edge-01 restarted with `GOMAXPROCS=2`, flooded for 30 s by
16 UDP senders from 127.0.9.0/24 (no waiting for answers; A, ANY, TXT, MX,
AAAA, random NXDOMAIN and out-of-zone names, EDNS 4096) and 320 TCP clients
from 127.0.8.0/24 (more than MaxTCP 256) pipelining 100 queries each.
42.4 M UDP datagrams sent, 3.27 M reached the server (the rest dropped by
the kernel socket queue), 1.62 M answered (half slip TC, half dropped by the
rate limit), 32 000 TCP answers. The edge's HTTP (866 requests) and the
lookup (805 zone lookups with redirect) saw 0 failures, p99 6 ms / 13 ms.
A client on another /24 resolved 294 of 294 (15 UDP tries lost in the
kernel queue, answered over TCP as resolvers retry). RSS 42 MiB before,
48 MiB peak, 47 MiB 15 s after.

## Security review of the r16-dns diff (deliverable 3)

Scope: `git diff 9ca80b8...r16-dns` (249 files): nameserver engine, zone
delivery route, dnshost (domains, changes, import/export, delegation,
answers, move check, alerts, guard), acmedns record adapters and kind
eridian, dnsrecords, dnsports, cloud firewall, MCP DNS tools, console DNS
pages, permissions, packaging.

Fixed on r16-d8 (with tests):

| # | Severity | Finding | Fix |
|---|---|---|---|
| F1 | Medium | Response rate limiting failed open: once a shard's prefix table was full within one second (spoofed sources from >64k /24s), every new prefix, the victim's included, got unlimited answers; each such packet also walked the 4096-entry map under the lock | `internal/nameserver/ratelimit.go`: an untracked prefix in a full table gets the empty TC reply (slip); the full table is swept at most once a second. Test in `TestRateLimit` |
| F2 | Medium | Amplification: a UDP answer truncated to the 1232-byte cap still carried the records that fitted: a 49-byte query drew 1073 bytes (x21.9) for a large TXT set | `internal/nameserver/server.go` `finish`: truncated UDP answers carry no records (49 bytes, x1.0). `TestTruncationAndTCPRetry`, flow 19.81 |
| F3 | Medium | Capability bypass: an API credential or MCP grant with `cluster.edit` but not `dns.edit` could create a DNS provider of kind eridian listing any hosted domain, then write zone records (with `adopt`, over user records) and DNS-01 challenges into hosted DNS | `internal/acmedns/http.go`: POST/PUT of kind eridian need `dns.edit` too (`TestEridianProviderNeedsDNSEdit`). Residual, closed by the follow-up card (contract 21 revision 3): once a `dns.edit` user had made such a provider, `cluster.edit` alone could still take over a user set by `POST /zones/{id}/dns/adopt` or a zone with `dns.adopt`; both now need `dns.edit` when the zone's provider is kind eridian (`internal/dnsrecords/status.go` `hostedAdopt`, `internal/routing/service.go` `checkHostedAdopt`: a `cluster.edit`-only zone write is refused while `dns.adopt` is on and it changes `dns`, hostname, edge domain, scope or sites). `TestZoneAdoptHostedNeedsDNSEdit`. Stated delegation, not gated: zone records without adopt (only names with no user set) via `cluster.edit`, DNS-01 TXT via `service.edit` |
| F4 | Low-Medium | Taking over an owned name: a user NS delegation at or above a set kept by a zone or certificate (e.g. `edge` over the zone's `sfo-edge-01.edge`) handed that name to other nameservers without touching the owned set; an owner writing below a user delegation wrote glue only | `internal/dnshost/changes.go` `makePlan`: refused both ways (`failed_precondition`, owner details) when the change set touches either. `TestChangeSetRules` |
| F5 | Low | Zone file import (found by the new fuzz target): an owner that, made relative, still ended with the domain (`$ORIGIN eXAmple.Com` without dot, `www.example.com` without dot) was checked for apex rules before the editor's name folding turned it into `@`, so an apex NS entered the import change set (refused later with a confusing error) | `internal/dnshost/zonefile.go`: fold with `NormalizeRecordName` first. `FuzzZoneFile` corpus entry |
| F6 | Low (build) | `internal/dnsports` tests did not compile on Windows (`procNet` is Linux-only) | test moved to `holders_linux_test.go` |
| F7 | Nit | 8 files of the diff not gofmt-clean | formatted |
| F8 | Test flake | `TestEridianDNS01NameserverDown` failed under full-suite load: `hostedtest.Server.Up` returned before the engine listened | `Up` waits for the listener (8x race stress: clean) |

Contract: `docs/dns-contract.md` section 21, revision 2, records F1-F5,
revision 3 the F3 residual (adopt on kind eridian needs `dns.edit`); MCP
topic `zones-routing` and the MCP e2e test say kind eridian needs
`dns.edit`, the topic also for adopt.

Reviewed without findings: no recursion and REFUSED outside served
domains, AXFR/IXFR refused, CHAOS refused, minimal ANY, malformed and
response packets dropped, panics recovered, TCP bounded (256 conns, 10 s
idle, 100 queries), EDNS options not echoed; ALIAS lookups bounded (one
waiter, 5 s retry, cache cap); node content route answers only what the
node's own snapshot names, digest checked before use, file names from
validated IDs; zone content and TXT values never logged (counts only);
provider credentials only as stored-credential references, never in
answers, logs or events (flow 19.84 searched 162 files); MCP marks record
values as untrusted data; console renders values as text (no
`dangerouslySetInnerHTML`, links built from IDs only); export escapes TXT
(`"`, `\`, `\DDD`), re-import is a no-op (19.82); names/values with line
breaks, apex NS, TTL < 30, bad addresses, nested wildcards refused (19.83);
`/proc/net` parsing only reads tables.

Open findings (not fixed here):

| # | Severity | Finding | Advice |
|---|---|---|---|
| O1 | Info (release notes) | New capability: `dns.edit` can change any record of every zone of every configured DNS provider (1.2.1 providers only wrote managed A/AAAA and DNS-01 TXT). Operators hold `dns.edit` by default; viewers and default API credentials read only | say so in the 1.3.0 notes |
| O2 | Low | Answers check (`dns.read`), delegation and move checks send DNS queries to addresses the parent zone hands out (glue from the internet) for provider domains: a domain owner could point them at internal IPs on port 53 (queries for the domain's own names only, no data beyond answer values) | optionally skip non-global glue for provider domains |
| O3 | Low | Under a UDP flood ~14x beyond capacity, about 5% of a legitimate client's UDP queries are lost in the kernel socket queue before rate limiting (TCP fallback works) | consider SO_REUSEPORT sockets per worker and a larger SO_RCVBUF |
| O4 | Info | `CAP_NET_BIND_SERVICE` (ambient) lets every listener bind ports < 1024 (listen settings are `cluster.edit`) and is inherited by child processes | accepted by contract 12 |
| O5 | Info | ALIAS answers trust the node's system resolver (an upstream poisoning becomes an authoritative answer for the ALIAS name) | documented in contract 7.4 |
| O6 | Low (pre-existing) | Removal guard covers turning `nameserver.enabled` off, not moving `nameserver.listen` or clearing `public_name` (also stops a server answering) | optional guard extension |
| O7 | Moderate/critical, dev only (pre-existing) | `npm audit`: vitest 3.2 / @vitest/mocker / tinypool advisories; production dependencies: 0 | upgrade vitest (5.x) in its own card |
| O8 | Nit (pre-existing) | 24 Go files from 1.2.1 are not gofmt-clean with Go 1.26 | format in a separate commit |

## Gates (deliverable 4)

| Gate | Result |
|---|---|
| `go test ./...` (whole tree, after all fixes) | PASS (every package ok) |
| `go test -race` of the new/changed packages (api/v1, nameserver, dnshost, dnsports, dnsrecords, acmedns, mcpdns, control, cloud, certs, mcpfleet, mcpremote, mcpmodules, store, roles, roles/controller, dnsmovefixture) | PASS |
| `go vet ./...` linux and `GOOS=windows go vet ./...` | PASS (after F6) |
| gofmt of the diff | PASS (after F7; 24 older files: O8) |
| govulncheck (`go run golang.org/x/vuln/cmd/govulncheck@latest ./cmd/eridian`) | No vulnerabilities found |
| `npm audit --omit=dev` (web) | 0 vulnerabilities; full audit: dev-only O7 |
| web `npm run typecheck`, `npm test` | PASS (50 files, 536 tests) |
| licence notices (`tools/notices` TestUpToDate, miekg/dns included) | PASS |
| cross builds `./cmd/eridian` linux/amd64, linux/arm64, windows/amd64 (CGO off) | PASS |
| flow 19 (29 checks over two runs) | PASS |

Not covered here: Windows MSI port 53 evidence (card D5 gaps, device
offline), browser walk of the console (card D6 did it; no console change
in D8).

## Go / no-go for 1.3.0

GO for the DNS feature set, with r16-d8 merged into r16-dns, on one
condition: the D5 Windows MSI port 53 evidence (open card) is done before
the MSI ships. The 1.3.0 release notes now state O1 (what `dns.edit`
allows) and the `dns.edit` requirement for kind eridian providers. O2-O8
are Low, Info or pre-existing and need not block. Merging to feature/mcp
and the release itself wait for the owner's approval.
