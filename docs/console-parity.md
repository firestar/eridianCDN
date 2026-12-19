# Console parity with previews/meridian-zones.html (card 42)

The preview is a simulation; the console (`web/`, embedded from
`internal/console/dist`) runs against the real controller API. This table maps
each preview workflow to its console location. Previews are unchanged.

| Preview workflow | Console location | State |
| --- | --- | --- |
| Overview metrics, attention entries | `/overview` Fleet activity, Site summaries, link summaries | Present |
| Overview "Add server", "+ Create share" | `/overview` quick actions → `/servers#enrollment`, `/shares#create` | Added (card 42) |
| Overview "Recent activity" + "View audit log" | `/overview` Recent activity (audit.read) → subject links, `/operations#audit` | Added (card 42) |
| Delivery services, create, edit draft, stage, publish, discard, roll back | `/delivery#services`, `#rollouts` | Present |
| Delivery "Trace" per service | Service row "Test a URL" → `/delivery?zone=…#test` | Added (card 42) |
| Delivery "Zone routing" per service | Service row "Zones (n)" → `/delivery?service=…#zones` (filtered) | Added (card 42) |
| Delivery "Purge" | `/delivery#origins` (proxy services; share services are not cached) | Present |
| `go('Delivery',{service})` from servers/shares/audit | `/delivery?service=…#services` focuses and highlights the row | Added (card 42); old `/delivery/services/{id}` link fixed |
| Zones page: Test URL | `/delivery#test` | Present (moved under Delivery) |
| Zones page: Zone routing (lookups, strategy, fallback) | `/delivery#zones`, searchable service filter | Present + filter added |
| Zones page: File placement | `/shares/{id}#placement` | Present (moved under Shares) |
| Zones "Simulate loss / Restore server" | Route test failure scenarios (edge_offline, site_unavailable, lookup_offline), labelled as test-only | Simulation kept separate |
| Provisioning, cloud accounts | `/provisioning`, `/accounts#cloud` | Present |
| Servers inventory, filters, pagination, bulk actions, revoke, enrollment both directions | `/servers#inventory`, `#enrollment`, `#sites` | Present |
| Server "View peer links" | Server detail "Peer links" → `/network?node=…#links` | Added (card 42) |
| Server/Group "Edit settings" (per-transfer cap, report interval, scan interval) | Server detail "Agent settings" panel; Sites and groups → "Agent defaults"; `/api/v1/{groups,nodes}/{id}/agent-settings` | Added (card 42b); defaults group selectable because servers can be in several groups |
| Shares list, create, pause, policy, versions/conflicts, assign servers, per-member path | `/shares`, `/shares/{id}` tabs | Present |
| Share "Published paths" | Share detail "Published paths" panel + audit history | Added (card 42) |
| Share "Bulk edit paths" (existing members) | `/shares/{id}#members`: select members → "Change folders" (per-OS template with `{server}`/`{site}`, preview, one If-Match PUT per member, failures listed and kept selected) | Added (card 42d) |
| Share "Network" filter | Share detail "Network links" → `/network?share=…#links` (links between two members; `GET /api/v1/telemetry/links?share=`) | Added (card 42c) |
| Network sites/links, direction, reverse | `/network#sites`, `#links` | Present |
| Network "Add/Edit link" policy (forward/reverse cap, slow threshold, max attempts, remove) | `/network#links` "Add link policy", link detail "Link policy" panel, `/network#policies`; `/api/v1/link-policies`, enforced by agents | Added (card 42c); "Desired link" enabled/disabled included. Route policy/relay, address preference and scheduling priority not ported (no relay or priority scheduler in production) |
| Network "Test fault", replay | none | Simulation only; not ported to production |
| Protocols GossipSub peers, Dial peer | `/protocols` transport settings with validation and rollback | Different design (no GossipSub in production) |
| Operations rollout retry/rollback, audit | `/operations#jobs`, `#audit` | Present |
| Automation rules, pause, approvals | `/automation` | Present |
| Accounts customers, team, my account | `/accounts`, `/me` | Present |
| Heartbeat alerts | `/alerts`, `/automation#settings` | Present |

## Verification (2026-12-18)

- `npm --prefix web test` 88 passed; `npm --prefix web run build` ok; `go test ./internal/console/ ./internal/roles/controller/` ok.
- Desktop 1280×720 and phone 375×812 browser journeys against isolated fixtures
  (`go run ./tools/fleetfixture -n 500` and `go run ./tools/routefixture -publish`):
  overview quick actions and recent activity; share → Published paths → service
  row focus; service → zones filter; service → Test a URL → real lookup HTTP 307
  trace; server → Peer links; 500-server inventory pagination (10 pages), share
  members (298) and links pagination.
- Keyboard: Ctrl+K search "create share" + Enter focuses the Create share heading;
  deep links focus their target (`#activity`, `#enrollment`, focused service row).
- Note: two fixtures on 127.0.0.1 share cookies (cookies ignore ports); use one
  console tab per host when testing.
