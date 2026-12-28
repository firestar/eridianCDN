# DNS editor and nameservers contract (v48, revision 3; automatic nameserver names v50)

Target release **1.3.0**. Card D0 wrote this contract, the API types
(`api/v1/dns.go`, `api/v1/dns_names.go`), the store migration (15) and the
compatibility tests. It is binding for cards D1 to D8: each card builds its
part from this document without asking, edits only the files section 17 gives
it, and merges back into the integration branch `r16-dns`.

A DNS domain is either **hosted** on Eridian servers acting as authoritative
nameservers (backend `eridian`), or kept at an **existing DNS provider**
(backend `provider`: Cloudflare, Route 53, Azure DNS, Google Cloud DNS, RFC
2136) and edited through the provider's API. Being a nameserver is a runtime
switch per server, not a bootstrap role. Zones can use hosted domains through
the new provider kind `eridian`. Every setting is reachable from the console
and from MCP.

Contents: 1 Decisions · 2 What exists · 3 Resources · 4 Change sets,
history, undo · 5 Import and export · 6 Names, values, limits · 7 Nameserver
settings, delivery and reports · 8 API, permissions, errors · 9 Store · 10
Provider domains · 11 Provider kind `eridian` · 12 Port 53 · 13 Console · 14
MCP, guides, docs · 15 Mixed versions and upgrade · 16 Tests · 17 Build plan
and file ownership · 18 Left out, room left · 19 Risks · 20 Changes made by D0 ·
21 Revisions · 22 Automatic nameserver names (v50)

## 1. Decisions in short

- One resource **`dns_domain`** (ID `dnsd_...`) for both backends. Name and
  backend never change after creation (moving a domain = new domain + import).
- Record sets are keyed by **relative name + type** (`www/A`, `@/MX`). Values
  are stored and compared in one canonical presentation form
  (`NormalizeRecordValue`). Types: A, AAAA, CNAME, MX, TXT, NS, SRV, CAA, and
  ALIAS (apex of hosted domains only).
- Every set has an **owner**: `user` (editable), `zone` (managed zone DNS,
  `owner_ref` = zone ID), `acme` (DNS-01 challenge, `owner_ref` = certificate
  ID), `system` (derived apex SOA/NS and in-domain nameserver addresses of a
  hosted domain). Only `user` sets change through change sets.
- Changes go through one **change set** path: preview (before/after,
  problems, warnings) then apply with `expected_revision`. Import and undo
  produce a change set that is applied the same way.
- Hosted domains have **history** (one entry per applied change, undo builds
  the inverse change set). Provider domains have no history in Eridian; their
  sets carry an opaque **version** for conflict checks.
- Nameserver settings are **node settings** `nameserver.enabled`,
  `nameserver.public_name`, `nameserver.listen` (default `:53`). They are
  never delivered in `node_settings` (1.2.1 nodes reject unknown node keys,
  section 15); they travel in the new snapshot field **`nameserver`**.
- Delivery like GeoIP: the snapshot carries only domain IDs, serials and
  digests; the node fetches each domain's content over its control
  connection (`GET /node/v1/dns/zones/{id}/{sha256}`) and keeps it on disk.
  The controller stays private and only dials out.
- **Feature reporting**: builds with the nameserver send
  `Heartbeat.nameserver` (features `nameserver`, `alias`), also while it is
  off. A server without the feature cannot be assigned to a domain and gets
  no `nameserver` snapshot field; old nodes ignore the field anyway.
- New permissions `dns.read` / `dns.edit`. New provider kind `eridian` (no
  credential), behind `apiv1.DNSEridianBuilt` until card D4.
- Migration **15** `dns_hosted`; a controller of 1.2.x cannot open the
  upgraded database (like migration 14).
- Out of scope, with room left: DNSSEC signing, secondaries/zone transfer,
  location-aware answers (section 18).

## 2. What exists today

| Piece | Where | Used how |
|---|---|---|
| DNS providers (`dnsp_`), kinds, credentials, TSIG, provider zones | `api/v1/acme_dns.go`, `internal/acmedns` | D3 extends the adapters to list and edit every record type; D4 adds kind `eridian` |
| Managed zone address records (v41) | `api/v1/zone_dns.go`, `internal/dnsrecords`, table `dns_managed_records` | its records appear as owner `zone`; with an `eridian` provider they are written into the hosted domain (D4) |
| ACME DNS-01 (v40) | `internal/certs/dns01.go`, `acmedns.Service.Present/CleanUp` | records appear as owner `acme`; with an `eridian` provider they are written into the hosted domain (D4) |
| GeoIP delivery by digest (v44) | `internal/control/geoip.go`, `control.Agent.FetchGeoIP`, `internal/geoip/node.go` | the model for zone content delivery |
| Feature reports (v47) | `Heartbeat.edge/lookup`, `control/edgereport.go`, table `control_node_edge` | the model for `Heartbeat.nameserver` and `dns_node_reports` |
| Node settings (ST3, ST5) | `api/v1/node_settings.go`, `internal/nodesettings`, `internal/control/node_settings.go` | nameserver keys resolve like any node key but are delivered separately |
| Reach records, exposure | `api/v1/reach.go`, `internal/reach` | new reach role `dns` gives the public address for glue and checks |
| Cloud firewall plan | `api/v1/cloud_firewall.go` (`protocol` is `tcp` only today) | D5 adds UDP 53 and TCP 53 |

## 3. Resources

All types are in `api/v1/dns.go`; field comments there are part of this
contract.

### 3.1 Domain (`eridian.dns_domain/v1`, resource `dns_domain`, ID `dnsd_`)

| Field | Rules |
|---|---|
| `name` | ASCII (punycode), lowercase, no trailing dot, at least two labels, `NameHost` rules; unique among live domains (store index, section 9) |
| `display_name` | derived Unicode form (`ToUnicodeName`) when it differs |
| `backend` | `eridian` or `provider` |
| `provider_id` | backend provider only: a `dnsp_` provider whose `zones` contain `name` exactly (the domain is the provider zone, not a name inside it) |
| `provider_zone_id` | derived from the provider's last test (`DNSProviderTest.zones`) |
| `nameserver_node_ids` | backend eridian only; 0 to 13, ordered (order of the apex NS records); rules in 7.5 |
| `default_ttl` | 0 (= 3600) or 30 to 604800 |
| `soa` | backend eridian only: `primary_ns` (default first nameserver's public name), `contact` (email; default `hostmaster@<domain>`; RNAME on the wire, dots in the local part escaped), `refresh` 60..2419200 (3600), `retry` 60..86400 (600), `expire` 3600..2419200 (1209600) and at least refresh+retry, `negative_ttl` 30..86400 (300) |
| `serial` | derived, hosted only; rule in 4.4 |
| `sha256` | derived: digest of the current `NameserverZone` bytes |
| `record_sets` | derived count (provider: as of the last read) |
| `delegation` | derived: state of the last delegation check (`unchecked` before the first) |
| `created_at`, `created_by`, `updated_at`, `revision` | as every resource; `revision` bumps on every change of settings **and** records (hosted) |

Request `eridian.dns_domain_request/v1` (`DNSDomainRequest.Validate`
normalizes). `PUT` with a different `name` or `backend` is
`failed_precondition` (field `name`/`backend`).

Delete: hosted domains drop their records, content and history rows (audit
events stay); refused (`failed_precondition`) while a DNS provider of kind
`eridian` lists the domain in its zones. Provider domains are only forgotten;
the provider is never touched.

### 3.2 Record set (`DNSRecordSet`)

| Field | Rules |
|---|---|
| `name` | relative ASCII, `@` = apex; `NormalizeRecordName` (section 6.2) |
| `type` | `RecordTypes()`; lists may also show other types read-only |
| `ttl` | 0 = domain default (hosted) or provider automatic; else 30..604800 |
| `values` | 1..100, canonical (`NormalizeRecordValue`), sorted, unique |
| `owner`, `owner_ref` | section 1; `""` reads as `user` |
| `proxied` | Cloudflare only, A/AAAA/CNAME; `nil` elsewhere |
| `version` | opaque; hosted: `HostedVersion` (digest of ttl, values, owner); provider: adapter-defined (record IDs + content hash) |
| `read_only`, `read_only_reason` | provider records the editor cannot represent (other types, Cloudflare flattened apex CNAME on a provider domain, records with provider-only options); never in a change set |
| `updated_at` | hosted only |

Rules between sets: `CheckRecordSets` (section 6.4).

### 3.3 Record list (`eridian.dns_record_list/v1`)

`GET .../records` returns every set sorted by name then type. Hosted domains
include the `system` sets (apex SOA shown as type `SOA` read-only, apex NS,
A/AAAA of in-domain nameserver names, 7.5) so the console shows the whole zone.
Provider domains are read live from the provider (`read_at`); a provider
failure is `unavailable` and raises alert `dns_provider_error` (8.5).
Query parameters: `name`, `type` (exact), `q` (substring of name or value).

### 3.4 Other documents

`DNSChangeSet`, `DNSChangePreview`, `DNSChangeResult`, `DNSHistoryEntry`
(section 4), `DNSImportRequest` (5), `DNSDelegation` (7.6),
`DNSDomainStatus`, `DNSNameserverList` (7.7), `NodeNameserver`,
`NameserverZone`, `NameserverReport` (7). Goldens for each are in
`api/v1/testdata/` (section 20).

## 4. Change sets, history, undo

### 4.1 Preview and apply

Both take `eridian.dns_change_set/v1`:

- `POST /api/v1/dns/domains/{id}/changes/preview` answers
  `eridian.dns_change_preview/v1`; never writes.
- `POST /api/v1/dns/domains/{id}/changes` applies and answers
  `eridian.dns_change_result/v1`.

Steps (the same code for both; apply refuses whatever preview reports as a
problem):

1. `DNSChangeSet.Validate` (form), then `NormalizeChange` per change against
   the domain name and backend. Field paths are `changes[i]...`.
2. Two changes of one key: `invalid_argument`, field `changes[i]`.
3. A change of a set whose owner is not `user`, or of a `read_only` set:
   `failed_precondition`, field `changes[i].name`; for an owned set the
   problem (and the apply error) has details `owner`, `owner_ref`
   (`DNSProblem.details`, rev 1; `apiv1.OwnedProblem`). An upsert may not
   create a set at a key an owner holds even when the set is absent: a
   `system` key (apex NS, in-domain nameserver addresses) or, on provider
   domains, a `dns_managed_records` row (`managed = 1`) or a DNS-01
   challenge in flight (rev 1). Deleting an absent owned key is `unchanged`.
4. `version` given: it must equal the current set's version, and the set must
   exist; else `revision_mismatch`, field `changes[i].version`. Empty
   version: no check (hosted domains are still guarded by
   `expected_revision`; provider domains get warning `no_version` when the set
   exists).
5. The resulting complete set list must pass `CheckRecordSets` and the limits
   (6.5); problems name the change that caused them where possible.
6. Hosted: an ALIAS needs every assigned nameserver to report `alias`
   (`failed_precondition`, field `changes[i].type`).
7. Apply only: hosted domains need `expected_revision` equal to the domain's
   current revision (`invalid_argument` when 0, `revision_mismatch` when it
   moved). Provider domains: `expected_revision`, when set, is checked against
   the domain resource.

Items: one per change, `action` `create`, `update`, `delete` or `unchanged`
with `before`/`after`. A change set whose every item is `unchanged` applies
as a no-op (same revision, no history entry, no serial bump).

Warnings (codes in `dns.go`): `mail_records` (MX, TXT starting `v=spf1`,
names `_dmarc`, `*._domainkey`), `wildcard` (creating a wildcard),
`no_version`, `provider_ttl` (the provider rounds the TTL; D3 adapter tells),
`few_nameservers`, `nameserver_not_serving`, `owned_record` (a change next to
an owned set), `transfer_refused` (rev 1, provider domains on RFC 2136: the
primary refuses zone transfers for the key, so only the changed names were
read and checked; domain-level warning in `warnings`).

Apply, hosted: one store transaction updates `dns_records`, the domain
resource (revision + 1, serial, sha256, record count), appends `dns_history`,
replaces `dns_zone_content` and appends audit event `dns.records_changed`
(data: domain ID, history seq, counts, keys up to 50; never full values of
TXT). Afterwards the control service rebuilds the snapshots of the domain's
nameservers (D2 calls `control.Service.Notify`).

Apply, provider: changes run in order through the adapter (D3, 10.2); the
first failure stops; its item carries `error`, later items carry an error
`aborted` (`code` `failed_precondition`, message "not tried"). Audit event
`dns.records_changed` with the outcome per key. No history, no domain
revision bump.

### 4.2 History (hosted only)

`GET /api/v1/dns/domains/{id}/history` pages `eridian.dns_history_entry/v1`
newest first (`limit` default 50, max 200; cursor). Provider domains:
`failed_precondition`. Kinds: `change`, `import`, `undo`, `zone` and `acme`
(written by D4 when an owner writes into a hosted domain), `settings`
(nameservers, TTL, SOA changed: items are the derived `system` sets before and
after). At most 1000 entries per domain; the oldest are pruned in the same
transaction. Items never carry warnings.

### 4.3 Undo

`POST /api/v1/dns/domains/{id}/history/{seq}/undo` returns a preview whose
`change_set` reverses entry `seq` (`undo_of` = seq): `after` absent → upsert
`before`; `before` absent → delete; both → upsert `before`. Each change
carries the version of the set as that entry left it, so a later change of
the same set shows as problem `revision_mismatch` ("changed since").
Entries of kind `zone`, `acme` and `settings` cannot be undone
(`failed_precondition`). The client applies the change set with
`POST .../changes`; the new entry has kind `undo` and `undo_of`; audit event
`dns.change_undone`.

### 4.4 Serial

Hosted domains only. On every content change: `serial = max(previous + 1,
YYYYMMDD00)` with today's UTC date. Starts at `YYYYMMDD01` on creation. Serial
arithmetic past 4294967295 wraps per RFC 1982 (never expected). The serial is
in the `NameserverZone`, the snapshot and the domain.

## 5. Import and export

### 5.1 Import

`POST /api/v1/dns/domains/{id}/import` (`eridian.dns_import_request/v1`)
answers a `DNSChangePreview` with `change_set` and `skipped`; the client
applies the change set as usual and the history entry has kind `import`
(audit `dns.records_imported`). Mode `merge` (default) keeps sets the source
lacks; `replace` deletes the editable ones the source lacks. Owned and system
sets are never touched.

**Zone file** (`source: zonefile`, `content` up to 4 MiB; parser in D2):
RFC 1035 master format with `$ORIGIN`, `$TTL`, `@`, relative names, blank
owner = previous owner, parentheses, `;` comments, class `IN` optional, TTL
units (`1h`, `2d`, `1w`), quoted strings with `\"`, `\\` and `\DDD`.
`$INCLUDE`, `$GENERATE` and other classes are skipped (`unsupported_type`).
Records of one name and type become one set; its TTL is the lowest of its
records. TXT records with several strings become one value (strings joined).
`ALIAS` is accepted as a type (PowerDNS/DNSimple style). Skipped with a
warning: other types (`unsupported_type`), names outside the domain
(`out_of_zone`), SOA (`soa_ignored`), apex NS of hosted domains
(`apex_ns_replaced`). TTL below 30 is raised (`ttl_raised`). Duplicates merge
(`duplicate_merged`).

**Provider** (`source: provider`, `provider_id`): reads the provider zone of
the same name (D3's list call) and imports into this domain, typically a new
hosted domain. Warnings per record: a `proxied` Cloudflare record imports its
real origin address and so publishes it (`proxied_exposes_address`); a
flattened apex CNAME becomes ALIAS (`apex_cname_as_alias`); the provider's
own NS and SOA are replaced (`apex_ns_replaced`, `soa_ignored`); other types
are skipped. Domain warning `dnssec_at_parent` when the parent zone has DS
records for the domain (the controller asks the parent, 7.6): delegating to
Eridian, which does not sign, breaks resolution until the DS records are
removed at the registrar.

### 5.2 Export

`GET /api/v1/dns/domains/{id}/zonefile` (`dns.read`) answers `text/dns`:
header comment (domain, serial, time, "ALIAS lines are Eridian extensions"),
`$ORIGIN <domain>.`, `$TTL <default>`, SOA, apex NS, then every set sorted by
name and type, absolute targets with a trailing dot, TXT as quoted
`TXTChunks` strings with `"`, `\` and non-printable bytes escaped as `\DDD`.
Provider domains export what the provider returns (read-only sets as
comments). Export then import of the same file is a no-op.

## 6. Names, values and limits (shared helpers, `api/v1/dns_names.go`)

Every card uses these functions; none writes its own name or value rules.

### 6.1 Names

- Wire form is ASCII: lowercase, no trailing dot, labels 1..63, name up to
  253 characters, last label not numeric.
- `ToASCIIName` converts Unicode labels to punycode A-labels (own RFC 3492
  coder, no new dependency). Labels may hold letters, digits, combining marks
  and hyphens; each rune is lowercased; input is expected in NFC (no
  normalization tables in the standard library); `ß`/`ς` are kept
  (non-transitional, like browsers). `ToUnicodeName` is for display only.
- `ValidateDNSName(n, rule)`: `NameHost` (letters, digits, hyphens; domains,
  nameserver names, NS/MX/SRV targets), `NameTarget` (plus underscores; CNAME
  and ALIAS targets), `NameOwner` (plus one leading `*` label; record names).
  Hyphens not first or last in a label; `xn--` labels must decode to a valid
  lowercase label.

### 6.2 Record names

`NormalizeRecordName(s, domain)`: `""` and `@` are the apex; a trailing dot
makes a name absolute (must be in the domain); a name without one that equals
the domain or ends with `.<domain>` is also taken as absolute (users type the
full name); anything else is relative. Wildcards: `*` or `*.<name>` only.
SRV names start with `_service._protocol`.

### 6.3 Values

Presentation forms and canonical output are listed in `ParseRecordValue`.
Targets are absolute names (one trailing dot allowed on input, none on
output). Null MX is `0 .`; SRV target `.` means "no service". TXT: UTF-8
without control characters except tab, up to 4000 bytes per value, spaces
kept exactly; on the wire split by `TXTChunks` into strings of at most 255
bytes, never inside a UTF-8 character. CAA: `flags tag "value"`, tag one of
`CAATags`, value printable ASCII without `"` or `\`, up to 1024 bytes.
`RecordData` is the parsed form nameservers encode from.

### 6.4 Rules between sets (`CheckRecordSets`)

One set per name and type; a name with a CNAME has no other set; no CNAME at
the apex; ALIAS only at the apex of hosted domains, one value, not beside A or
AAAA; no apex NS set on hosted domains (system); an NS set below the apex
(delegation) is alone at its name and only A/AAAA (glue) may exist below it;
no wildcard NS; CNAME/ALIAS not pointing at itself. Errors name
`record_sets[i]` and are deterministic.

### 6.5 Limits

| Limit | Value | Error |
|---|---|---|
| domains per cluster | 1000 (`MaxDNSDomains`) | `resource_exhausted` |
| record sets per domain | 10000 | `invalid_argument` / `resource_exhausted` on apply |
| values per set | 100 | `invalid_argument` |
| wire size of one set | 16 KiB (`RecordSetWireSize`) | `invalid_argument` |
| changes per change set | 1000 | `invalid_argument` |
| comment | 256 printable bytes | `invalid_argument` |
| zone file | 4 MiB | `invalid_argument` |
| `NameserverZone` document | 16 MiB | apply fails `resource_exhausted` |
| nameservers per domain | 13 | `invalid_argument` |
| history per domain | 1000 entries | pruned |
| TTL | 30..604800 (0 = default) | `invalid_argument` |

## 7. Nameserver settings, delivery and reports

### 7.1 Node settings

| Key | Type | Default | Notes |
|---|---|---|---|
| `nameserver.enabled` | bool | false | the runtime switch |
| `nameserver.public_name` | string | "" | host name such as `ns1.example.com`; **server records only**: a group or cluster default write (PUT or validate) is refused, `invalid_argument` (400) with field `values.nameserver.public_name`; a value stored before that check is ignored and shown as a problem. Empty: the server's automatic name when the cluster setting `dns.nameserver_domain` is set (v50, section 22), else no name |
| `nameserver.listen` | string host:port | `:53` | UDP and TCP on the same address |

Defined in `NameserverSettingKeys()` with section `NameserverSettingSection()`
and checked by `CheckNameserverValue`. They resolve server → group → cluster →
built-in like other node keys and are set through the existing node settings
endpoints (`/api/v1/settings/node`, group and server agent settings) and MCP
settings tools. No configuration-file key exists (no `FileKey`): they are
runtime settings only.

**Removal guard.** `dnshost.Service.Guard` wraps the controller API (HTTP and
the remote MCP tools' in-process calls alike, `HandlerMCPGuarded`): node
decommission, revoke, delivery draining, fleet actions `decommission`,
`revoke`, `drain`, and server, group or cluster agent-settings writes that
turn `nameserver.enabled` off on a server assigned to a hosted domain are
refused (`failed_precondition`, details `reason=nameserver_assigned`,
`domains`) unless the request carries `?confirm_nameserver=true`. Rollbacks
(`POST /api/v1/nodes/{id}/agent-settings/rollback`,
`/api/v1/groups/{id}/agent-settings/rollback`, `/api/v1/settings/node/rollback`)
are checked like a PUT of the version they restore (revision 0: nothing set).
The MCP tools `eridian_fleet_action`, `eridian_settings_set` and
`eridian_settings_rollback` take `confirm_nameserver` (bound into the
preview's confirmation) and send it.
Changing the cluster setting `dns.nameserver_domain` so that nameservers are
renamed is refused the same way with reason `nameserver_renamed` (22.1).

**Delivery rule.** A 1.2.1 node refuses a whole snapshot whose
`node_settings.values` has a key it does not know
(`TestNameserverKeysBreakOldNodes`). So: card D2 appends the keys to
`NodeSettingKeys()` and the section to `NodeSettingSections()` **in the same
commit** in which `internal/control/node_settings.go` drops every key with
`IsNameserverKey` from `NodeSettingsDelivery` for every node. They are then
delivered only through `ClusterSnapshot.nameserver`.

### 7.2 Snapshot field `nameserver` (`NodeNameserver`)

Present only when the server's last report has feature `nameserver` and its
resolved `nameserver.enabled` is true. Fields: `listen` (resolved),
`public_name` (resolved), `domains` = every hosted domain listing the server
in `nameserver_node_ids` and having content, sorted by ID, each with `id`,
`name`, `serial`, `sha256`, `size`. Domains with an ALIAS are left out for a
server without feature `alias` (and the domain status says `unsupported`).
A snapshot revision moves when any of this changes, like GeoIP.

### 7.3 Content fetch

`GET /node/v1/dns/zones/{id}/{sha256}` on the controller's node listener
(mutual TLS, `NodeAuth.RequireNode`, D2 in `internal/control/dns.go`):
answers the exact `dns_zone_content` bytes (`application/json`, `ETag:
"<sha256>"`, `Cache-Control: no-store`) only when the node's current snapshot
names that ID and digest (`permission_denied` otherwise, `not_found` when the
content moved on). The node side is `control.Agent.FetchDNSZone(ctx, id, sum
string, limit int64, dst io.Writer) (int64, error)` (D1,
`internal/control/agent_dns.go`), shaped like `FetchGeoIP` and working over
node-dialed and controller-dialed connections alike. The node checks
`NameserverZoneDigest(body) == sha256`, decodes with
`Decode(..., SchemaNameserverZone, ...)` (full `NameserverZone.Validate`) and
only then answers from it.

Node storage: `<data_dir>/node/dns/<domain id>.json` (exact bytes, written
atomically). After a restart the node loads the files its last applied
snapshot names and answers at once, before the controller is reachable. A
domain leaving the snapshot is dropped from memory and disk. When the node has
had no successful control exchange for the SOA `expire` of a domain, it
answers SERVFAIL for it (state `expired`), as a secondary would.

### 7.4 Answering (card D1)

Authoritative only (AA set, RA clear, never recursion). UDP and TCP on
`listen`; TCP with 2-byte length framing, idle timeout 10 s. EDNS(0) with a
1232-byte buffer (`DefaultNameserverUDP`); truncation (TC) when an answer does
not fit; no EDNS options echoed except the OPT record. QUERY opcode only
(others `NOTIMP`); AXFR/IXFR and names outside delivered domains `REFUSED`;
`ANY` answered minimally (RFC 8482); case-insensitive matching with the
query's case preserved. NXDOMAIN/NODATA with the SOA in authority (TTL =
min(SOA TTL, negative_ttl)); CNAME chains followed inside the domain (at most
8); wildcards per RFC 4592; delegations as referrals with glue (AA clear).
Apex SOA and NS and in-domain nameserver addresses come from the
`NameserverZone` (`soa`, `nameservers`, system sets). ALIAS (feature
`alias`): A/AAAA of the target from the node's own data when the target is in
a delivered domain, else from the system resolver, cached for min(set TTL,
300 s) and at least 30 s; on failure the last answer is served for up to one
hour, then SERVFAIL. Response rate limit per client /24 (IPv4) or /56 (IPv6):
200 answers per second, then every second answer is TC and the rest dropped
(counted in `dropped`).

### 7.5 Choosing nameservers (card D2)

`nameserver_node_ids[i]` must be an approved, not decommissioned server whose
last report has feature `nameserver` (else `failed_precondition`, field
`nameserver_node_ids[i]`, details `reason=unsupported`, `version`) and whose
resolved `nameserver.public_name` is set (`reason=no_public_name`); public
names of one domain are distinct. Assigning a server that is off, offline or
not listening is allowed with warning `nameserver_not_serving`; fewer than two
servers gives `few_nameservers`. Servers whose exposure is internal
(`ResolveExposure`) get warning `nameserver_not_serving` with reason internal.
A server that later reports no feature (downgrade) stays assigned, gets no
`nameserver` field and shows `unsupported`.

Public names inside the domain itself (`ns1.example.com` for `example.com`)
need addresses in the zone: the controller adds `system` A/AAAA sets for them
from the glue addresses (7.6); a user set at that name and type is a problem.

### 7.6 Registrar instructions and delegation check

`GET /api/v1/dns/domains/{id}/delegation` (`eridian.dns_delegation/v1`):
`nameservers` (public name, node, addresses, `glue` when the name is inside
the domain, problems), `instructions` (ordered sentences: register glue hosts
with their addresses; set the domain's nameservers to the names; when the
parent has DS records: remove them first; wait for the parent's TTL, then
check) and the last `check`.

Addresses for glue and checks: the public host of the server's reach record
for role **`dns`** (`ReachRoleDNS`, new in v48); its port must be 53 (else
problem "resolvers only use port 53"); without it, the public host of the
other roles (`edge_http`, `lookup_http`, any), as `internal/dnsrecords` does.
A host that is a name, not an IP, is a problem (glue needs addresses).
IPv4 and IPv6 both.

`POST .../delegation/check` (`dns.edit`) runs now; the controller also checks
every 6 hours and 10 minutes after a nameserver change. The check runs on the
controller with outbound UDP/TCP 53 only: find the parent zone (system
resolver), ask each parent server without recursion for the domain's NS
(authority + glue) and DS, then ask every listed and every assigned
nameserver at its public addresses for the SOA (AA bit, serial). 3 s per
query, 30 s overall. States: `ok`, `not_delegated`, `mismatch`, `lame`,
`stale_serial`, `error`. Stored in `dns_delegation_checks`; audit
`dns.delegation_checked`.

### 7.7 Reports and status

`Heartbeat.nameserver` (`NameserverReport`) on every heartbeat of a build with
the nameserver (any role), also while it is off: `features`, `listening`,
`listen` (bound address), per delivered domain `id`, `serial` being answered,
`sha256`, `state` (`serving`, `loading`, `stale`, `expired`, `error`),
`error`, `loaded_at`; cumulative `counters` since `boot_id` (queries,
noerror, nxdomain, refused, servfail, truncated, tcp, dropped); `last_error`
(for example "listen udp :53: address already in use (systemd-resolved?)").
The controller keeps the last report in memory and writes `dns_node_reports`
when features, listening or a domain state change (not for counters), like
`control_node_edge`.

`GET /api/v1/dns/domains/{id}/status` (`eridian.dns_domain_status/v1`):
per assigned server the controller's view: the node's own state, else
`not_serving` (off or not listening), `offline` (no heartbeat), `unsupported`.
`GET /api/v1/dns/nameservers` (`eridian.dns_nameserver_list/v1`): every
approved server with `supported`, resolved settings, addresses, assigned
domains, problems (no public name, port check failures from D5, internal
exposure, report `last_error`) and the last report.

## 8. API, permissions, errors

### 8.1 Endpoints

| Method and path | Permission | Body / answer |
|---|---|---|
| `GET /api/v1/dns/domains` | `dns.read` | `Page[eridian.dns_domain/v1]`; `backend`, `q`, `limit`, `cursor` |
| `POST /api/v1/dns/domains` | `dns.edit` | `eridian.dns_domain_request/v1` → 201 domain |
| `GET /api/v1/dns/domains/{id}` | `dns.read` | domain + `ETag` |
| `PUT /api/v1/dns/domains/{id}` | `dns.edit` | `If-Match` + request |
| `DELETE /api/v1/dns/domains/{id}` | `dns.edit` | `If-Match` → 204 |
| `GET /api/v1/dns/domains/{id}/records` | `dns.read` | `eridian.dns_record_list/v1` |
| `POST /api/v1/dns/domains/{id}/changes/preview` | `dns.read` | change set → preview |
| `POST /api/v1/dns/domains/{id}/changes` | `dns.edit` | change set → result |
| `GET /api/v1/dns/domains/{id}/history` | `dns.read` | `Page[eridian.dns_history_entry/v1]` |
| `POST /api/v1/dns/domains/{id}/history/{seq}/undo` | `dns.read` | preview with `change_set` |
| `POST /api/v1/dns/domains/{id}/import` | `dns.edit` | `eridian.dns_import_request/v1` → preview with `change_set` |
| `GET /api/v1/dns/domains/{id}/zonefile` | `dns.read` | `text/dns` |
| `GET /api/v1/dns/domains/{id}/delegation` | `dns.read` | `eridian.dns_delegation/v1` |
| `POST /api/v1/dns/domains/{id}/delegation/check` | `dns.edit` | `eridian.dns_delegation/v1` |
| `GET /api/v1/dns/domains/{id}/status` | `dns.read` | `eridian.dns_domain_status/v1` |
| `GET /api/v1/dns/nameservers` | `dns.read` | `eridian.dns_nameserver_list/v1` |
| `GET /node/v1/dns/zones/{id}/{sha256}` | node mTLS | `eridian.nameserver_zone/v1` bytes |

Nameserver settings use the existing node settings endpoints (their
permission rules). Import from a provider and apply on a provider domain need
`dns.edit` only; the provider's credential is never shown.

### 8.2 Permissions

`dns.read` and `dns.edit` (D2, `internal/auth/authorize.go`): owners hold
both; operators hold both; viewers hold `dns.read`. Not customer-scopable in
v48 (room left: a future `customer_id` on domains). API credentials and MCP
grants treat them like `cluster.read` / `cluster.edit`.

### 8.3 Errors

| Code | When |
|---|---|
| `invalid_argument` | any `Validate`/`Normalize` failure (field set), two changes of one set, `expected_revision` 0 on hosted apply |
| `failed_precondition` | change of name/backend; owned, system or read-only set; unsupported or nameless nameserver; ALIAS without feature `alias`; history of a provider domain; undo of zone/acme/settings entries; delete of a domain an `eridian` provider uses; kind `eridian` before D4; provider cannot store the type or option (D3) |
| `revision_mismatch` | `expected_revision` or a change's `version` is stale (412) |
| `already_exists` | a live domain of that name (checked before the store index) |
| `not_found` | domain, history entry, content |
| `unavailable` | provider or DNS check unreachable (retryable) |
| `resource_exhausted` | 1000 domains; zone content over 16 MiB |
| `permission_denied` | missing permission; node fetching content its snapshot does not name |

Preview `problems` use the same codes and fields.

### 8.4 Audit events

Resource events of `dns_domain` (created, updated, deleted) as for every
resource, plus `dns.records_changed`, `dns.records_imported`,
`dns.change_undone`, `dns.delegation_checked` (`api/v1/dns.go`). Never full
TXT values or provider credentials.

### 8.5 Alerts

Source `dns` (`AlertSourceDNS`), key `<kind>:<id>`:
`dns_nameserver_down` (an assigned server does not serve the current serial
for 5 minutes; subject the domain), `dns_delegation` (last check `mismatch`,
`lame` or `stale_serial` for an hour; `not_delegated` raises nothing),
`dns_provider_error` (a provider domain cannot be read). Resolved when clean.
Since v50 also `dns_nameserver_clash` and `dns_nameserver_record` (22.7).

## 9. Store (migration 15 `dns_hosted`)

Domains are revisioned resources (kind `dns_domain`) in `resources`.
Migration 15 adds:

| Object | Content |
|---|---|
| index `resources_dns_domain_name` | unique `json_extract(data,'$.name')` over live `dns_domain` rows |
| `dns_records` | `(domain_id, name, type)` key; `ttl`, `record_values` (JSON canonical array), `owner` (`user`/`zone`/`acme`; `system` is never stored), `owner_ref`, `version`, `updated_at`; index on `(owner, owner_ref)` |
| `dns_history` | `(domain_id, seq)` key; `at`, actor, `kind`, `comment`, `revision`, `serial`, `undo_of`, `items` JSON |
| `dns_zone_content` | current `NameserverZone` bytes per domain with `serial`, `sha256`, `generated_at` |
| `dns_node_reports` | last nameserver report per node (`features` JSON, `report` JSON, `reported_at`) |
| `dns_delegation_checks` | last check per domain (`state`, `result` JSON, `checked_at`) |

Unique-name violations surface as `internal` from the store: D2 checks first.
The pre-upgrade backup hook runs (14 → 15). Builds before v48 refuse the
upgraded database ("newer than this build"), so a downgrade needs the
pre-upgrade backup. Further tables need migration 16, owned by D2 only.

## 10. Provider domains (card D3)

### 10.1 Reading

New adapter calls in `internal/acmedns` (D3): list every record of a zone
(all types the provider returns), grouped into `DNSRecordSet`s with
`version`; types outside `RecordTypes()` and records with options the editor
cannot keep are `read_only` with a reason. Cloudflare: `proxied` from the
record; TTL 1 ("automatic") reads as 0; apex CNAME (flattened) is read-only on
provider domains. Route 53: alias records are read-only. Azure, Google: record
sets map 1:1. RFC 2136: AXFR from the primary over TCP with the TSIG key; a
refused transfer is `failed_precondition` with the server's answer ("allow
transfers for this key") and details `reason` `transfer_refused`; sets are
then read by name and previews carry warning `transfer_refused`. Transfer
replies are TSIG-verified (rev 1, RFC 8945 5.3.1): the first and the last
message must be signed with the key, at most 99 unsigned in a row, MACs
chained from the request MAC, time within the fudge; any failure is
`failed_precondition` ("failed TSIG verification") with no by-name
fallback. Error answers (REFUSED, NOTAUTH, ...) carry no records and are
not verified. Ownership: sets matching `dns_managed_records` are
owner `zone`, `_acme-challenge` TXT sets present while a challenge runs are
owner `acme`.

### 10.2 Writing

Upsert replaces the whole set (values, TTL, proxied); delete removes it.
Before each change the adapter re-reads the set and compares `version`
(`revision_mismatch` on mismatch). Cloudflare: one record per value, TTL 0 →
1 (automatic), minimum 60 otherwise (`provider_ttl` warning when raised);
Route 53 UPSERT/DELETE of the rrset; Azure and Google record set PUT/DELETE
and changes; RFC 2136 delete RRset + add with TSIG, prerequisite on the old
content. Provider errors map to `unavailable` (network, 5xx, rate limit) or
`failed_precondition` (refused, unsupported type). The existing managed
address record and DNS-01 code paths keep working unchanged.

## 11. Provider kind `eridian` (card D4)

`DNSEridian` (`"eridian"`) providers have no credential, settings or
nameservers; `zones` must be hosted domains (controller check,
`failed_precondition` otherwise). `DNSProviderRequest.Validate` accepts the
kind only when `apiv1.DNSEridianBuilt` is true: D4 sets it in its own commit
and adds the kind to the `DNSKinds()` catalog. With it:

- managed zone address records (v41) write A/AAAA sets with owner `zone`
  (`owner_ref` the zone) into the hosted domain (history kind `zone`);
- DNS-01 writes `_acme-challenge` TXT sets with owner `acme` (history kind
  `acme`) and removes them after the attempt; propagation is checked by asking
  the domain's assigned nameservers at their public (else LAN) addresses for
  the TXT value;
- both go through the same apply path as user changes (store transaction,
  serial, content, snapshot rebuild).

### 11.1 As built (card D4, v48 addendum; no type changes)

- `GET /api/v1/dns-provider-kinds` lists kind `eridian` (no
  `credential_kind`, empty `credential_fields`) once a hosted domain or an
  eridian provider exists; `DNSKinds()` lists it whenever
  `DNSEridianBuilt` (now true).
- Internal API: `acmedns.Hosted` (`HostedDomainByName`, `HostedSet`,
  `WriteOwnedSets`, `ServingTargets`, all `apiv1` types) implemented by
  `dnshost.Service` (`internal/dnshost/owned.go`); `OwnedChange.Adopt` lets
  owner `zone` take over a `user` or other `zone` set (never `acme` or
  `system`). Controller line: `dnsp.UseHosted(dnsh)`.
- Managed zone records: `dnsrecords` writes through
  `acmedns.SetZoneAddressRecords` (zone ID = `owner_ref`); equal values are
  adopted silently and so become locked (owner `zone`); conflicts and
  `adopt` work as with other providers.
- DNS-01 wait: every assigned server must report the written serial (or
  later) in state `serving`/`stale` **and** answer every value over DNS at a
  public address, else LAN address (port 53; LAN of role `dns` keeps its
  port). A server `not_serving` or `unsupported` fails the attempt at once;
  `offline` and lagging servers are waited for until the provider's
  propagation time. The error names each server and its reason; the
  certificate backs off and retries; cleanup (also after a controller
  restart, `certs.storedDNS`) removes the values. Wildcard and apex share
  one acme set.
- Moving a zone to another DNS provider: the new provider's records are
  written first; records Eridian kept at the previous provider stay, shown
  in `GET /api/v1/zones/{id}/dns` with role `stale`, state `removing` and a
  reason naming the previous provider, until `POST
  /api/v1/zones/{id}/dns/sync?remove_previous=true` (refused with
  `failed_precondition`, details `reason=not_in_sync`, while a replacement
  record is not `in_sync`; audit `zone.dns_previous_removed`). Moving back
  takes the kept records over. Stored as `dns_managed_records` rows with
  zone ID `<zone>|<previous provider>`.
- Deleting a hosted domain an eridian provider lists stays refused; the
  error names the zone routes and certificates using it through the
  provider (details `zones`, `certificates`, `providers`).
- Kept records are the `stale` records whose reason names "the previous DNS
  provider" (also after a failed removal: "kept at the previous DNS provider
  <name> (<id>); removing it failed: ..."). Console and MCP tell them from
  ordinary stale records by that wording (D4 gaps).
- Console (D4 gaps): the DNS provider form offers kind `eridian` without a
  credential section (`auth_ref` "", nothing stored first) and picks its
  zones from the hosted domains (`GET /api/v1/dns/domains?backend=eridian`,
  searchable multi-select); the zone's DNS records view offers "Remove
  records at previous provider" (confirm dialog) and lists the records of a
  `not_in_sync` refusal. MCP: `eridian_dns_provider_change` accepts kind
  `eridian` without `auth_ref`; `eridian_zone_dns_change` action
  `remove_previous` (confirm-gated).

## 12. Port 53 (card D5)

- Linux: the service unit gains `CapabilityBoundingSet=CAP_NET_BIND_SERVICE`
  and `AmbientCapabilities=CAP_NET_BIND_SERVICE` (only binding ports below
  1024; the unit comment changes accordingly). Windows services can bind 53
  already. No redirect (Windows portproxy has no UDP).
- Cloud firewall plans: `CloudFirewallEntry.protocol` gains `"udp"`
  (additive); provisioning with the nameserver planned opens UDP 53 and TCP 53
  to the internet (purpose `role`); existing plans are unchanged.
- Port checks from the controller (outbound only): for each enabled
  nameserver, an SOA query over UDP and TCP to the LAN and public addresses
  (7.6) for one assigned domain, or any query (an answer of REFUSED still
  proves reachability). Results feed `DNSNameserver.problems` through
  `dnshost.Options.PortProblems func(nodeID string) []string` (D2 defines,
  D5 implements in `internal/dnsports`). The check proves reachability from
  the controller's network only; the delegation check (7.6) is the outside
  view.
- Detect the common conflict: a node's `last_error` with "address already in
  use" on port 53 gives the problem "another DNS service (often
  systemd-resolved) holds port 53: set nameserver.listen to the public
  address (such as 203.0.113.5:53) or turn off its stub listener".

### 12.1 Reach, listeners and firewall plans (v48 addendum, D5 gaps)

Additive clarification; no type changes, v48 stays the version.

- **No listener kind `dns`.** `NodeListenerKind` keeps `lookup_http`,
  `edge_http`, `edge_https`: a 1.2.x controller (`testdata/v47`
  `validateListeners`) refuses a heartbeat with an unknown kind, so a 1.3
  node reporting `dns` there would lose its control connection to an old
  controller. The nameserver's listener is reported only in
  `Heartbeat.nameserver` (`listen`, `listening`, `last_error`), which old
  controllers ignore (section 15). Route tests and `routing.Advertise` never
  need port 53.
- **Reach role `dns`** stays controller-side only: reach records are never
  delivered to nodes (`NodeReachDelivery` carries the mode only) and a
  1.2.x controller cannot open the migration-15 database, so no old decoder
  ever sees the role.
- **Cloud servers** Eridian creates get a reach entry `dns` at
  `<host>:53` (public or LAN like the other roles) when the nameserver
  switch is on through the request's placement groups or the cluster
  default when the server is advertised (`internal/cloud` `reachAddresses`).
  A switch turned on later keeps the record as it is; glue and port checks
  then use the fallback of 7.6 (same host as the other roles), which for
  cloud servers is the same address. Operators can add or edit the entry in
  the reach editor (D6: role "Nameserver (DNS)").
- **Unmanaged servers** (not created by Eridian, or a provider without
  `NameserverFirewall`): no plan exists; `dnsports` problems carry the
  manual steps (`ManualSteps`: ufw/firewalld/nftables, Windows rules). The
  CS7 plan of a provisioning request lists UDP/TCP 53 (`FirewallRequest.Nameserver`)
  and, for providers that do not manage port 53, a note to open it by hand.
- **GCP IPv6**: rule `eridian-dns-<network>` is IPv4 only (`0.0.0.0/0`).
  A GCP rule takes IPv4 or IPv6 ranges, not both, and the adapter creates
  IPv4-only instances (no `ipv6AccessConfigs`), so a `::/0` twin would open
  nothing. When the adapter gains dual-stack instances it adds
  `eridian-dns6-<network>` with `::/0`. AWS opens both (security groups mix
  them).
- **AWS permission** `ec2:ModifyNetworkInterfaceAttribute`
  (`NameserverPermissions`) is optional: not in `RequiredPermissions` (the
  access check does not look for it), listed in `permissions.json` as
  `optional`, shown in the console guide as "optional, needed for nameserver
  servers" and granted by a separate policy statement `EridianNameserver`;
  MCP topic `cloud-provisioning` says the same.

## 13. Console (card D6)

New area `web/src/dns/` with a DNS entry in the navigation:

| Screen | Content | Controls |
|---|---|---|
| Domains | name (Unicode), backend, nameservers, serial, delegation state, record count | filter by backend (select), search |
| New domain | name, backend (select: Eridian nameservers / DNS provider), provider (searchable combobox), servers (searchable multi-select combobox), default TTL (select: 60, 300, 3600, 86400, other), SOA under "Advanced" | |
| Domain records | table grouped by name; owner badge; read-only reason; proxied badge | add/edit dialog: type (select of `RecordTypes`, ALIAS only on hosted apex), name, TTL (select + number), value rows per type, proxied (checkbox, Cloudflare), staged changes list, preview diff with problems and warnings, Apply |
| History | entries newest first, items before/after | Undo (preview then apply) |
| Import / export | paste or upload zone file, or provider (searchable combobox) + mode (select); preview with warnings; export download | |
| Registrar | instructions with copy buttons, glue table, check result, Check button | |
| Nameservers | each server: switch (enabled), public name, listen, supported, listening, domains, problems | writes node settings through the existing endpoint |

Every field from section 3 and 7.1 is reachable. Desktop and mobile
Playwright/browser checks are required; existing settings screens show the
`nameserver` section automatically once D2 adds the keys. The reach editor
has a fixed role list: D6 adds role `dns` ("Nameserver (DNS)") to
`web/src/servers/reach.ts` (`ReachRole`, `REACH_ROLES`, labels) and
`ROLE_ORDER` in `web/src/delivery/zoneDns.ts`.

## 14. MCP, guides, docs (card D7)

New module `internal/mcpdns` (tools named `eridian_dns_*`):
`eridian_dns_domains` (list/get), `eridian_dns_domain_change`
(create/update/delete), `eridian_dns_records` (list), `eridian_dns_changes`
(preview/apply), `eridian_dns_history` (list/undo preview), `eridian_dns_import`
(preview), `eridian_dns_zonefile` (export), `eridian_dns_delegation`
(get/check), `eridian_dns_nameservers` (list, plus enable/disable/set public
name via the node settings endpoints). Enums are schema enums; TXT values
returned to agents are marked as untrusted data. Parity entries in
`internal/mcpmodules/parity_test.go` and `parity_fields_test.go`; tool count
in `internal/mcpremote/parity_test.go`. Guide topics: new `dns-hosting.md`,
`dns-editor.md`, `troubleshoot-dns.md`; update `ports.md`, `reachability.md`,
`certificates.md`, `zones-routing.md`. Docs: `architecture.md` section,
`operator-guide.md`, `console-parity.md`, `console-data-contract.md`.

## 15. Mixed versions and upgrade

| Situation | What happens |
|---|---|
| 1.2.x node, 1.3 controller | node sends no `nameserver` report → cannot be assigned, gets no `nameserver` field (and ignores it: `TestOldDecodersReadNameserverDocuments`); `node_settings` never carries nameserver keys |
| 1.3 node, 1.2.x controller | the old controller ignores `Heartbeat.nameserver` (tested with the v46 and v47 decoders); node never serves |
| node downgraded to 1.2.x | its last snapshot on disk has `nameserver`, ignored; the controller sees no feature and stops delivering; domain status `unsupported` |
| controller downgraded to 1.2.x | refuses database version 15; restore the pre-upgrade backup |
| 1.3 node, nameserver feature not built yet (before D1 merges) | no report (`nameserverBuilt` false in `internal/nameserver`) |

Upgrade order: controller, then nameserver nodes. `api/v1/testdata/v47` is
the frozen decoder of release 1.2.1, generated by `tools/apicopy` from commit
9ca80b8; `testdata/v46` stays the 1.1.14 decoder.

## 16. Tests (card D8 and each card)

Each card: unit tests with `-race`, plus

| Card | Must show |
|---|---|
| D1 | answers for every type, wildcard, CNAME chain, delegation + glue, NXDOMAIN/NODATA with SOA, ANY, EDNS + TC, TCP, REFUSED outside, no recursion, ALIAS cache and stale, expire, digest mismatch refused, restart serves from disk, rate limit, fuzzed packet parser |
| D2 | every endpoint with permissions; change set rules of 4.1 one by one; serial; history pruning; undo with "changed since"; import of a real BIND file and a Cloudflare export; delegation check against a local fake parent (no real DNS); stripping of nameserver keys from `node_settings`; snapshot field only for reporting servers |
| D3 | every adapter against `internal/acmedns/dnstest` mocks: list, upsert, delete, version conflict, read-only cases; old DNS-01 and zone DNS tests unchanged |
| D4 | zone records and DNS-01 into a hosted domain end to end with a node answering |
| D5 | unit file, firewall plan goldens, port check against a local listener |
| D6 | Playwright desktop and mobile for every screen of section 13 |
| D7 | parity tests, MCP e2e harness (`tools/mcpfixture`) |
| D8 | flowtest: hosted domain served by two nodes, change → both serve the new serial, node restart offline, one node on the 1.2.1 binary never chosen; fuzzing of zone file parser and DNS packet parser; security review (open resolver, amplification, untrusted TXT in UI/MCP) |

No test may use real DNS, registrars, cloud providers or secrets.

## 17. Build plan and file ownership

| Card | Content | Owns (creates or edits) | Needs |
|---|---|---|---|
| D0 | this contract, types, migration 15, compat tests | `api/v1/dns*.go`, `control.go`, `acme_dns.go`, `reach.go`, `schema.go`, goldens, `testdata/v47`, `tools/apicopy`, `internal/store/migrate.go`, this file | — |
| D1 | nameserver engine on nodes | `internal/nameserver/**` (new; `nameserverBuilt` const); `internal/control/agent_dns.go` (new); `internal/control/agent.go`: one field `NameserverReport func() *apiv1.NameserverReport` and one line in the heartbeat build; `internal/roles/roles.go`: one block creating the nameserver for every node process (dir `<data_dir>/node/dns`) | D0 |
| D2 | controller: domains, records, history, import/export, delegation, delivery, alerts, permissions | `internal/dnshost/**` (new: service, http routes, zone file, delegation check, `Options.PortProblems`); `internal/control/dns.go` (new: snapshot field, node route, report observe/persist); `internal/control/service.go`, `http.go`, `node_settings.go` (hook lines only); `internal/auth/authorize.go`; `api/v1/node_settings.go` (only appending `NameserverSettingKeys()`/`NameserverSettingSection()`); `internal/roles/controller/controller.go` (one block after `dnsrecords`); migration 16 if needed | D0 |
| D3 | provider adapters list/edit all types | `internal/acmedns/**` (new `records*.go`, adapter files, `dnstest` mock extensions) | D0 |
| D4 | kind `eridian` | `internal/acmedns/eridian.go` (new) + one case in `acmedns/service.go`; `internal/dnsrecords/**`; `internal/certs/dns01.go`; `api/v1/acme_dns.go` (only `DNSEridianBuilt = true` and the `DNSKinds()` entry); one line in `controller.go` passing the hosted service | D2, D3 |
| D5 | port 53 | `packaging/linux/**`, `installer/**` (Windows firewall rule), `internal/cloud/**` firewall planning, `api/v1/cloud_firewall.go` (additive `udp` only), `internal/dnsports/**` (new), one line in `controller.go` | D0 (D2 for wiring) |
| D6 | console | `web/src/dns/**` (new), `web/src/nav.ts`, `web/src/router.ts`, `web/src/pages.tsx` (entries only), `web/src/servers/reach.ts` and `web/src/delivery/zoneDns.ts` (role `dns` only) | D2, D3 |
| D7 | MCP, guides, docs | `internal/mcpdns/**` (new), module registration line in `internal/mcpmodules`, parity tests, `internal/mcpguide/topics/*`, `docs/*` (except this file) | D2, D3 |
| D8 | end to end, fuzzing, security review | `tools/flowtest*/**`, `internal/e2e/**`, fixes in the owner's files by agreement | all |

Rules:

- `api/v1` is closed after D0 except the exceptions in the table. A card that
  needs another contract change sends a small additive commit on `r16-dns`
  touching `api/v1/dns*.go` only, with a golden, and shares a finding.
- Shared files get only the lines listed. `controller.go` order: D2 block,
  then D4 line, then D5 line.
- Merge order into `r16-dns`: D1, D3 and D5 any time; D2 before D4, D6, D7;
  D8 last. Each card merges only when `go build ./...` and `go test ./...` are
  green on `r16-dns` plus its branch.
- Build flags: `nameserverBuilt` (D1), `apiv1.DNSEridianBuilt` (D4). Nothing
  that looks finished may appear before its flag is on.

## 18. Left out, and room left

| Left out | Room left |
|---|---|
| DNSSEC signing | domain field `dnssec` and types DS, DNSKEY, RRSIG, NSEC, NSEC3 reserved; warning `dnssec_at_parent` exists |
| secondaries, AXFR/IXFR/NOTIFY | domain field `secondaries` reserved; transfers answer REFUSED |
| location-aware answers | record set field `geo` reserved; nameservers already know their site |
| PTR / reverse zones, other types (TLSA, SSHFP, HTTPS/SVCB, NAPTR) | `RecordType` is an open string; lists show them read-only |
| customer-owned domains | domain field `customer_id` reserved; permissions not scopable yet |
| DNS over TLS/HTTPS, dynamic update to Eridian nameservers | none needed in the types |

## 19. Risks

- **Open resolver / amplification**: never recurse; REFUSED outside; minimal
  ANY; rate limit (7.4); D8 reviews.
- **Port 53 privileges and conflicts**: capability in the unit (12);
  systemd-resolved stub holds `127.0.0.53:53`, binding `:53` can fail; clear
  error and console advice.
- **Controller is private**: delegation and port checks run from inside the
  network; results may differ from the internet (documented in the console).
- **IDN without NFC**: decomposed input gives another A-label; the console
  shows the A-label in the preview.
- **Proxied imports** publish real addresses (warning, 5.1).
- **Old nodes and node settings**: violating 7.1 breaks every 1.2.x node at
  once; the test guards it.
- **Stale content on nodes** during an outage: answered until SOA expire,
  then SERVFAIL.

## 20. Changes made by D0

- `api/v1/dns.go` (new): resources, change sets, history, import, delegation,
  status, node settings keys, `NodeNameserver`, `NameserverZone`,
  `NameserverReport`, features, alerts and audit names; prefix `dnsd`.
- `api/v1/dns_names.go` (new): names, IDN/punycode, record types, value
  parsing, `TXTChunks`, `RecordSetWireSize`, TTL limits.
- `api/v1/control.go`: `Heartbeat.nameserver`, `ClusterSnapshot.nameserver`
  with validation.
- `api/v1/acme_dns.go`: kind `DNSEridian`, `DNSEridianBuilt`, `Known`,
  `NeedsCredential`; `DNSProviderRequest.Validate` handles the kind.
- `api/v1/reach.go`: reach role `dns`.
- `api/v1/schema.go`: the twelve new schemas in `Schemas`.
- Tests: `api/v1/dns_test.go`, `api/v1/dns_names_test.go` (incl. a punycode
  fuzz target); goldens `dns_*.json`, `nameserver_zone.json`,
  `heartbeat_nameserver.json`, `cluster_snapshot_nameserver.json`.
- `api/v1/testdata/v47/v47.go` (new): the 1.2.1 decoder, generated by
  `tools/apicopy` (new).
- `internal/store/migrate.go`: migration 15 `dns_hosted`;
  `internal/store/migrate_dns_test.go`.
- `docs/architecture.md`: current contract v48 in the wire table section.

## 21. Revisions

Revisions are additive within v48 (no schema or wire break; older readers
ignore the new field).

- **Revision 1** (D3 follow-up): `DNSProblem.details` (map, omitted when
  empty) with `owner`/`owner_ref` on owned-set refusals, hosted and
  provider; `apiv1.OwnedProblem`. Warning code `transfer_refused`
  (`apiv1.WarnTransferRefused`) moved into the contract from
  `internal/acmedns`. Provider domains refuse creating an absent set at an
  owned key (4.1 step 3). RFC 2136 zone transfers are TSIG-verified
  (10.1).
- **Revision 2** (D8 security review and fuzzing; no type change):
  - Creating or changing a DNS provider of kind `eridian` needs
    `dns.edit` besides `cluster.edit` (`permission_denied`, field
    `kind`): such a provider writes zone records and DNS-01 challenges
    into hosted domains, so an API credential or MCP grant with
    `cluster.edit` alone cannot reach hosted DNS through it.
  - 4.1 step 3 also covers delegations: an NS set below the apex may not
    cover (sit at or above) a set kept by an owner (`zone`, `acme`), in
    either order: a user delegation over an owned name, and an owner
    write below a user delegation, are `failed_precondition` with
    `OwnedProblem` details. Checked only when the change set touches the
    NS set or the owned set.
  - 7.4: a UDP answer truncated to fit (TC) carries no records, only the
    OPT record (clients retry over TCP; a partial answer only amplified).
    When the rate limiter's prefix table is full within one second (a
    flood of spoofed sources), an untracked prefix gets the empty TC reply
    instead of a full answer, so rotating sources cannot bypass the limit.
  - 5.1: a zone file owner that, made relative to the domain, still ends
    with the domain (`www.example.com` without the trailing dot) is read
    as the editor reads names (`NormalizeRecordName`: the full name), so
    the apex rules (no apex NS, SOA ignored) apply to it.
- **Revision 3** (D8 review gap, F3 residual; no type change): when a
  zone route's DNS provider is kind `eridian`, taking over a user set in
  the hosted domain needs `dns.edit` besides `cluster.edit`
  (`permission_denied`):
  - `POST /api/v1/zones/{id}/dns/adopt` (MCP `eridian_zone_dns_change`
    action `adopt`);
  - creating a zone route with `dns.adopt` on, or changing one whose
    `dns.adopt` stays on when the change touches `dns`, `hostname`,
    `edge_domain`, `scope`, `site_id`, `site_ids` or `fallback_site_id`
    (field `dns.adopt`). Other changes of such a zone (lookups, strategy)
    and turning `dns.adopt` off stay `cluster.edit`.
  Not gated (stated delegation): once a `dns.edit` user made a provider of
  kind `eridian` for a hosted domain, `cluster.edit` may point zone routes
  at it, which writes zone-owned sets only at names without a user set
  (others are conflicts), and `service.edit` may issue certificates whose
  DNS-01 TXT records go through it (`_acme-challenge`, transient). Other
  provider kinds are unchanged (`cluster.edit` adopts).

## 22. Automatic nameserver names (v50)

Instead of typing `nameserver.public_name` on every server, one cluster
setting names a domain under DNS > Domains and the controller gives every
server with `nameserver.enabled` the name `ns1.<domain>`, `ns2.<domain>`, ...
and keeps the A and AAAA records of those names. Additive: with the setting
empty nothing changes, no new field appears and older clients keep working
(`api/v1/testdata/v49`, the decoder of release 1.4.3, reads the new
documents; golden `dns_nameserver_list_auto.json`).

### 22.1 Setting

| Key | Section | Type | Default |
|---|---|---|---|
| `dns.nameserver_domain` | `dns` ("DNS nameservers", new) | `string` with `"ref": "dns_domain"` | `""` (off) |

Value: the ID of a DNS domain (`dnsd_...`), hosted or at a DNS provider.
Read and written like every cluster setting (`GET`/`PUT
/api/v1/settings/cluster`, no password).

`ref` is new in the settings catalog (`SettingKey.ref`): the value is the ID
of a resource of that kind, or `""` for none. `dns_domain` is the only kind
so far (`apiv1.SettingRefDNSDomain`): render a searchable list of `GET
/api/v1/dns/domains` with an empty choice. Catalog entry:

```json
{"key": "dns.nameserver_domain", "section": "dns", "scope": "cluster", "title": "Nameserver domain", "help": "...",
 "type": "string", "default": "", "max_len": 64, "applies_to": "controller", "ref": "dns_domain"}
```

Refused with `invalid_argument` (400), field `values.dns.nameserver_domain`
(also by a rollback; `POST .../validate` lists it in `errors`): not a
`dnsd_` ID; the domain does not exist; the domain is too long for
`ns99999.<domain>`.

**Permission.** A write that changes the value of this key (PUT or rollback)
needs `dns.edit` besides `cluster.edit`, because it renames nameservers and
writes DNS records: `permission_denied` (403), field
`values.dns.nameserver_domain`, details `permission=dns.edit`, audited as
`access.denied`. The same holds for API credentials and MCP grants. Other keys
of the document need `cluster.edit` only.

**Confirmation.** Storing another value (another domain, or empty) that
renames at least one nameserver or takes its name away is refused by `PUT
/api/v1/settings/cluster` and `POST /api/v1/settings/cluster/rollback`
(checked by the version it restores) unless the request carries
`?confirm_nameserver=true`: `failed_precondition` (422), field
`confirm_nameserver`, a message naming the servers, and the details

| Detail | |
|---|---|
| `reason` | `nameserver_renamed` |
| `servers` | JSON array (as a string) of `{"node_id", "node_name", "from", "to"}`, at most 100; `to` is `""` when the server is left without a name |
| `server_count` | how many servers change |
| `domains` | hosted domains with such a server among their nameservers, comma-separated (may be empty) |
| `domains_without_nameservers` | those of them that would have no nameserver with a name left and stop being answered, comma-separated (may be empty) |

`to` is the name the server really gets: names typed in the new domain keep
their numbers (22.2), so an automatic server may also get another number.

No confirmation is needed when nobody's name changes: the first domain, and
servers whose typed names stay. `POST .../validate` never needs it and
answers a warning (field `values.dns.nameserver_domain`) in exactly the same
cases, from the same computation (`dnshost.settingChange`): the message of the
refusal without "; confirm to go on", then "; the address records Eridian
created for the old names are removed". A caller without `dns.edit` gets the
permission error, not this list, and a warning with the count only. MCP: `confirm_nameserver` of
`eridian_settings_set` and `eridian_settings_rollback`, document `cluster`, only
with a change of this key; it is bound into the preview's confirmation.

The chosen domain cannot be deleted: `failed_precondition` (422), details
`reason=nameserver_domain`, `settings=dns.nameserver_domain`.

### 22.2 Numbers and names

- A server has a number while it is approved and `nameserver.enabled`
  resolves to true. New servers take the lowest free number (several at
  once: in the order of their names). Numbers are stored
  (`dns_nameserver_numbers`) and never move by themselves. Switching the
  nameserver off, revoking or decommissioning frees the number for the next
  new nameserver. A server that is offline, stale, held or draining keeps
  its number.
- The server's own `nameserver.public_name` wins; clearing it returns to the
  automatic name. A server that had a number keeps it meanwhile; one that
  never had an automatic name gets none while it has a name of its own.
- **Typed names come first.** A typed name `ns<N>.<domain>` (no leading zeros)
  gives the server number N, at the first activation and later: existing
  `ns1` to `ns4` keep their numbers. If another server has N automatically,
  that one moves to the lowest free number; the others keep theirs. A typed
  name on a server whose nameserver is off holds no number, but no other
  server gets it, so switching that server on renames nobody.
- **Taking an automatic name asks first.** `PUT` and rollback of a server's
  `agent-settings` that type a name another server has automatically are
  refused like a change of the domain (22.1): `failed_precondition` (422),
  field `confirm_nameserver`, `reason=nameserver_renamed`, the same details;
  `servers` lists the other server with the name it gets, not the one being
  edited. Repeat with `?confirm_nameserver=true`. MCP:
  `eridian_dns_nameserver_change` (`set_public_name`) asks for its
  confirmation; `eridian_settings_set` and `_rollback`, document `server`,
  take `confirm_nameserver`.
- **No two servers get the same name.** Between storing a typed name and the
  renumbering (at once, else within a minute) the other server has no name
  (`public_name` absent, `number` still the old one). Typing a name already
  typed on another approved server is refused, also when confirmed:
  `invalid_argument` (400), field `values.nameserver.public_name`, message
  "... is already the name typed on server <name>: every nameserver needs its
  own name" (a rollback: `failed_precondition`, field `revision`). Only while
  a domain is chosen, and only for a name that changes. Equal names typed
  before that stay as they are: one server keeps the records, the other shows
  `record_state: "error"`.
- A rename is audited (below) and is a history entry of the domains it
  concerns; their delegation is checked 10 minutes later, so a registrar that
  still lists the old name raises `dns_delegation`. There is no alert kind of
  its own: the change was confirmed.
- Another domain in the setting: the same numbers in the new domain, except
  those that names typed there hold. The numbers are kept while the setting is
  empty.
- One lookup resolves the name everywhere (`internal/nsauto`,
  `Names.Effective`): the node snapshot (`ClusterSnapshot.nameserver
  .public_name`, exactly as if typed), hosted zones, the nameserver list and
  the port checks. Assigning a server to a domain (7.5) accepts an automatic
  name. The removal guard (7.1) works the same with automatic names.
- Applied at once after a change, else within a minute. Audit
  `dns.nameserver_number_changed` (subject the server; `from`, `to`, 0:
  none).

### 22.3 Address records

For every enabled server whose name, automatic or typed, is inside the
nameserver domain, the controller keeps the A and AAAA sets of the name equal
to the server's glue addresses (7.6), TTL the domain's default.

- **Hosted domain**: derived sets with owner `system`, as for in-domain
  nameservers (7.5), but also for servers that are not nameservers of that
  domain. While a name is published, change sets may not write A, AAAA or
  CNAME there (`failed_precondition`, `changes[i].name`).
- **Provider domain**: written through the provider. Record sets show owner
  **`nameserver`** (new `RecordOwner`; `owner_ref` the server) and are not
  editable. Ownership is a row in `dns_nameserver_records`; every write names
  the version it read. The values are stored there before the provider is
  asked (`pending_values`) and compared with what is there afterwards, so a
  record written right before the controller stopped is Eridian's own, not one
  that was there before. Checked when something changes and every 5 minutes;
  failures are retried after 30 seconds, doubling up to 5 minutes. A managed
  zone record cannot take such a name.
- **Clash**: a set that Eridian does not own is never changed or deleted.
  While an A, AAAA or CNAME with other values holds the name, nothing new is
  written there. Proxied Cloudflare records clash even with equal values.
  Sets that already have the wanted values are adopted silently.
  Names typed on a server inside the domain follow the same rules: their
  records are kept, clash and can be taken over like automatic ones.
- **Removal**: when a name is not needed any more (server off or removed,
  other setting) the sets Eridian created or an operator let it take over
  are deleted. A set that was there before and was adopted because it
  already matched stays, with the last addresses; only the ownership goes
  (in a hosted domain it is an ordinary user record again, with its own
  TTL). While Eridian keeps an adopted set it updates its addresses, and
  removes one address family the server no longer has; if the name passes to
  another server in the same step, the set follows that one. A set someone changed
  at the provider since stays. If a new server then gets the number of an
  adopted record's name, that record is a clash until it is taken over. A
  server that loses its public addresses keeps its record at a provider
  (state `error`). When the domain moves to another DNS provider, the records
  at the previous one stay while the names are needed.

### 22.4 Nameserver list

`GET /api/v1/dns/nameservers` (`dns.read`, unchanged schema
`eridian.dns_nameserver_list/v1`) gains

| Field of the list | |
|---|---|
| `nameserver_domain_id`, `nameserver_domain_name` | the chosen domain; absent while off |

| Field of an item | |
|---|---|
| `public_name` | now the effective name |
| `public_name_source` | `manual` or `auto`; absent without a name |
| `number` | 1 to 99999; absent when none or while off |
| `record_state` | `in_sync`, `pending`, `clash`, `error`; absent while off, while the nameserver is off, and for names outside the domain |
| `record_error` | why it is not `in_sync`; may be absent for `pending` |
| `record_found` | with `clash`: the sets found, `[{type, values, owner?, owner_ref?, read_only?, proxied?}]` |
| `can_take_over` | with `clash`: the take-over below can replace them |

`clash` and `error` texts are also in `problems`. Problems and alerts name a
setting by its title, with the key only where it is what to change:

- `this server has no nameserver name: set its Nameserver name (nameserver.public_name)`
- `a Nameserver name (nameserver.public_name) is set on a group or the cluster default; it only counts in a server's own settings`
- `no public IP address: add a public address with the role Nameserver (DNS) to this server` (also the `record_error` of a server without one)

A hosted nameserver domain
without nameservers of its own is `pending`: nothing answers for it yet.

```json
{"schema": "eridian.dns_nameserver_list/v1", "nameserver_domain_id": "dnsd_...", "nameserver_domain_name": "example.com",
 "items": [{"node_id": "node_...", "node_name": "fra-edge-01", "supported": true, "enabled": true,
   "public_name": "ns2.example.com", "public_name_source": "auto", "number": 2,
   "record_state": "clash", "record_error": "ns2.example.com already has other records (A 203.0.113.7), ...",
   "record_found": [{"type": "A", "values": ["203.0.113.7"], "owner": "user"}], "can_take_over": true}]}
```

### 22.5 Take-over

`POST /api/v1/dns/nameservers/{node_id}/take-over` (`dns.edit`, no body)
replaces the A and AAAA sets found at the server's name with its addresses
and answers the nameserver list (200). Without a clash it changes nothing
(200). Audit `dns.nameserver_records_taken_over` (subject the server; `name`,
`domain_id`, `domain`, `replaced`, `values`); hosted domains also get a
history entry of kind `settings`.

| Error | When |
|---|---|
| `not_found` (404), field `node_id` | no approved server with that ID |
| `failed_precondition` (422), details `reason` | `feature_off`; `no_record_name` (nameserver off, or its name is in another domain); `duplicate_public_name`; `no_public_address`; `not_replaceable` (a CNAME, a set kept by a zone route or a read-only provider record: details `type`, `owner`, `owner_ref`) |
| `revision_mismatch` (412) | the set changed at the provider in between; repeat |
| the provider's error (10.2) | the provider refused or cannot be reached |

MCP: action `take_over_records` of `eridian_dns_nameserver_change` (always
confirmed; the caller also needs `dns.edit`).

### 22.6 Store and mixed versions

Migration **16** `dns_nameserver_names`: `dns_nameserver_numbers`
(`node_id`, unique `number`, `assigned_at`) and `dns_nameserver_records`
(key `provider_id`, `name`, `type`; `domain_id`, `domain`, `node_id`,
`record_values`, `managed`, state). Migration **17** `dns_nameserver_adopted`:
column `adopted` of `dns_nameserver_records` and table
`dns_nameserver_adopted` (key `domain_id`, `name`, `type`; `record`, the
adopted set of a hosted domain). Migration **18** `dns_nameserver_pending`:
column `pending_values` of `dns_nameserver_records`, the write under way. A controller of 1.4.x refuses the upgraded
database; restore the pre-upgrade backup to go back. Nodes need no upgrade:
any build with the nameserver takes the name from its snapshot.

### 22.7 Alerts

Source `dns`, subject the server, key `<kind>:<node id>`, raised after 5
minutes and resolved when clean (take-over, fixed, name no longer needed):

| Kind | Condition |
|---|---|
| `dns_nameserver_clash` | `record_state` is `clash` |
| `dns_nameserver_record` | `record_state` is `error` (no public address, provider failure, name used twice) |
