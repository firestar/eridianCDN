# Automatic nameserver names and the port 53 bind fix: end-to-end tests (1.5.0)

Branch `r18-ns-tests` from b3006bd (both features). Nothing here touched real
DNS, registrars, clouds or secrets. Contract: `docs/dns-contract.md` section
22.

## 1. Flow 19a: automatic names

    go run ./tools/flowtestnet -only 19a                                   # ~9 min, 6 of them waiting for the clash alert
    go run ./tools/flowtestnet -only 19 -old-node <eridian-1.2.1>          # the whole flow, ~23 min

`tools/flowtestnet/dns_auto.go`. Real processes on 127.0.0.1: the controller
is `dnsctl` (the real controller services; the DNS provider API is the mock
`internal/acmedns/dnstest`, the parent zone is a fake one), the nameservers
are four `eridian run` processes of this build, asked on their own sockets
over UDP and TCP. Public addresses are loopback addresses (127.0.1.41-45), so
the values of the records are checked, not that they can be reached on port
53.

| Check | What | Result |
|---|---|---|
| 19.a1 | Hosted domain chosen (no confirmation needed): two servers without a typed name get `ns1`, `ns2`, in the list and in the snapshot on their disks; a server typed in another domain untouched | PASS |
| 19.a2 | Both servers answer `ns1`/`ns2` A; apex NS of the domain and of a second hosted domain list the automatic names | PASS |
| 19.a3 | Records have owner `system`, an edit of `ns1` is 422; delegation check with these names is `ok` | PASS |
| 19.a4 | Server 2 killed: keeps number 2 while stale (one minute without contact; offline takes five and is only unit-tested); decommission needs the confirmation; a new server gets number 2 and `ns2` its address; `ns1` asked 1194 times meanwhile, none wrong or lost | PASS |
| 19.a5 | Typed name wins (NS set follows, `ns1` NXDOMAIN, number kept), clearing it returns to `ns1` | PASS |
| 19.a6 | Typed `ns7.<domain>` gives number 7, kept after clearing | PASS |
| 19.a7 | Deleting the chosen domain is 422 `nameserver_domain` (at the provider: in 19.a10) | PASS |
| 19.a8 | API credential with `cluster.edit` only: 403 `permission=dns.edit`, with and without the confirmation, no server named; it can still change another key | PASS |
| 19.a9 | Another domain: 422 `nameserver_renamed` with the exact list of servers, nothing changed; applied with `confirm_nameserver=true`; hosted domains list the new names | PASS |
| 19.a10 | Provider domain: record created, updated after an address change; a foreign A record is a clash and unchanged; a matching record adopted (same record ID and TTL) | PASS |
| 19.a11 | Alert `dns_nameserver_clash` after 5m58s, foreign record still unchanged, take-over replaces it, alert resolved | PASS |
| 19.a12 | Setting cleared: refused first (lists the domains left without nameservers), then created and taken-over records are gone at the mock, the adopted one is there, names gone, domains deletable | PASS |

Whole flow 19, one run (`flow19.json`), old node = the released 1.2.1 binary:

    43 passed, 0 failed, 0 skipped, 1358 s

That is the 31 checks of the older parts (19h, 19o, 19d, 19c, 19m, 19p, 19s,
19l, 19u) and the 12 above.

## 2. Default `:53` beside systemd-resolved, packaged unit under real systemd

    CGO_ENABLED=0 go build -o nsdrill ./tools/nsdrill      # GOARCH=arm64 for the arm64 guests
    VERSION=1.5.0-rc.1 COMMIT=b3006bd SOURCE_DATE_EPOCH=1798426800 sh scripts/package-linux.sh <v2>
    SUITES="lifecycle upgrade" V1_VERSION=1.4.3 V2_VERSION=1.5.0-rc.1 ERIDIAN_NS_DRILL=nsdrill \
      sh scripts/test-packages/systemd/run.sh <v1> <v2> all amd64     # then arm64

v1 are the released 1.4.3 packages (`dist/rc/1.4.3`, commit e9728a2; SHA-256
compared with the release manifest), not a rebuild. v2 is a
build of b3006bd; the commits after it change tests, docs and one comment.

Each host has systemd as PID 1 and the **real systemd-resolved** with its stub
listeners (`127.0.0.53:53`, `127.0.0.54:53`, UDP and TCP), no stand-in: added
to the amd64 test images, part of the arm64 cloud images. The process is the
packaged unit with controller and server in one process, joined through the
setup API; `nameserver.enabled` is on, `nameserver.listen` is not set.
`tools/nsdrill` asks `198.51.100.10:53` (a veth address of the host) for a
record of a hosted domain and wants the authoritative value over UDP and TCP.
Port 53 is privileged as on real hosts (`ip_unprivileged_port_start=1024`).

| Suite | Step | amd64 Debian 13 | amd64 Fedora 41 | arm64 Fedora 41 | arm64 Debian 13 |
|---|---|---|---|---|---|
| lifecycle | packaged unit: answers over UDP and TCP | PASS | PASS | PASS | PASS |
| lifecycle | **negative**: drop-in with the unit line of 1.4.3 (no `AF_NETLINK`), same binary: not listening, connection refused | PASS | PASS | PASS | PASS |
| lifecycle | drop-in removed: answers again | PASS | PASS | PASS | PASS |
| upgrade | 1.4.3 with the default listen: not listening (the old defect) | PASS | PASS | PASS | PASS |
| upgrade | package upgrade, no settings change: answers | PASS | PASS | PASS | PASS |
| upgrade | rollback to 1.4.3: silent again; roll forward: answers | PASS | PASS | PASS | PASS |

The other steps of both suites pass as before. amd64 are privileged
containers without a network; arm64 are full guests with their own aarch64
kernel under qemu (Fedora with SELinux enforcing), where the nameserver also
bound the guest's IPv6 address. Logs: `<arch>-<kind>-<suite>.log`. Decisive
lines (amd64 Debian, upgrade):

    server 1.4.3 reports nameserver.listen :53 listening=false last_error="listen udp :53: bind: address already in use (systemd-resolved? ...
    udp 198.51.100.10:53: ... connection refused
    ok: upgrade eridian 1.4.3 -> eridian 1.5.0-rc.1: service restarted on new binary, config, CA and owner kept
    server 1.5.0-rc.1 reports nameserver.listen :53 listening=true last_error=""
    udp 198.51.100.10:53: NOERROR aa=true [www.drill.example. 60 IN A 192.0.2.80]
    tcp 198.51.100.10:53: NOERROR aa=true [www.drill.example. 60 IN A 192.0.2.80]

and the negative (lifecycle):

    unit allows: AF_INET AF_INET6 AF_UNIX
    server 1.5.0-rc.1 reports ... listening=false last_error="listen :53: the wildcard address is taken and Eridian could not list this server's addresses: ... eridian.service must allow AF_NETLINK in RestrictAddressFamilies ..."

Not proven here: a query from another machine (the asking process is on the
same host), a query over IPv6, a reboot (which of the two services starts
first), Windows.

## Product bugs

None found. One garbled code comment repaired (`internal/dnshost/autonames.go`).

## Harness notes

- The first run of 19a failed two checks through wrong expectations of the
  test, not the product: it waited 120 s for "offline" (the controller says
  so after 5 minutes, "stale" after one), and it stored an unchanged settings
  document, which is refused with 422 "the settings already have these
  values". Both fixed; the whole-flow run is the first with the final test.
- The amd64 suites ran twice (before and after the arm64 extension of the
  scripts), 4 of 4 both times; the logs are of the second run.
- Since these runs `scripts/release-candidate.sh` builds `tools/nsdrill` and
  sets `ERIDIAN_NS_DRILL`; `port53:<host>` fails the candidate when the checks
  were skipped. It builds the previous version from the same tree, so its
  upgrade suite does not show the silence of 1.4.3: the logs here, with the
  released packages, do.
