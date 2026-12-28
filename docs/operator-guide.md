# Eridian installer and operator guide

Self-hosted file replication and CDN. One binary (`eridian`), four roles:
`controller`, `agent`, `lookup`, `edge`. No Docker, Node runtime, external
database or broker. Content traffic never touches the controller.

Related: [backup, upgrade and recovery](backup-upgrade-recovery.md) ·
[Windows installer](windows-installer.md) · [Linux packaging](../packaging/linux/README.md) ·
[architecture](architecture.md) · [MCP](mcp.md) · [signed links](signed-links.md).

## 1. Supported platforms

| Role | Linux amd64/arm64 | Windows x64 |
| --- | --- | --- |
| controller | yes (`.deb`, `.rpm`, systemd) | no |
| agent, lookup, edge | yes | yes (MSI) |

Build targets are `linux/amd64`, `linux/arm64`, `windows/amd64`
(`CGO_ENABLED=0`, `scripts/build.sh`). Linux packages need systemd. The Windows
MSI and service were not executed on Windows in the authoring environment;
`installer/windows/test-msi.ps1` runs on a windows-2022 CI runner.

## 2. Quick start (one host, controller + agent)

```sh
sudo apt install ./eridian_<version>_amd64.deb         # or: sudo dnf install ./eridian-<version>.x86_64.rpm
sudo cat /var/lib/eridian/controller/bootstrap-token   # one-time owner token (root only)
eridian setup-url                                      # e.g. http://host:7400/
```

1. The console listens on `127.0.0.1:7400` by default. From your workstation:
   `ssh -L 7400:127.0.0.1:7400 user@host`, then open `http://127.0.0.1:7400/`.
   To listen elsewhere, change it in **Settings › Listen addresses** (tried on
   the new address, confirmed from it, reverted on timeout; no restart). The
   file's `controller.listen` is only the first-start seed.
2. Create the owner with the bootstrap token (valid 24 h, single use, file
   deleted afterwards; a lost or expired token is rotated within a minute).
   Passwords need 12+ characters.
3. The `/setup` wizard: cluster name → join first server (`single_host` for
   this machine, or an invitation for another) → approve its fingerprint →
   first share → finish.
4. Unattended installs: `ERIDIAN_ROLES`, `ERIDIAN_LISTEN`,
   `ERIDIAN_CONTROLLER_URL` (node on the controller's LAN) or
   `ERIDIAN_CONTROL_LISTEN` + `ERIDIAN_CONTROLLER_CA` (node elsewhere: the
   controller dials it, section 4a), `ERIDIAN_NO_START=1`. Read only when
   `/etc/eridian/eridian.json` does not exist (see the Linux packaging page).

Check: `eridian version`, `eridian config validate`, `systemctl status eridian`,
`eridian node status` (node host; exit 0 = approved and ready).

## 3. Ports

All defaults except the nameserver's are unprivileged. On Linux the service's
only capability is `CAP_NET_BIND_SERVICE` (1.3.0), used by the nameserver for
port 53.

| Port | Role / config key | Protocol | Open to |
| --- | --- | --- | --- |
| 7400 | `controller.listen` | HTTP, console and API | operators only (default loopback) |
| 7404 | `controller.node_listen` | HTTPS, mutual TLS | nodes that dial the controller (`node_dials`); optional on a private controller |
| 7405 | `control_listener.listen` (optional, `controller_dials` nodes) | TLS, mutual, ALPN `eridian-reach/1` | the controller only |
| 7405 | `accept_enrollment.listen` (optional, preinstalled agents) | HTTPS | controller |
| 7401 | `agent.listen` | peer transfers, mutual TLS | other agents in the same share |
| 7402 | `lookup.listen` | HTTP (zone requests, redirects) | clients; not needed on a server that is also an edge (it answers zone names on the edge ports too) |
| 7403 | `edge.listen` | HTTP content | clients |
| user choice | `edge.tls_listen`, `edge.quic_listen` (UDP) | HTTPS, HTTP/3 | clients |
| 53 | node setting `nameserver.listen` (default `:53`, only while `nameserver.enabled`; section 5a) | DNS over UDP and TCP | the internet (resolvers) |

Clients expect 80 and 443. The content listeners keep their high ports:
forward them at the firewall, for example 80→7403 and 443→`tls_listen`, and set
`edge.public_https_port` to `443` so redirects and `Alt-Svc` carry the public port.
Listeners must not overlap (`config validate` reports clashes).
By default nodes dial out to the controller (7404). A controller on a private
network that nothing can dial into reaches nodes itself instead (section 4a);
the controller does not carry content, so size its bandwidth for control
traffic only.

## 4. Identity and trust

- **Cluster CA.** Created by the controller. Its key is the cluster identity;
  nodes pin it. Back it up (section 10).
- **Node identity.** Each node holds its own key under `<data_dir>/node`.
  `eridian identity` prints the fingerprint (use it to pin a preinstalled
  agent for remote enrollment).
- **Enrollment.** Create an invitation in the console, then on the node:
  `sudo -u eridian env ERIDIAN_ENROLL_TOKEN=<token> eridian enroll --name sfo1`
  (also `--token-file`; avoid `--token`, it lands in shell history).
  `--force` discards an existing identity.
- **Enrolled nodes are held.** A new node receives no content or service until an
  operator approves it by checking the fingerprint shown in the console against
  `eridian node status` on the node. Cloud servers wait for approval too, unless
  the request says **Automatic** approval: Eridian then approves them with the
  fingerprint the install reported. An approved node replicates files but serves
  no clients until you **release** it.
- Node connections use mutual TLS; the controller's certificate name is fixed
  and does not depend on DNS.

## 4a. Private controller: the controller dials the node

The controller may sit on a private network: it can dial out, nothing can dial
in. Nothing in Eridian needs the controller to be public or port 7404 to be
open from the internet. Servers it cannot be reached from (cloud, other
sites) run a **control listener** and the controller opens and keeps their
control connection; LAN servers may keep dialing the controller as before.
These servers are never given a controller URL.

1. Install the server with a control listener (no `controller_url`):

   ```sh
   sudo ERIDIAN_ROLES=agent ERIDIAN_CONTROL_LISTEN=:7405 \
     ERIDIAN_CONTROLLER_CA=sha256:<cluster CA pin> apt-get install -y ./eridian_<version>_amd64.deb
   ```

   Windows: `msiexec /i Eridian-Node-<version>-x64.msi /qn ROLES=agent
   CONTROL_LISTEN=:7405 CONTROLLER_CA=sha256:<pin>`. Or by hand in its
   configuration: `"control_listener": { "listen": ":7405", "controller_ca":
   "sha256:<pin>" }`. The service starts and waits for the controller.

   **Servers › Add server › Incoming → Where is the server? Elsewhere** (and
   the setup wizard's first-server step) prints these commands with the
   pin filled in; `eridian_reach_enrollments` returns the pin too. Only a
   controller whose certificate chains to that CA can connect. Open 7405 to
   the controller's outbound address only.
2. Run `eridian identity` on the server, then on the same page enter the
   listener's `host:port` and that key and **Dial and enroll**. The controller
   connects, hands over the invitation and CA, collects the key; the server
   appears pending and held, with reachability *Controller dials the server*.
3. Approve the fingerprint as usual. The controller keeps a spare connection
   open and reconnects with backoff (1–30 s); the agent runs the normal control
   protocol over it, so settings, rollouts, purges, node actions and ACME
   challenges work unchanged.

**Remote enrollment** (SSH/WinRM targets, `controller.remote_enroll`) works
the same way: the install configures the control listener (port 7405 or the
target's `control_listen`), prints the node key over the verified SSH/WinRM
session and starts the service; no invitation goes to the host and nothing
calls back. The controller then dials the listener pinned to that key. Set
the target's `network` to `remote` for servers elsewhere (their address is
recorded as public); `remote` agent targets are enrolled over their control
listener instead of getting an invitation pushed.

Every server's **Reachability** card (server page) shows who opens its control
connection and where that comes from (server, group or default), the last
successful connection in each direction, the controller's last dial error,
and the addresses in use. Addresses the controller only *guessed* from a
connection's source address are flagged: set explicit LAN and public
addresses per port (control, peer, lookup, edge) there. Controller URLs per
server or group (split horizon: an internal URL for one group, another for
others) replace the one pushed node URL. MCP: `eridian_reach`,
`eridian_reach_change`, `eridian_reach_enrollments`,
`eridian_reach_enrollment_change`. A private controller may run without
`controller.node_listen` at all.

**Console addresses.** The console may be opened at several addresses, for
example `http://10.0.0.5:7400` on the LAN and an https public URL through a
proxy. List the extra ones in **Settings › Console addresses**
(`console.origins`); the session cookie mode is chosen per request (https:
Secure `__Host-` cookie, http: plain cookie), so signing in on the LAN keeps
working when `public_url` is https. Notification emails link
`console.link_url` (default: the public URL).

### 4b. Replication and lookups across private networks (PD3)

Servers that dial the controller (or have a LAN address set) count as on the
controller's private network; servers the controller dials, without a LAN
address, count as on the internet. Replication pulls and lookup reads dial the
serving server when they can; when only the serving side can open the
connection (a LAN sender and a cloud receiver, a LAN edge and a cloud lookup)
the serving server dials the puller's peer listener instead and answers over
that connection, mutual TLS both ways. Nothing has to be opened into the LAN:
the cloud server's peer port (7401) must accept the LAN's outbound connections.
The server's Reachability card lists its reversed and impossible links; share
placement warns about members that cannot connect either way (set a public
address on one side). A lookup must run the agent peer listener to read edges
that dial it.

Edge exposure: mark a site (Sites and groups), group or server internal so its
edges only get clients on private networks (RFC 1918, unique local, loopback,
link-local, 100.64/10); lookups never send public clients there, whatever the
route's strategy. MCP: `eridian_site_exposure`, `eridian_reach_change exposure`.

### 4c. Cache sync between edges (v42)

A proxy service can share origin fills between its edges: set the cache
policy's `sync.mode` to `push` (MCP `eridian_delivery_draft_save` with
`cache.sync`). When one edge fetches a cacheable object from the origin, the
service's other edges (one per other site first) pull it from that edge over
the peer listener (7401, mutual TLS, reversed across private networks like
replication) and answer their first visitor with `X-Cache: HIT` and
`X-Cache-Fill: peer` without contacting the origin. Only edges that also run
the agent role with `agent.listen` take part; draft previews warn about the
others. Defaults: objects up to 64 MiB (`sync.max_object_bytes`) with at least
60 s of freshness left (`sync.min_ttl_seconds`); the original expiry is kept.
Answers that set cookies, are private or no-store, vary on headers outside the
key, or were requested with `Authorization` are never synced. Purges apply to
synced copies like to any other. Each edge's telemetry reports
`cache_sync_out`, `cache_sync_in`, `cache_sync_dropped` and `peer_hits`; the
node transfer cap also limits sync downloads.


### 4d. Saving cached files to a share (v43)

A proxy service can also keep its cached objects in a share: set the cache
policy's `share.share_id` (MCP `eridian_delivery_draft_save` with
`cache.share`; `clear` `cache.share` turns it off). Make every delivering edge
a member of that share (`read_write` to write; `receive_only` members only
read) and give it the agent role so the share replicates. When an edge fills
a cacheable object from the origin it writes the body to
`<member folder>/<request path>` (directory requests: the index document or
`index.html`; queries and key headers add `@q-…`/`@h-…` hash tags before the
extension) and a description to `.eridian-cache/<key>.json`. The share copies
both to the other members; their first visitor gets `X-Cache: HIT` with
`X-Cache-Fill: share` and no origin request. Past the object's expiry the edge
revalidates with the origin before serving. Purges delete the share files (the
deletion replicates; late copies from before a purge are ignored and
removed). Limits: objects up to 64 MiB (`share.max_object_bytes`) and 4 GiB
written per edge per service (`share.max_total_bytes`; the edge removes its
least recently used files beyond it). The same filters as cache sync apply.
Anyone able to write into the share folder can change what the service serves,
so grant write access to it like to the origin. Telemetry: `cache_share_written`,
`cache_share_hits`, `cache_share_dropped`, `cache_share_evicted`.

### 4e. Uploading files into a share (v45)

Put a file into a share without logging in to a server: the controller
streams it to one writing member over that member's control link (either
reach mode; nothing connects to the controller for it) and replication
copies it to the others.

```sh
# write (201 new, 200 replaced); Content-Length is required
curl -sS -X PUT -H "Authorization: Bearer $ERIDIAN_TOKEN" \
  --data-binary @index.html \
  "https://ctl.example.com/api/v1/shares/$SHARE/files/site/index.html"
# refuse to overwrite, pin a member, set the mtime, check the hash
curl -sS -X PUT -H "Authorization: Bearer $ERIDIAN_TOKEN" -H 'If-None-Match: *' \
  -H 'X-Eridian-Mtime: 2026-12-01T10:00:00Z' -H "X-Eridian-Sha256: $(sha256sum report.pdf | cut -d' ' -f1)" \
  --data-binary @report.pdf "https://ctl.example.com/api/v1/shares/$SHARE/files/docs/report.pdf?member=$NODE"
# delete (the deletion replicates)
curl -sS -X DELETE -H "Authorization: Bearer $ERIDIAN_TOKEN" \
  "https://ctl.example.com/api/v1/shares/$SHARE/files/site/old.html"
```

- Needs `cluster.edit`. The answer names the member that wrote, the size and
  the SHA-256; the audit log records `share.file_uploaded` /
  `share.file_deleted`.
- The writer is `?member` or the first online `read_write`/`send_only`
  member that is not paused and reports its folder active. Receive-only
  members never write; with no usable member the API answers 422 and says
  why for each member. Upgrade older agents (they do not advertise
  `share_files`).
- Limit: setting `shares.upload_max_bytes` (Settings › Shares; default
  512 MiB, at most 4 GiB). Larger bodies get 413 before any byte is read.
  MCP (`eridian_share_file_upload`) takes up to 8 MiB as base64.
- Paths are share-relative with `/`; no `..`, absolute paths, names Windows
  cannot store or `.eridian*` names; excluded paths are refused. The folder
  must be writable by the service (systemd `ReadWritePaths`).
- The member writes a `.eridian-partial-*` file, verifies size and SHA-256,
  fsyncs and renames it into place, so readers and replication never see a
  half-written file. A client that disconnects mid-upload leaves nothing.

### 4f. Listing and downloading share files (v46)

List every current file of a share, or download one, through the controller.
It asks the members over their control links and keeps no list and no copy.

```sh
# list (path order; pass next_cursor back as after)
curl -sS -H "Authorization: Bearer $ERIDIAN_TOKEN" \
  "https://ctl.example.com/api/v1/shares/$SHARE/file-list?folder=docs&limit=100"
# download the current version
curl -sS -H "Authorization: Bearer $ERIDIAN_TOKEN" -o report.pdf \
  "https://ctl.example.com/api/v1/shares/$SHARE/files/docs/report.pdf"
```

- **Listing** needs `cluster.read`: path, size, modification time and SHA-256,
  at most 1000 per page. A page can be short and still have a `next_cursor`. When
  copies are placed on some members only, the answer is merged over them;
  `partial: true` names the servers that could not be asked (`skipped`).
- **Downloading** needs `share_content.read` too. Owners and operators hold it,
  viewers do not. An API credential or MCP client gets it only when you grant it;
  it is never a default. Every download is in the audit log.
- The current version is the one no other member's version replaces. The content
  is checked against its SHA-256 before the last bytes are sent, so a download
  that ends early is not a complete file.
- The members need Eridian 1.1.13 or later.
- The header `X-Eridian-Members-Not-Asked: N` means N servers could not be asked,
  so one of them may hold a newer version. It is absent when all were asked.
- Limits: 16 downloads at once, 6 per user, and 16 listings at once, 4 per user;
  above that the answer is `resource_exhausted`. After the first 2 minutes a
  download must average 8 KiB/s. A listing that has to combine servers asks at
  most 64 of them and reports `partial: true` if there are more.
- MCP: `eridian_share_file_list` and `eridian_share_file_read` (at most 1 MiB).

### 4g. What edges send: compression, headers, CORS, path rules (v47)

All of these are optional settings of a service (console: service editor, sections
Origin, Edge cache, Delivery and Path rules). Without them nothing changes. Edges
that are not upgraded serve the service without the setting; the preview names them.

- **Compression** (`compression.mode`: `gzip_br`, `gzip`, `off`). Text files from 1 KiB
  to 8 MiB, from a share or the edge cache. The first request gets the plain file, and
  the edge makes the compressed copy in the background with at most a quarter of one
  CPU core. Range requests always get the plain file. Answers that a service with a
  cache policy may not cache (`no-store`, `private`) are not compressed. The origin is
  asked for a compressed answer only when the request passes the cache by: no cache
  policy, a path rule with `bypass`, or an object over the size limit. Do not compress
  at the origin pages that mix secrets with text from the request.
- **Bodies that the origin compressed anyway** are decoded for clients that name other
  codings only. Archives, unknown codings and broken bodies go out unchanged. This is
  always on.
- **Headers** (`headers`): set and remove your own; `origin_security: pass` relays the
  origin's security headers. Objects cached before the upgrade do not have them until
  you purge. HSTS stays in browsers after a rollback: start with one day, and publish
  `max_age_seconds: 0` to undo it.
- **CORS** (`cors`): which websites' scripts may read answers. It is not access control.
  Behind a zone only `*` works, because browsers send `Origin: null` after the lookup's
  redirect.
- **Kept "not found"** (`cache.negative`): 404 and 410, and permanent redirects, in
  memory for the seconds you set. A purge clears them.
- **Path rules** (`rules`): the first match wins. Redirect, cache for another time, never
  cache, or change headers. They are not protection.

Check a request without sending it: service page > Check a request, or
`POST /api/v1/services/{id}/edge-check`. It asks no server, so it does not know rate
limits or whether a file exists.

### 4h. Protecting a service (v47)

Three settings refuse requests: signed links, IP and country rules, and rate limits.
[signed-links.md](signed-links.md) has the first one.

**Upgrade first: controller, lookups, edges. Then turn protection on.** An edge without
the feature does not serve a protected service. It also stops serving the public service
above a protected folder on the same domain, because it could give the folder away. The
preview names both.

- **IP rules** (`access.deny_ips`, `access.allow_ips`): blocked addresses win. An allow
  list alone means only these. Together with countries it lists exceptions,
  so adding countries to a list that stood alone opens the service; the console asks
  you to confirm that.
- **Country rules** (`allow_countries` or `deny_countries`): **save them as a draft
  first.** That makes the servers load the country database (about 130 MB each, usually
  once a month). Publish when the preview shows no error. A server without the database
  answers 503. Country data has errors and VPNs avoid it; it is no legal guarantee.
- **Rate limit** (`rate_limit`): requests per 1, 10 or 60 seconds for one IPv4 address or
  IPv6 /64, then 429 with `Retry-After`. Counted on each server separately. A client that
  reaches three servers can make three times as many requests. This limits load; it is not
  DDoS protection.
- **Not behind a load balancer or proxy.** The address of the connection counts.
  `X-Forwarded-For` is never read.
- Certificates renew behind any rule: ACME challenges are answered before the rules.
- **Release new protection in one stage.** In a staged rollout, servers of later stages
  serve without it until the rollout is complete.
- **One folder:** publish it as its own service with a longer path prefix. The service
  above refuses those paths at once, in any spelling (403 `path_protected`). Use ASCII
  names for protected folders.
- **Taking protection away** by PUT, DELETE, publish or rollback is refused with reason
  `unprotect`. Repeat with `?allow_unprotect=1` if you mean it. The audit log gets
  `service.protection_removed`.
  An `allow_ips` that covers all addresses counts as taken away. A change that only
  lets more in (more addresses or countries, `unknown_country: allow`) is allowed; the
  preview warns and names what it opens.
- **Scripts:** a PUT replaces the whole service. Send `?strict=1`, which refuses unknown
  fields, and check that the answer contains the protection you sent. A controller before
  v47 ignores both.

| Answer | Reason |
| --- | --- |
| 403 | `address_denied`, `country_denied`, `path_protected`, or a reason of [signed links](signed-links.md#what-a-client-gets) |
| 429 | over the limit |
| 503 | the edge has no keys or no country database yet, or does not know the protection |

### 4i. Access logs (v47)

Off by default (`access_log.enabled`; service editor > Logs). Each edge writes one JSON
line per request to `<data_dir>/edge/logs/<service ID>/`. The logs hold personal data.

- `client_ip`: `truncated` (IPv4 /24, IPv6 /48; default), `full` or `none`.
- `retention_days` (7) and `max_total_bytes` per service and server (256 MiB); all logs
  of a server together stop at 2 GiB. A line has about 350 bytes, so a busy service
  keeps hours, not days.
- Never written: query strings, signatures, cookies, the full referer. Requests refused
  as `path_protected` and requests for unknown hosts are not logged.
- Read them on the service page > Access log, or with
  `GET /api/v1/services/{id}/access-log` and `.../content?node_id=&tail=100`. This needs
  `service_log.read`. The controller stores nothing. The logs of an offline server cannot
  be read.
- When a service moves to another customer, the new one sees only lines from then on.
- Logging never delays a request. If a server cannot keep up, or less than 512 MiB of its
  disk is free, lines are dropped and an alert says so.

## 5. DNS and TLS

DNS you own:

| Name (example) | Points to |
| --- | --- |
| `ctl.example.net` (internal name is fine) | controller (`controller_url` host of LAN nodes, port 7404); servers elsewhere never resolve it |
| `sfo1.cdn.example.net` | the SFO edge (an edge's host is `<label>.<edge_domain>`; label = node name if a DNS label) |
| `sfo.cdn.example.net` (zone host name) | the SFO lookup node(s); two or more avoid a single point of failure |

Clients use the **zone host name**. Lookups match a request's `Host` against
zone host names only, never a service's published domains, so a CNAME from
`files.example.net` to the zone host name does not work: the client keeps
`Host: files.example.net` and the lookup answers `404 no zone route for this
host and path`. To serve clients under a public name, make that name the zone
host name (e.g. zone hostname `files.example.net`, its A/AAAA records → the
lookups) and cover it with the service's certificate.

Lookups answer GET/HEAD with a `307` to a healthy edge, `no-store`.

**Let Eridian manage the zone's records (v41).** Set **DNS** on the zone
(console Zones, API `dns` on the zone route, MCP `eridian_zone_save` `dns`)
to a DNS provider whose zones cover the zone host name and edge domain (the
same providers DNS-01 uses). The controller then keeps the A (and AAAA,
unless families is IPv4 only) records of the zone host name (→ the lookups)
and of each edge host of the site and fallback site (→ that edge), using the
public addresses of the servers' reachability records. It changes only
records it created: a name that already has other values shows as a
**conflict** (ops alert) until you turn on **adopt** for the zone or adopt
that one record (`POST /api/v1/zones/{id}/dns/adopt`, MCP
`eridian_zone_dns_change action=adopt`). Records of removed servers, of a
zone whose DNS setting is cleared, or of a deleted zone are deleted again.
Status per record: `GET /api/v1/zones/{id}/dns` (MCP `eridian_zone_dns`);
checks run on every change and every 5 minutes, `…/dns/sync` runs one now.
A DNS provider used by a zone cannot be deleted.

**Global zones (v44).** A zone with scope **global** (no site) answers one
host name, e.g. `cdn.example.com`, for every site: each lookup locates the
client's IP address and redirects it to an edge of the **nearest site** that
has a healthy, eligible edge (next nearest when that site is down), with the
zone's strategy inside the site; the redirect carries `X-Eridian-Site`.
`site_ids` restricts the sites. Give it lookups in several regions (any
site) and point the host name at all of them; with managed DNS the host
name gets every lookup's public address. Clients without a location
(private addresses, unknown addresses, no database yet) are routed from the
lookup's own site. Lookups must run 1.1.11 or later before they join a global
zone.

The controller downloads DB-IP's free **IP to City Lite** database (IP
geolocation by DB-IP, https://db-ip.com, CC BY 4.0; about 130 MB) while a
global zone exists, refreshes it weekly (settings **IP geolocation**:
`geoip.enabled`, `geoip.url_template`, `geoip.refresh_interval`) and hands
it to the lookups of global zones over their control connection; nothing
has to reach the controller and lookups need no internet access. The
controller needs outbound HTTPS to `download.db-ip.com` (or set the URL to
your own mirror); the usual `HTTPS_PROXY` applies. Lookups map the file
read-only, so it uses reclaimable page cache rather than process memory
(fine on 0.5 GiB servers). Status: `GET /api/v1/geoip` (MCP
`eridian_geoip`), refresh now with `POST /api/v1/geoip/refresh`; alerts
`geoip_missing` and `geoip_stale` (older than 60 days). Test where a client
goes with a route test's `client_ip` or `client_location` (MCP
`eridian_zone_test` `client_latitude`/`client_longitude`); the trace lists
the sites by distance and why one was chosen.

Certificates (console Delivery → certificates; contract in architecture.md
"Domains, certificates and listeners"):

- **Managed (ACME).** Turn it on in **Settings › Managed certificates**
  (directory URL, email, accept the terms; MCP `eridian_settings_set` with
  `acme.directory_url`, `acme.email`, `acme.accept_terms`). It applies at once.
  `controller.acme` in the file is only imported once. Start with the Let's
  Encrypt staging directory (as in the example), then switch to
  `https://acme-v02.api.letsencrypt.org/directory`. Failures keep the active
  certificate and back off 1 m doubling to 12 h. Rollback swaps current/previous.
- **HTTP-01** (default). The CA reaches the edge on port **80** for each exact
  host name, so port 80 must forward to `edge.listen`. No wildcards. A zone
  host name works when the servers that answer it have both the lookup and edge
  roles (1.1.13 or later); a server with only the lookup role cannot answer the
  CA, so use DNS-01 there. Readiness says which case applies.
- **Managed (ACME DNS-01).** Add a DNS provider (Accounts → DNS
  providers) and pick DNS-01 per domain: the controller publishes the TXT
  record through the provider's API, nothing has to reach the controller or
  the edges, and wildcards work. Lookups redirect to `<server>.<edge_domain>`,
  so an HTTPS service also needs that name covered, e.g. `*.<edge_domain>`.
- **Edge HTTPS listener.** `edge.tls_listen` in the file, or the per-server
  node setting "Edge HTTPS listener" (`listen.edge_tls`, e.g. `:7443`) for
  servers the controller installed (cloud, elsewhere): the edge starts it
  without a restart once the controller reached the new address. Forward
  443 to it (cloud servers created with "Open HTTP 80 and HTTPS 443" do).
- **Imported.** Upload a PEM chain (leaf first) and key; wildcards allowed. Keys
  are stored sealed (AES-256-GCM, key derived from the CA key).
- **Local files.** `edge.certificates: [{cert_file, key_file}]`, absolute paths,
  re-read every 10 s.
- The console is plain HTTP. Put it behind a TLS reverse proxy or an SSH tunnel and
  set the public URL (**Settings › Listen addresses**) to the `https://` address so the session cookie
  is sent with `Secure` and the `__Host-` prefix.

## 5a. Hosting DNS on your own servers (1.3.0)

Eridian keeps DNS domains in two ways, chosen when the domain is created and
never changed afterwards:

- **Hosted** (backend `eridian`): servers you choose answer as the domain's
  authoritative nameservers. Records live in the controller, every change has
  a history entry and can be undone, and each nameserver keeps the last good
  copy on disk, so it keeps answering while the controller is away.
- **At a DNS provider** (backend `provider`): Cloudflare, Route 53, Azure DNS,
  Google Cloud DNS or RFC 2136 stay authoritative; Eridian reads and writes
  the records through the provider's API (the DNS providers of section 5).

Console **DNS**; API `/api/v1/dns/...` (`dns.read`, `dns.edit`); MCP
`eridian_dns_*` (guide topics `dns-hosting`, `dns-editor`,
`troubleshoot-dns`).

**What hosted DNS does not do (1.3.0).** Read this before moving a domain:

- No DNSSEC signing. A domain with DS records at the registrar must have them
  removed before it is delegated to Eridian, or validating resolvers fail for
  the whole domain. Keep signed domains at a provider that signs.
- No secondaries and no zone transfers: AXFR/IXFR are refused, NOTIFY is not
  sent. Eridian's own servers are the only nameservers of a hosted domain.
- No location-aware answers: every server gives the same answer. Nearest-site
  routing is done by the lookups (global zones), not by DNS.
- No DDoS protection beyond a per-client rate limit (200 answers a second per
  /24 or /56, then truncated answers and drops). Never recursive.
- At least two nameservers with fixed public IP addresses on port 53; up to
  13 per domain. Glue needs addresses, not host names.

**Start with a subdomain.** Delegate for example `cdn.example.com` (an NS
record set at your current DNS provider pointing at the Eridian
nameservers). The parent domain, its mail and its DNSSEC stay where they are,
and undoing it is deleting that NS record set.

### Prepare the nameservers

1. Run 1.3.0 or later on at least two servers with fixed public addresses.
   **DNS › Nameservers** (MCP `eridian_dns_nameservers`) shows each server's
   support, settings, addresses and problems.
2. Per server, turn on **Nameserver** (`nameserver.enabled`) and set
   **Nameserver name** (`nameserver.public_name`, e.g. `ns1.example.com`, a
   server value only). MCP: `eridian_dns_nameserver_change` actions `enable`
   and `set_public_name`. Groups and the cluster default can switch it too
   (Settings, `eridian_settings_set`), but the name is per server.
   From 1.5.0 Eridian can name them instead: choose a domain as **Nameserver
   domain** (Settings › DNS nameservers, `dns.nameserver_domain`; needs
   `dns.edit`) and every server with the nameserver on becomes `ns1`, `ns2`,
   ... in it, with its address records kept by Eridian. Changing the domain
   renames them and asks for a confirmation. Details, clashes and replacing a
   server: `docs/nameserver-servers.md`.
3. Open UDP and TCP 53 from anywhere to each server. Cloud servers Eridian
   creates with the nameserver planned get the rule; the Windows installer
   adds Windows Firewall rules; elsewhere:
   `firewall-cmd --permanent --add-port=53/udp --add-port=53/tcp && firewall-cmd --reload`,
   `ufw allow 53/udp && ufw allow 53/tcp`, or the nftables equivalent, plus
   the router or security group in front.
4. The address used for glue and checks is the server's reachability entry
   with role **Nameserver (DNS)** (`dns`), public part `IP:53`; without it,
   the public host of its other roles.
5. From 1.5.0 the default listener `:53` works beside systemd-resolved,
   whose stub holds 127.0.0.53:53. On older servers binding fails
   ("address already in use"): upgrade, or set **Nameserver listener**
   (`nameserver.listen`) to the public address, such as `203.0.113.5:53`
   (behind NAT: the private address the public one forwards to), or set
   `DNSStubListener=no` in `/etc/systemd/resolved.conf` and restart
   systemd-resolved.
6. Wait until the server shows listening and no problems. The controller's
   port check asks each server over UDP and TCP from the controller's
   network.

### Create the domain

**DNS › New domain**: name, backend **Eridian nameservers**, the servers (in
NS order), default TTL, SOA under Advanced. MCP `eridian_dns_domain_change`
action `create`. Then add records in the editor (staged changes, preview,
Apply) or import a zone file or the zone at your provider (**Import**; MCP
`eridian_dns_import`). Every change is previewed first and applies against
the revision you saw; a set someone changed meanwhile is refused as "changed
since". **History** undoes an entry (preview, then apply).

The apex SOA and NS and the addresses of nameserver names inside the domain
are derived (owner "system"); records of managed zones and DNS-01 challenges
are owned by them and read-only in the editor.

### Delegate at the registrar

**DNS › domain › Registrar** (MCP `eridian_dns_delegation`) lists what to
enter, in order:

1. If DNSSEC is on, remove the DS records at the registrar and wait for
   their TTL.
2. For nameserver names inside the domain, register glue (host records)
   with the addresses shown.
3. Set the domain's nameservers to exactly the names shown.
4. Wait for the parent's TTL (often one to two days), then **Check** (MCP
   `eridian_dns_delegation_check`). `ok`: the parent lists exactly these
   servers and each answers authoritatively with the current serial.

The controller checks again every 6 hours and 10 minutes after a nameserver
change. Alerts: `dns_delegation` (mismatch, lame or stale serial for an
hour), `dns_nameserver_down` (an assigned server has not served the current
serial for 5 minutes), `dns_copy_stale`, `dns_nameserver_address` (a
nameserver's address changed; update the glue), `dns_nameserver_clash` (other
records hold a nameserver's name; take them over or delete them),
`dns_nameserver_record` (the records of its name cannot be kept). Checks run
from the controller's network, so the internet may differ until caches expire.

### Move a domain to Eridian, and back

A domain's backend never changes; moving is a new domain plus an import.

1. Create the hosted domain while the provider still serves the name.
2. Import from the provider or a zone file. Warnings say what to fix:
   Cloudflare **proxied** records import their real origin address (it
   becomes public), a flattened apex CNAME becomes ALIAS, DS records at the
   parent must go first.
3. Run the **move check** (MCP `eridian_dns_delegation_check` action
   `move_check`, with extra names the provider has): it compares, set by
   set, what the current nameservers answer with what Eridian answers. Fix
   every difference until it says ready.
4. Switch the nameservers at the registrar. Leave the old provider's zone
   unchanged until the check is `ok` and the old NS TTL has passed.

Moving back: export the zone file (**Export**, MCP `eridian_dns_zonefile`),
load it at the provider (replace ALIAS lines with the provider's own alias
or flattening, or plain A/AAAA), switch the registrar back, remove the glue
for Eridian's names, and delete the hosted domain only after the parent's
TTL has passed: its nameservers stop answering at once.

Upgrade order: controller first, then the nameservers. A server on 1.2.x
cannot be chosen as a nameserver; a server downgraded to 1.2.x stops serving
(status "unsupported"). The 1.3.0 controller database cannot be opened by
1.2.x: keep the pre-upgrade backup.

## 6. Storage

| What | Where | Notes |
| --- | --- | --- |
| Config | `/etc/eridian/eridian.json` (0640 root:eridian); Windows `%ProgramData%\Eridian\eridian.json` | back up separately |
| Controller state | `<data_dir>/controller` (database, CA, backups) | `data_dir` default `/var/lib/eridian`, mode 0750 |
| Node state | `<data_dir>/node` (identity, `control/` with the last snapshot and controller contact, `inventory.db`, `routing.db`) | indexes are caches; delete to rescan |
| Share content | `agent` share roots, absolute, outside `data_dir`, non-overlapping | assigned in the console |
| Edge proxy cache | `<data_dir>/edge/cache` | `edge.cache_max_bytes`, default 10 GiB |
| Compressed copies | `<data_dir>/edge/variants` | on top of the cache: 10% of its limit, at least 64 MiB; may be deleted |
| Access logs | `<data_dir>/edge/logs` | at most 2 GiB per server; see 4i |
| Country database | `<data_dir>/node/geoip`, only on lookups with a global zone and edges with country rules | about 130 MB |

systemd allows writes only to `/var/lib/eridian` and `/srv/eridian`. For share
roots elsewhere: `sudo systemctl edit eridian` →
`[Service]` / `ReadWritePaths=/data/shares`, `chown eridian:eridian /data/shares`,
`systemctl restart eridian` (details: `packaging/linux/README.md`). Folders
outside the writable paths fail with EROFS; the agent reports each member
folder's writability and the share page warns "Not writable for the service".
Replication leaves `agent.transfer.min_free_bytes` free (default 256 MiB). Plan
disk for the share size plus retained deletions and conflicts.

## 7. Accounts and scopes

Roles: `owner` (everything, including `setup.manage`), `operator` (cluster,
customers, services, audit; no team management), `viewer` (read only).
Independent of role, a user has a scope:

| Scope | Reach |
| --- | --- |
| `infrastructure` (default; owners always) | everything the role grants |
| `customers` + customer list | only `customer.read/edit`, `service.read/edit` and, for operators, `service_log.read`, and only for those customers' services and domains; anything else answers 404 |

Customer-scoped users cannot touch nodes, shares, certificates they do not
own, team, audit, or proxy `credential_ref`, and may suspend but not lift a
suspension. The last active owner cannot be demoted, disabled or deleted. Add
members by invitation (7 days by default). Optional TOTP MFA with 10 recovery
codes; an owner resets a member's MFA. Sign-in is throttled after 5 failures.

Programmatic access (scripts, MCP clients) uses API credentials, not
sessions; see [api-credentials.md](api-credentials.md) and [mcp.md](mcp.md).
Three permissions are never granted by default: `credentials.secret_write` (store
secrets, change trust settings), `share_content.read` (read the contents of
share files) and `service_log.read` (read access logs, which hold personal data of
visitors). `eridian_team` lists members, their effective permissions and
pending invitations; changing the team stays in the console.

## 8. Cloud accounts and costs

Provisioning creates real cloud servers for AWS, Azure, GCP and, from 1.4.0,
Hetzner Cloud, DigitalOcean, Vultr, Akamai Linode and OVHcloud.

**Budget providers (1.4.0).** Hetzner Cloud, DigitalOcean, Vultr and Linode
are connected with one API token, OVHcloud with an OpenStack user of the
Public Cloud project (user name, password, project ID and the subsidiary of
the account, which picks the price list). They create **Linux servers only**.
Their sizes include the boot disk (the disk size follows the size, no disk
cost) and, where the provider lists it, monthly traffic. Hetzner Cloud and
OVHcloud bill in **EUR**: set the USD rate under Settings → Cloud
provisioning → Currency rates (no outside rate service is used); without a
rate the console shows the provider's price only and creating is refused.
Costs are shown in the provider's currency and in USD; the high-cost
threshold stays in USD. These providers have no readable server console,
so the controller makes each new server's first SSH host key itself, pins
it before connecting and has the server replace it before the bootstrap
access is removed (OVHcloud: read from the console log). The token or
password is only sent to the provider's API host. **In 1.4.0 these five
providers were tested against simulated provider APIs only, not real
accounts**; check the provider's console after deleting servers.
`docs/budget-clouds-runbook.md` has a short manual check per provider.

- Credentials are entered in the console or kept in files on the controller:
  - **Add cloud account** (Accounts → Cloud accounts): pick the provider,
    follow the setup steps (IAM user access key, Azure service principal with
    client secret and resource group, GCP service-account JSON key), name the
    account, **Test connection**, confirm with your current password (and
    authenticator code when two-factor sign-in is on), **Save**. The secret
    becomes a stored credential: encrypted with the controller's master key in
    `<data_dir>/controller/secrets/<id>.sec` (0600, directory 0700, key in
    `master.key`) and never shown again or returned by the API. **Rotate
    credentials** checks the new secret (same provider account) and asks for
    your password again; deleting the last account using a stored credential
    deletes it. Needs `cluster.edit`. The generic API is
    `/api/v1/credentials` (other features will store their secrets the same
    way). Over MCP: store the secret with `eridian_credential_change` (needs
    `credentials.secret_write`), then `eridian_cloud_account_connect`.
  - **Use credentials from controller configuration**:
    `controller.cloud.credentials: [{name, provider, file}]` (owner-only,
    ≤64 KiB; restart to add). Config names are resolved first. Rotate these
    by replacing the file.
  Neither kind enters the database, API, events or logs. Full backups (with
  passphrase) carry the stored credentials and their master key sealed with
  the passphrase; `--no-keys` and pre-upgrade backups leave them out (an
  in-place restore keeps the ones present). Keep `master.key` with the data
  directory: without it stored credentials cannot be read.
- Nothing connects to the controller: it dials each new server over SSH
  (Linux, 22) or WinRM (Windows, 5986) from its egress address, copies an
  Eridian package, and enrolls the server over its control listener (7405).
  The controller needs no public address, inbound port or port forward.
  `cloud.egress_addresses` (or the egress probe) must give its public egress
  address, and packages (release feed or `cloud.packages`) must cover every
  platform you provision with public images. The retired
  `controller.cloud.callback_url` is ignored. See
  [Cloud provisioning readiness](#cloud-provisioning-readiness).
- The **Prepare access** step of Add cloud account shows, per provider, the
  setup steps, every permission the access check looks for (full names), a
  copyable policy/role document (AWS IAM policy JSON, two Azure custom role
  JSONs, GCP custom role YAML) and a CLI script (`aws`, `az`, `gcloud`) that
  creates the identity. These lists are generated from the adapters and a
  test fails when they drift.
- Connecting an account runs an access check. When the credentials
  authenticate but lack permissions, the console says which provider account
  was reached and lists each missing permission once, with a link where one
  helps (for example enabling a disabled GCP API). Errors about one credential
  field (regions, locations, zones, subscription ID, resource group) are shown
  next to that field.
- Permissions the check could not confirm either way (for example AWS
  DryRun probes in an account without a default VPC) are listed as **not
  verified**: the account still connects, nothing is shown as passed, and a
  refusal at provisioning time names the denied action (for example
  `ec2:CreateSecurityGroup`).
- AWS firewall: Eridian creates or reuses security groups
  `eridian-nodes-agent` (TCP 7401), `eridian-nodes-lookup` (7402) and
  `eridian-nodes-edge` (7403) in each VPC it launches into, open to the
  internet, and attaches those of each server's roles. It also manages
  `eridian-nodes-control` (SSH 22 / WinRM 5986 and control 7405 from the
  controller's egress address only; stale sources are revoked) and, for
  edges created with open web, `eridian-nodes-web` (80/443). They are kept when
  servers are deleted; delete them yourself once no server uses them.
  Security groups Eridian did not create are never changed. Public subnets
  give servers a public IPv4 address (billed by AWS); a private subnet
  without NAT is warned about in the cost review.
- Azure firewall: every server gets its own network security group
  `mrd-<token>-nsg` on its network interface, allowing only its roles' ports
  from anywhere (7401 peer, 7402 lookup, 7403 edge), plus `eridian-controller`
  (SSH/WinRM and 7405 from the egress address) and, with open web,
  `eridian-web` (80/443); Azure's default rules
  deny the rest. It is deleted with the server (and on a rolled-back create).
  Servers join an existing subnet, which may be in another resource group
  (the subscription role covers `subnets/join/action` there). Locations
  without a usable subnet are marked **no subnet yet** with the
  `az network vnet create` command; the console preselects one that has a
  subnet. Marketplace images sold under a plan (Rocky Linux, some AlmaLinux)
  show **accept terms first** with the `az vm image terms accept` command
  until the subscription accepts them. Paste the client secret's **Value**,
  not its Secret ID; new roles take 5–10 minutes to propagate.
- If **Save** stores the credential but connecting the account then fails,
  the stored credential is removed and the wizard returns to the credentials
  step: the secret was cleared for safety, so enter it again, test and save.
- **Cost review is mandatory.** The console shows an estimate of
  (size price + disk price) × quantity from list prices (monthly, 730 h);
  create fails with `reason=cost_changed` if the price moved since you looked.
  The estimate covers compute and disk (Azure also a static IP); it does not
  include traffic, snapshots or taxes. There is no spend cap beyond this
  per-request review.
- Each server shows its bring-up step (connecting, installing, enrolling),
  its pinned host key and where the pin came from: **console output** (AWS,
  GCP: the server prints its SSH host keys on the serial console),
  **generated** (Windows: the controller made the WinRM certificate) or
  **first use** (Azure, or no console keys in time; recorded and shown).
  A server presenting another key fails and is deleted; nothing is sent to
  it. After enrolling, the one-time bootstrap account is removed
  (**bootstrap revoked**).
- A server the controller cannot reach within `cloud.reach_timeout` (5 m)
  fails fast with the egress address in the reason (check routes and
  that the egress address is right) and is cleaned up. When its console
  (AWS, GCP) shows no host keys either, the operating system never came
  up and the reason says so (**did not finish booting**): pick a size
  with more memory (AlmaLinux 8, for one, does not boot in the 0.5 GiB of
  a t3a.nano) or another image. The console preselects the cheapest size
  with at least 1 GiB.
- Approval: **manual** (default) leaves servers held; you approve each by
  fingerprint. **Automatic** approves with the fingerprint the install
  reported; delivery stays held either way. A server that does not
  enroll within `enroll_timeout` (30 m) fails and is cleaned up; use **cancel**
  or **remove server** to delete instances. Deleting a provisioned node:
  decommission it first.
- Disconnecting an account stops new provisioning but keeps existing servers
  managed.

Always confirm the instance is gone in the provider console after cleanup.

### Cloud provisioning readiness

GET `/api/v1/cloud-providers` returns `readiness`
(`eridian.cloud_readiness/v1`); the Add cloud account guide shows it as a
checklist and the Provisioning page shows a banner while anything is wrong.

| Check | Status when wrong | Fix |
| --- | --- | --- |
| Controller egress (`egress`) | **blocking** while unknown: create is refused; warning when an address is not public or the probe sees an address the setting lacks | Set `cloud.egress_addresses` in Settings > Cloud provisioning to the public IP/CIDR your outbound traffic leaves from, or a `cloud.egress_probe_url` the controller can reach. New servers open SSH/WinRM and the control listener only to these addresses. |
| Installer (`installer`) | **blocking** when this controller cannot install servers | Run the controller with its control CA and remote installer (default install). |
| Packages (`packages`) | warning | Release signing keys (signed release feed) or custom `cloud.packages`: one entry per platform (`linux` amd64/arm64 `.deb` or `.rpm`, `windows` amd64 `.msi`) with an https `url` and `sha256`. The controller downloads each itself; servers never do. |
| Managed firewall (`firewall`) | always ok | Informational: SSH 22 / WinRM 5986 and control 7405 open only to the egress address; role ports 7401-7403 to everyone; 80/443 on edges when requested. Nothing needs to reach the controller: no inbound port or port forward. |

A request whose image does not include Eridian and has no matching package
is refused by the estimate and by create (`failed_precondition`,
`reason=no_package`, field `image`); nothing is launched. Images with
Eridian preinstalled are the account's own images tagged (AWS, Azure) or
labelled (GCP) `eridian-image`; they need no package.

## 9. SFO example (copyable)

A controller at `ctl.example.net` and one San Francisco site node `sfo1` running
agent + lookup + edge, serving `files.example.net`. Files:
[`examples/sfo/controller.json`](examples/sfo/controller.json),
[`examples/sfo/sfo-node.json`](examples/sfo/sfo-node.json) (both pass
`eridian config validate`).

```sh
# --- controller host ---
sudo apt install ./eridian_<version>_amd64.deb
sudo install -m 0640 -o root -g eridian docs/examples/sfo/controller.json /etc/eridian/eridian.json
sudo systemctl restart eridian

# --- sfo1 host (agent, lookup, edge) ---
sudo ERIDIAN_NO_START=1 ERIDIAN_ROLES=agent,lookup,edge \
     ERIDIAN_CONTROLLER_URL=https://ctl.example.net:7404 apt-get install -y ./eridian_<version>_amd64.deb
sudo install -m 0640 -o root -g eridian docs/examples/sfo/sfo-node.json /etc/eridian/eridian.json
sudo eridian config validate
# firewall: 80->7403, 443->7443 (tcp), 443->7443 (udp only if edge.quic_listen is set), 7401 from peers
sudo -u eridian env ERIDIAN_ENROLL_TOKEN='<invitation-token>' eridian enroll --name sfo1
sudo systemctl start eridian
sudo -u eridian eridian node status      # "pending approval" until step 1 below
```

Then in the console:

1. **Approve** `sfo1` after matching the fingerprint, then **release** it. Until
   then it is held and serves nobody.
2. **Sites**: create site `sfo`; set `sfo1` site to `sfo`.
3. **Shares**: create share `assets`, place it on `sfo1` with a folder such as
   `/srv/eridian/assets`.
4. **Certificate**: order a managed certificate for `files.example.net`,
   `sfo.cdn.example.net` and `sfo1.cdn.example.net`. DNS-01 validates all
   three without an open port (§5).
5. **Delivery**: publish a service for `assets` bound to `files.example.net`
   (http and https) with that certificate.
6. **Zone**: hostname `sfo.cdn.example.net`, edge domain `cdn.example.net`,
   site `sfo`, lookup `sfo1`, strategy `least_utilization`.
7. **DNS**: `sfo.cdn.example.net` and `sfo1.cdn.example.net` → sfo1's public IP,
   or let the zone manage them (§5). Clients fetch
   `https://sfo.cdn.example.net/…`: `sfo1` has both the lookup and edge roles,
   so its edge listeners (80 and 443) answer the zone host name too. A lookup
   on its own server uses `lookup.listen` and `lookup.tls_listen`; forward 80
   and 443 to those. Do not CNAME `files.example.net` to the zone host name (the
   lookup matches zone host names only; see §5); to route `files.example.net`
   through the lookup, use it as the zone hostname instead.
8. **Route test** in Delivery: expect a `307` to `https://sfo1.cdn.example.net/…`.

An AI agent can do the same over MCP: guide topic `workflow-mcp-publish`.

## 10. Backup, fallback and rollback

**Routing fallback.** A site zone names at most one other site
(`fallback_site_id`). Lookups use local-site edges first; the fallback site only
when no local edge is healthy and has the file; never a third site. A global zone
has no fallback site: it tries all its sites, nearest to the client first (§5). No candidate → `503` if the file is
known, else `404`. A lookup keeps working through a controller outage for the
service's `policy_ttl_seconds`, then answers `503`. Restarting a lookup or an edge
during the outage does not change that. Run two lookups per site.

**Service rollback.** Changes to a published service go through draft → preview →
staged rollout (canary stages, bake time, max failures). Rollback restores the
previous spec on every node at once; for a new service it unpublishes it.
Certificate rollback swaps back to the previous version while it is valid.

**Upgrade rollback and disaster recovery.** See
[backup-upgrade-recovery.md](backup-upgrade-recovery.md): pre-upgrade archives are
written automatically; restore them with `--force` and reinstall the older
package. Take a backup with the CA key before every upgrade:

```sh
eridian backup create --out /var/backups/eridian-$(date -u +%Y%m%dT%H%M%SZ).mbak \
    --passphrase-file /root/eridian-backup.pass
eridian backup verify --in <file> --passphrase-file /root/eridian-backup.pass
eridian upgrade check
```

Upgrade in this order: controller, lookups, edges. Turn on protection only after that
([4h](#4h-protecting-a-service-v47)). Uninstall keeps config and state.

**Locked out after an address change.** A listen address change reverts by itself
if nobody confirms it. If you still cannot reach the console, return to the
configuration file's addresses:

```sh
sudo systemctl stop eridian
sudo -u eridian eridian settings reset     # [--config PATH] [--json]
sudo systemctl start eridian
```

This resets only the console and node listeners, the public URL and the node URL.
It refuses to run while the controller runs. To force an address instead, write
`<data_dir>/controller/listen_override`, for example
`{"listen": "127.0.0.1:7400"}`, and restart. The file always wins until you
delete it. A server uses `<data_dir>/node/listen_override`, for example
`{"listen.agent": ":7401"}`.

**Settings after an upgrade from 1.0.1 or earlier.** On the first start the
controller imports every setting the configuration file sets into the runtime
settings once (cluster document revision 1 by `system:import`; listen
addresses; each server's file values into its server override when it first
reports them). Effective values do not change. From then on change settings in
**Settings** (or the API / MCP `eridian_settings_*`); the file is a seed only and
the console marks file values that differ as *shadowed*. Secrets in files
(SMTP password, SSH/WinRM keys, cloud credential files, edge origin key files)
keep working and are listed under Settings › File credentials and Delivery ›
Origin credentials for import into stored credentials. The file is never
rewritten, so a downgrade runs from it: stop, restore the pre-upgrade backup
(the older release refuses the newer database on its own) and install the older
package. Changes made after that backup are lost.

Hosts with the agent role: 1.0.1 also refuses the agent's newer
replication state (`transfer: state schema 6 is newer than supported 3`); it
is not in the controller backup. The agent copies it to
`<data_dir>/node/transfer.db.pre-upgrade-v3` before migrating; with the
service stopped, move `transfer.db`, `transfer.db-wal` and `transfer.db-shm`
aside and copy that file to `transfer.db` (`cp -p`) before starting the older
release. Steps: [Node rollback](backup-upgrade-recovery.md#node-rollback-agent-replication-state).
`eridian upgrade check` lists the copies.

## 11. Verification status

Checked while writing: both SFO configs pass `eridian config validate`; the
CLI usage, ports and defaults above match `internal/cli`, `internal/config`
and `internal/auth`. Package install, remove/reinstall, backup, verify and
restore are exercised by `scripts/test-packages/container-test.sh`; the
settings upgrade (1.0.1 with every section populated → this release → downgrade
→ roll forward) by `scripts/test-packages/systemd/host-settings.sh`. Not run
here: a live SFO deployment, a real ACME CA, real cloud accounts, Windows.
