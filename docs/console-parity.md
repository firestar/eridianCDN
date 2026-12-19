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
| Jump to a service from servers, shares or audit | `/delivery?service=…#services` opens the service page |
| Test a URL | `/zones#test` (`/delivery#test` redirects) |
| Zone routing (lookups, strategy, fallback) | `/zones#zones`, searchable service filter, Edit dialog with review (`/delivery#zones` redirects) |
| File placement | `/zones#placement` shows one share's placement inline (`?share=…`), "Open share" → `/shares/{id}#placement` |
| Failure simulation (edge_offline, site_unavailable, lookup_offline) | Route test scenarios, labelled test-only |
| Cloud provisioning, cloud accounts | `/provisioning`, `/accounts#cloud` |
| Servers inventory, filters, pagination, bulk actions, revoke, enrollment both directions | `/servers#inventory`, `#enrollment`, `#sites` |
| Server peer links | Server detail "Peer links" → `/network?node=…#links` |
| Server and group settings (per-transfer cap, report interval, scan interval) | Server detail "Agent settings" panel; Sites and groups → "Agent defaults"; `/api/v1/{groups,nodes}/{id}/agent-settings`. The defaults group is selectable because servers can be in several groups |
| Shares: list, create, pause, policy, versions/conflicts, assign servers, per-member path | `/shares`, `/shares/{id}` tabs |
| Share published paths | Share detail "Published paths" panel + audit history |
| Bulk edit member folders | `/shares/{id}#members`: select members → "Change folders" (per-OS template with `{server}`/`{site}`, preview, one If-Match PUT per member, failures listed and kept selected) |
| Share network filter | Share detail "Network links" → `/network?share=…#links` (links between two members; `GET /api/v1/telemetry/links?share=`) |
| Network sites and links, direction, reverse | `/network#sites`, `#links` |
| Link policy (forward/reverse cap, slow threshold, max attempts, remove) | `/network#links` "Add link policy", link detail "Link policy" panel, `/network#policies`; `/api/v1/link-policies`, enforced by agents. A link can be desired enabled/disabled. Relay, address preference and scheduling priority do not exist |
| Transport settings | `/protocols` with validation and rollback |
| Rollout retry/rollback, audit | `/operations#jobs`, `#audit` |
| Automation rules, pause, approvals | `/automation` |
| Customers, team, my account | `/accounts`, `/me` |
| Heartbeat alerts | `/alerts`, `/automation#settings` |

Keyboard: Ctrl+K opens search (for example "create share" + Enter focuses the
Create share heading). Deep links focus their target (`#activity`,
`#enrollment`, a focused service row).

Two consoles on 127.0.0.1 with different ports share cookies (cookies ignore
ports); use one console tab per host when testing.
