# Console map

Where each workflow lives in the console (`web/`, embedded from
`internal/console/dist`). The console runs against the real controller API.

| Workflow | Console location |
| --- | --- |
| Overview metrics, attention entries | `/overview` Fleet activity, Site summaries, link summaries |
| Add server, create share | `/overview` quick actions → `/servers#enrollment`, `/shares#create` |
| Recent activity, audit log | `/overview` Recent activity (needs `audit.read`) → subject links, `/operations#audit` |
| Delivery services: create, edit draft, stage, publish, discard, roll back | `/delivery#services` (list; "Create service" dialog with a review step; `?service=…` opens the service with its staged rollout), `#rollouts` |
| Trace a URL for a service | Service row "Trace" / service page "Trace request" → `/zones?zone=…#test` |
| Zone routing for a service | "Zone routing" on the service page → `/zones?service=…#zones` (one row per site) |
| Cache purge | Service row "Purge" / service page "Purge cache" (dialog), also `/delivery#origins` (proxy services; share services are not cached) |
| Cache sync between edges, cached files saved to a share | Service editor (proxy services): cache settings, "Save cached files to a share"; service page "Cache sync" and share-cache figures; `/delivery#origins`; MCP `eridian_delivery_draft_save` (`cache.sync`, `cache.share`) |
| Edge features of a service (v47): compression, headers, CORS, signed links, IP and country rules, rate limit, path rules, access logs | Service editor, sections Delivery, Access, Path rules and Logs; kept "not found" answers under Edge cache; badge for protected services in the list; API fields of `service_request`; MCP `eridian_delivery_draft_save` |
| Signing keys | Service editor > Access > Signed links > Create a signing key (shown once); `POST /api/v1/credentials` kind `edge.url_signing`. Not through MCP |
| Create a signed link | Service page "Delivery & access" > Create link; `POST /api/v1/services/{id}/signed-links`; MCP `eridian_delivery_signed_link`; offline `eridian sign-url` |
| Check a request | Service page > Check a request, also for a draft; `POST /api/v1/services/{id}/edge-check`; MCP `eridian_delivery_edge_check` |
| Access logs | Service page > Access log (files per server, latest lines, download); `GET /api/v1/services/{id}/access-log[/content]`; MCP `eridian_delivery_access_log` (latest lines, at most 200) |
| Take protection away | Confirmation dialog on save, publish, rollback and unpublish; `?allow_unprotect=1`; MCP `allow_unprotect` |
| Jump to a service from servers, shares or audit | `/delivery?service=…#services` opens the service page |
| Test a URL | `/zones#test` (`/delivery#test` redirects) |
| Zone routing (lookups, strategy, fallback) | `/zones#zones`, searchable service filter, Edit dialog with review (`/delivery#zones` redirects) |
| Global zones (nearest site), IP geolocation database | `/zones#zones` zone editor "Scope"; geolocation status with refresh on the zones page; `/zones#test` test as a client at an address or location; Settings › IP geolocation; `GET /api/v1/geoip`, `POST /api/v1/geoip/refresh`; MCP `eridian_zone_save` (`scope`), `eridian_geoip`, `eridian_geoip_refresh` |
| Zone DNS records managed by Eridian | `/zones` DNS column and DNS records view (status, Sync now, Take over, "Remove records at previous provider" after a provider move), "DNS records" in the zone editor; `/api/v1/zones/{id}/dns[/sync,/sync?remove_previous=true,/adopt]`; MCP `eridian_zone_dns`, `eridian_zone_dns_change` (actions sync, adopt, remove_previous) |
| DNS domains, hosted or at a DNS provider (v48, 1.3.0) | Console **DNS** (`web/src/dns`): Domains list (backend filter, search), New domain (backend, provider, servers, default TTL, SOA under Advanced); `/api/v1/dns/domains[/{id}]`; MCP `eridian_dns_domains`, `eridian_dns_domain_change` (delete and dropping a nameserver ask for confirmation) |
| DNS records: edit, preview, apply, history, undo, import, export | DNS › domain › Records (staged changes, preview with problems and warnings, Apply), History (Undo: preview then apply), Import / export; `/api/v1/dns/domains/{id}/records`, `.../changes[/preview]`, `.../history[/{seq}/undo]`, `.../import`, `.../zonefile`; MCP `eridian_dns_records`, `eridian_dns_changes`, `eridian_dns_history`, `eridian_dns_import`, `eridian_dns_zonefile` |
| Registrar data, delegation check, move check | DNS › domain › Registrar (instructions with copy buttons, glue table, Check); `.../delegation`, `.../delegation/check`, `.../move-check`; MCP `eridian_dns_delegation`, `eridian_dns_delegation_check` |
| Nameserver switch per server | DNS › Nameservers (switch, public name, listen, problems; writes the server's node settings), server settings section Nameserver; `/api/v1/dns/nameservers`, `/api/v1/nodes/{id}/agent-settings`; MCP `eridian_dns_nameservers`, `eridian_dns_nameserver_change`, `eridian_settings_set` (groups, cluster default) |
| Automatic nameserver names (v50) | DNS › Nameservers "Nameserver domain" (searchable list of the DNS domains, "None (type names by hand)"; read-only without `dns.edit`; when the controller refuses a change with `nameserver_renamed` the console lists every rename, the domains left without a nameserver and the registrars to update, then saves with the confirmation), per server: automatic name with its number, "Set a name by hand" / "Use the automatic name", address record state, clash with what was found and "Take over" (confirmation names the records replaced); Settings › DNS nameservers (the same domain list for any catalog key with `ref: "dns_domain"`; review and History rollback ask the same way); deleting the chosen domain explains the refusal and links to Nameservers; Alerts label `dns_nameserver_clash` and `dns_nameserver_record` and link to Nameservers; cluster setting `dns.nameserver_domain` (`PUT /api/v1/settings/cluster` and `POST .../rollback` with `?confirm_nameserver=true`), `POST /api/v1/dns/nameservers/{id}/take-over`; MCP `eridian_settings_set`, `eridian_settings_rollback`, `eridian_dns_nameserver_change` (`take_over_records`) |
| File placement | `/zones#placement` shows one share's placement inline (`?share=…`), "Open share" → `/shares/{id}#placement` |
| Failure simulation (edge_offline, site_unavailable, lookup_offline) | Route test scenarios, labelled test-only |
| Cloud provisioning, cloud accounts | `/provisioning`, `/accounts#cloud` |
| Cloud account setup guide (CS1–CS4): required permissions, copyable IAM policy / Azure role JSON / GCP role YAML and CLI scripts, controller readiness | `/accounts#cloud` "Add cloud account" → Prepare access (lists equal the adapters' `RequiredPermissions`, drift-checked by `internal/cloud` `TestGuidePermissionsFixture` + `web/src/cloud/guides/*.test.ts`); MCP: `eridian_cloud_account_connect` with a credential stored by `eridian_credential_change`; the setup guide itself is console only |
| Credential test: missing permissions (with fix links), unverified permissions (v30), connect-failure recovery | Add cloud account → Name, test and save; account row "Check access"; MCP `eridian_cloud_account_action` `check` (result carries `missing`, `unverified`, `help`) |
| Provisioning readiness (controller egress address, installer, packages, managed firewall; nothing inbound to the controller) | `/provisioning` banner, Add cloud account → Prepare access "This controller"; `GET /api/v1/cloud-providers` `readiness`; MCP `eridian_cloud_accounts` `readiness` |
| Catalog v2 (regions, filtered sizes/images, background prices), allow-lists, cloud settings (CS6) | `/provisioning` request form pickers; account row "Settings"; `/accounts#cloud` "Cloud settings"; MCP `eridian_cloud_catalog`, `eridian_cloud_account_settings`, `eridian_cloud_settings` |
| Servers inventory, filters, pagination, bulk actions, revoke, enrollment both directions | `/servers#inventory`, `#enrollment`, `#sites` |
| Server peer links | Server detail "Peer links" → `/network?node=…#links` |
| Server and group settings (per-transfer cap, report interval, scan interval) | Server detail "Agent settings" panel; Sites and groups → "Agent defaults"; `/api/v1/{groups,nodes}/{id}/agent-settings`. The defaults group is selectable because servers can be in several groups |
| Shares: list, create, pause, policy, versions/conflicts, assign servers, per-member path | `/shares`, `/shares/{id}` tabs |
| Upload and delete files in a share | `/shares/{id}#files` (button or drag and drop, progress, cancel; replacing asks first); Settings › Shares sets the largest upload; `PUT`/`DELETE /api/v1/shares/{id}/files/{path}`; MCP `eridian_share_file_upload` (at most 8 MiB), `eridian_share_file_delete` |
| List every file of a share, download one (v46) | No console view yet; `GET /api/v1/shares/{id}/file-list`, `GET /api/v1/shares/{id}/files/{path}` (needs `share_content.read`); MCP `eridian_share_file_list`, `eridian_share_file_read` (at most 1 MiB) |
| Share published paths | Share detail "Published paths" panel + audit history |
| Bulk edit member folders | `/shares/{id}#members`: select members → "Change folders" (per-OS template with `{server}`/`{site}`, preview, one If-Match PUT per member, failures listed and kept selected) |
| Share network filter | Share detail "Network links" → `/network?share=…#links` (links between two members; `GET /api/v1/telemetry/links?share=`) |
| Network sites and links, direction, reverse | `/network#sites`, `#links` |
| Link policy (forward/reverse cap, slow threshold, max attempts, remove) | `/network#links` "Add link policy", link detail "Link policy" panel, `/network#policies`; `/api/v1/link-policies`, enforced by agents. A link can be desired enabled/disabled. Relay, address preference and scheduling priority do not exist |
| Transport settings | `/protocols` with validation and rollback |
| Rollout retry/rollback, audit | `/operations#jobs`, `#audit` |
| Automation rules, pause, approvals | `/automation` |
| Customers, team, my account | `/accounts`, `/me`; MCP: customer tools, `eridian_team` (read only; changing the team stays in the console) |
| Traffic replay: compare strategies, burst replay, drain edges (PG1) | `/zones#test` "Traffic replay" below the URL tester; `POST /api/v1/zones/{id}/route-preview` (dry, no balancing state moves) |
| Combined outages and failure matrix (PG2) | `/zones#resilience` (site/edge/lookup toggles, "Send request", failure matrix of dry traces); route test scenario `combined` |
| File versions across servers, rule explanations, in-place conflict resolution (PG3) | `/shares/{id}#files` (vectors per server, compare), `#conflicts` "Why?" + Keep winner/copy/both, `#versions` "Why … was retained"; `GET /api/v1/shares/{id}/files` |
| Edge cache state in route tests, purge dry run (PG4) | `/zones#test` final-response X-Cache badge + "Edge cache · this session" tally (Send again); `/delivery#origins` "Preview purge" (`POST /api/v1/services/{id}/purges?dry_run=1`) |
| Rollout stage preview before start, live stage cuts (PG5) | Edit service dialog → "Staged rollout" → "Which servers land in each stage" (`POST /api/v1/drafts/{id}/rollout/preview`); `/delivery#rollouts` "Rollout stages and server states" |
| Placement what-if and site distribution (PG6) | `/shares/{id}#placement` "What-if: storage" (copies per zone, zones, hypothetical servers, "Review & apply…"), "Site distribution" map; `POST /api/v1/shares/{id}/placement/whatif` |
| Per-server catch-up after reconnects (PG7) | `/shares/{id}#catchup` table + details, server detail "Catch‑up" card; `GET /api/v1/shares/{id}/catchup`, `GET /api/v1/nodes/{id}/catchup` |
| Heartbeat alerts | `/alerts`, `/automation#settings` |

## Settings: console, API and MCP (card ST4)

Every setting is changeable through the API and MCP, not only the console.
`internal/mcpmodules/parity_test.go` is the contract: it scans every
settings route registered under `internal/` and fails when one has no MCP
tool (or a console-only reason), when a settings catalog key has no
document the settings tools edit, or when a configuration-file key is
file-only (not a settings seed, not API-managed, not bootstrap).

| Settings | Console | API | MCP |
| --- | --- | --- | --- |
| Cluster runtime settings (origins, cloud, remote enrollment, ACME, SMTP, MCP: ST1/ST2) | `/settings/<section>` (`console`, `smtp`, `mcp`, `origins`, `acme`, `cloud`, `remote`; history `/settings/history`, delivery `/settings/delivery`) | `/api/v1/settings/{catalog,cluster,cluster/validate,cluster/rollback}` | `eridian_settings_get`/`_validate`/`_set`/`_history`/`_rollback` (document `cluster`) |
| Node defaults (ST3) | `/settings/{edge,node,listeners}` cluster and group defaults | `/api/v1/settings/node[/validate,/history,/rollback]` | `eridian_settings_*` document `node_defaults`, rollback supported (API + MCP; no console history view yet) |
| Group and server node settings (42b, ST3) | Sites and groups → "Agent defaults"; server detail "Agent settings" | `/api/v1/{groups,nodes}/{id}/agent-settings[/validate,/history,/rollback]`, `/api/v1/agent-settings` | document `group` (`group_id`) / `server` (`node_id`); rollback supported (API + MCP; no console history view yet) |
| Transport | `/protocols` | `/api/v1/transport[/validate,/rollback]` | document `transport`, rollback supported |
| Alert and automation limits | `/automation#settings` | `/api/v1/ops/settings[/history,/rollback]` | document `ops` (dotted keys, e.g. `heartbeat.overdue_seconds`), rollback supported (API + MCP; no console history view yet) |
| Link policies | `/network#policies` | `/api/v1/link-policies` | `eridian_link_policies`, `eridian_link_policy_change` |
| Certificates, ACME status | Domains | `/api/v1/certificates[/acme]`, `/{id}/renew`, `/{id}/rollback` | `eridian_certificates`, `eridian_certificate_change` |
| Remote targets and enrollments | `/servers#enrollment` | `/api/v1/remote-targets`, `/api/v1/remote-enrollments` | `eridian_remote_enrollments`, `eridian_remote_enrollment_change`; targets themselves: setting `remote.targets` |
| Stored credentials, file credentials, origin credentials | Settings → Credentials; Delivery → Origins | `/api/v1/credentials[/test,/{id}/rotate]`, `/api/v1/settings/file-credentials[/import]`, `/api/v1/origin-credentials[/stored,/import]` | `eridian_credentials` (read), `eridian_credential_change` (create, rotate, test with write-only `secret_data`; delete; `import_file`, `import_origin`), `eridian_origin_credentials` |
| Controller listen addresses (ST5): API listener, node listener, public URL, node URL; trial with automatic revert | Settings → Listen addresses (`/settings/listen`; `/settings#listen` redirects) | `/api/v1/settings/listen[/validate,/confirm,/revert]` | `eridian_listen`, `eridian_listen_change` (an API listener change is confirmed from the new address, normally the console; a new public URL only from the console opened and signed in on it) |
| Server reachability (PD1): who dials (`node_dials` / `controller_dials`), LAN/public addresses per port (guessed ones flagged), controller URLs per server or group, controller-dialed enrollment, reach mode + last heartbeat per direction in health/telemetry | server detail "Reachability"; Sites and groups → "Reachability" (group mode + controller URLs, review dialog); server list "Control" column + More filters → "Control connection"; Add server → "Controller dials the server" | `/api/v1/reach`, `/api/v1/{nodes,groups}/{id}/reach`, `/api/v1/reach/enrollments[/{id}]`, `/api/v1/fleet?reach=`, node health `reach_mode`/`last_*_dialed_at`, telemetry `reach` | `eridian_reach`, `eridian_reach_change`, `eridian_reach_enrollments`, `eridian_reach_enrollment_change` |
| Peer links and edge exposure (PD3): which way replication and lookup reads connect per peer (direct / reversed / no path, why), server on the private network or not, edge exposure per server, group and site, placement/what-if warnings for members with no path | server detail "Reachability" (Network, Edge exposure, Peer links table, editor exposure select); Sites and groups → site exposure select + "Internal" badge, group "Reachability" exposure; share Placement and What-if warnings | `/api/v1/{nodes,groups}/{id}/reach` (`exposure`, `on_lan`, `peer_links`), `/api/v1/sites[/{id}]` (`exposure`), share placement `link_warnings` | `eridian_reach`, `eridian_reach_change` (`exposure`), `eridian_site_exposure`, `eridian_share_placement[_whatif]` |
| Node listeners (ST5): `listen.agent`, `listen.lookup[_tls]`, `listen.edge[_tls,_quic]`, `listen.trial_seconds` | server detail "Node settings" → Listeners; Settings → node defaults | node settings documents | `eridian_settings_set` (document `server`, `group`, `node_defaults`) |
| Cloud settings and account allow-lists/options | `/accounts#cloud` | `/api/v1/cloud-settings`, `/api/v1/cloud-accounts/{id}/settings`, `/api/v1/credentials/{id}/options` | `eridian_cloud_settings`, `eridian_cloud_account_settings`, `eridian_cloud_account_options` |

Secret writes (card "ST4 gap: MCP create/rotate"): creating, rotating,
testing and importing credentials (`POST /api/v1/credentials[/test]`,
`/{id}/rotate`, `/api/v1/settings/file-credentials/import`,
`/api/v1/origin-credentials/import`) and settings keys marked re-auth (trust
anchors, `smtp.password`, `mcp.*` switches, `remote.targets`,
`remote.package_dir`, `*.ca_pem`) need a fresh password (+MFA) in the
console. API credentials and MCP clients send no password: they need the
grant `credentials.secret_write` (never a default; issuing it already took
the owner's password and MFA code), recorded as factor
`grant:credentials.secret_write` in the audit events. Over MCP the secret is
the write-only `secret_data` input (`mcpserver.ToolSpec.SecretInputs`):
never logged, shown in previews as field names only, and any result or
error that would repeat it is withheld. No settings route is console-only
now.

Integration audit (card ST6): `web/src` has no remaining "edit the
configuration file and restart" instruction for a setting; the node-listener
notices on Add server and the setup wizard now link to Settings › Listen
addresses. What still names a file is intentional: the listen break-glass
override (`listen_override` + restart, documented as the recovery path), the
systemd `ReadWritePaths` hint for share folders outside `/srv/eridian` (unit
sandbox, not an Eridian setting) and the file seed / imported / shadowed
notes. Settings › File credentials shows an empty state instead of a dead
link when no secret is read from files.

Keyboard: Ctrl+K opens search (for example "create share" + Enter focuses the
Create share heading). Deep links focus their target (`#activity`,
`#enrollment`, a focused service row).

Two consoles on 127.0.0.1 with different ports share cookies (cookies ignore
ports); use one console tab per host when testing.
