# Console design gaps

Audit of the shipped management console against the approved design.
Read-only audit, 2026-12-19.

- **Design (source of truth):** `previews/eridian-zones.html` (graphite dark
  theme, "Open 500-server demo", first-install wizard, Add server flow).
- **Console audited:** the build embedded in the binary
  (`internal/console/dist`), served by `tools/fleetfixture`
  (500 servers, 300 online, `127.0.0.47:7480`) and `tools/routefixture -publish`
  (`127.0.0.6:7490`, for Delivery / Zones / Test a URL with data).
- **Screenshots:** `dist/design-audit/` (git-ignored), 1440×900 unless noted,
  `<area>-design.png` / `<area>-console.png`. Index at the end.
- Feature locations: `docs/console-parity.md`. This document is about look,
  structure and data shown, not about which workflows exist.

## Read this first

1. **The source tree moved during the audit.** `web/src/styles.css` was
   2,065 lines when the audit started and 3,000 lines when it ended. The new
   part adds a full token set lifted from the preview and a shared component
   layer in `web/src/ui/` (`PageHeader`, `Card`, `Kpi`/`KpiBand`, `RankedBars`,
   `StatLine`, `EventRow`/`EventStream`, `StatusBadge`, `StatusDot`,
   `Segmented`, `DataTable`, `PerformanceChart`). Only `pages.tsx` imports it
   so far (`PageHeader`). None of it is in the embedded build that was
   captured. Section "Shared design-system gaps" says what that layer already
   covers and what it still lacks; the per-area tables describe the shipped
   build.
2. **Fixture data differs from the preview data.** The fleet fixture has no
   services, zones, customers, cloud accounts or automation rules, so those
   console screenshots show empty states; Delivery, Zones and Test a URL were
   also captured on the route fixture, which has one service and one zone.
3. **Preview-only elements are not gaps:** the "Simulation" badge, the
   simulation speed selector, "Rerun setup", the "Simulated fault / Test a
   link" panels and the "Simulate rollout" selector exist only because the
   preview has no backend.
4. **The console has things the design lacks** and they should stay:
   Ctrl+K search, notification inbox bell, sign-out, connection banner, far
   more inventory filters, link policies, Origins / Domains / Rollouts tabs,
   API credentials, permission lists, audit links.

## Biggest gaps, one line each

| Area | Biggest gap |
| --- | --- |
| Shell | No cluster scope line, no MANAGE / OPERATE groups, no user block in the rail foot, active nav has no left bar; header is a search box instead of cluster name + live state + UTC clock |
| Overview | Eight small separate charts and a raw list of ~100 API schema names instead of one Performance card, Busiest sites, KPI band, Needs attention and Share activity |
| Delivery | Page opens on a long "Publish a service" form; the service list is below it and has no ready count, RPS or Purge |
| Zones | No per-site routing table (zone, hostname, lookups, strategy, fallback, ready replicas) and no single-point-of-failure warning line; create form first |
| Test a URL | Result is a definition list in a left-aligned half-width form, not the numbered full-width step cards |
| Provisioning | No provider cards (AWS / Azure / Google Cloud with regions, servers, Provision button); panels are half width |
| Servers | Outlined pill badges, 36 px controls and an 11-filter block push the table down; no pagination header, no "Add server" / "Group settings" in the page head |
| Server detail | Nine equal small panels; no Management connection card, no CDN delivery card with per-service state rows, no CPU / RAM / disk row |
| Add server | No three-way choice cards (Incoming / Outgoing / Cloud) and no 4-step stepper; two forms side by side |
| Shares | Create form above the list; no "Now" transfer rate column, no Manage button |
| Share detail | Tabs split what the design shows on one page (Published paths, Sync policy, Versions, Members table) |
| Placement | Close to the design; storage cost has no price, title row and "Edit policy" primary action missing |
| Network | No world map with route arcs, no Routes / Topics / Transfers / Health tabs; opens on a 14×14 matrix |
| Protocols | Design shows GossipSub + Dial peer; product has HTTP/mTLS transport knobs (intended; only styling gaps) |
| Operations | No "Desired configuration · rN" summary card with Retry reachable, no Pending servers / Rollout history split |
| Automation | No rule rows with Preview matches / Edit / Disable / Delete in one card; empty state only (fixture) |
| Accounts | Customers are not cards with owned services, linked shares and usage vs quota; team table lacks last-active and inline actions; My account is not a tab |
| Alerts | Design: heartbeat settings card + compact notification rows with chevrons. Console: three tabs, large bordered notification cards |
| Setup wizard | In-shell vertical checklist instead of a centred full-screen card with a 5-segment progress bar and radial-gradient background |

## Shared design-system gaps

Values below are read from the `<style>` block of
`previews/eridian-zones.html` (lines 2–68). "Shipped" is the embedded build;
"In source" is the uncommitted `web/src` state at the end of the audit.

### Tokens

| Token | Design value | Shipped build | In source now |
| --- | --- | --- | --- |
| Page background | `#121417` | same | same |
| Rail background | `#17191d` | `#16181c` | `--rail: #17191d` |
| Header background | `#191b1f`, opaque | `rgba(18,20,23,.94)` + blur | `--header: #191b1f` |
| Card | `#1c1f24`, border `#33373f`, radius 7px, shadow `0 1px 2px #0002` | same colours, no shadow | `--shadow-card` added |
| Card inside card | `#171a1f` | `#22262c` (`--panel-2`) | `--panel-inset: #171a1f` |
| Table head | `#24282e` | panel colour | `--panel-2: #24282e` |
| Row hover / selected | `#242931` / `#21324b` | none | `--row-hover`, `--row-selected` |
| Control | bg `#282c33`, border `#454b56`, radius 5px, padding `7px 11px`, 13px | same colours, 14px, `min-height: 36px`, padding `7px 12px` | `--pad-control: 7px 11px`, `--fs-control: 13px` |
| Control hover | bg `#343a44`, border `#626d7c`, text white | bg `#293546`, border + text `#8dbaff` | `--control-hover*` |
| Input | bg `#16191d`, placeholder `#959eac`, focus border `#729fea` | bg same; no focus border colour | `--input`, `--faint`, `--accent-line` |
| Primary button | solid `#2964d9`, border `#4078e4`, white 600; hover `#336fe8` / `#7aa9ff` | tinted dark blue with accent border | `--blue*` |
| Danger button | bg `#332225`, border `#774443`, text `#ff948e`; hover `#572b30` | transparent with red border | `--danger-*` |
| Link / accent | `#8dbaff`; link buttons have no underline until hover | underlined links everywhere | `--accent` |
| Focus ring | `2px solid #94beff`, offset 2px | `#8dbaff`; also drawn around the page `h1`/`h2` after navigation (visible box in `accounts-team-console.png`, `add-server-console.png`) | `--focus: #94beff` |
| Status text | good `#77d6aa`, warn `#f7c472`, bad `#ff948e` | same | same |
| Badge | filled, no border: neutral `#30353d`, good `#19372d`, warn `#40331f`, bad `#412526`; 12px / 550; radius 4px; padding `3px 8px` | outlined pill (rounded, 1px coloured border, transparent) | `--good-bg`, `--warn-bg`, `--bad-bg`, `--badge-bg` |
| Bars / meters | track `#323840` 4px radius 4px, fill `#649df5`, `transition: width .65s ease` | 8px bar, lighter fill | `--bar`, `--bar-track` |
| Dialog | bg `#1c1f24`, border `#4a505b`, radius 8px, width `min(630px,95vw)`, shadow `0 24px 90px #0009`, backdrop `#050608bf` | `.dialog` exists, used only for bulk actions and link policy | `--shadow-dialog`, `--backdrop` |
| Toast | bg `#26354a`, border `#485f81`, radius 9px, shadow `0 8px 32px #0006`, bottom-right, 3.4 s | none (inline notices) | no component |
| Scrollbar | `scrollbar-color: #555c67 #191c20`, thin in tables | same | same |

### Typography

| Element | Design | Shipped |
| --- | --- | --- |
| Body | `14px/1.45 Inter, "Segoe UI", system-ui, sans-serif`, tabular numbers | same |
| h1 | 26px, weight 620, letter-spacing −0.65px (23px ≤ 680px) | 22px, 600, −0.01em |
| h2 | 16px, 620, −0.2px | 15px, 600 |
| h3 | 15px, 600 | 13–14px |
| Page summary line under h1 | none (a back link `← Previous` sits above h1 instead) | muted sentence under every h1 |
| Eyebrow / table head | 600 `10.5px`, uppercase, letter-spacing 0.8px, `#b6bfcc` (nav eyebrow 10px, 1.45px, `#959eaa`) | table heads are 13px bold sentence case, no uppercase |
| Table cell | 13px, padding `9px 14px` | 14px, taller rows (two-line cells, wrapped badges) |
| Field label | 13px, muted `#abb2be`, normal weight | 14px bold white |
| KPI value | 27px, 610, −0.65px; label 13px `#c6cdd7` 500; sub 12px muted | 20px in separate bordered tiles |
| Mono | `ui-monospace, monospace` 13px | 12px |

### Layout

| Item | Design | Shipped |
| --- | --- | --- |
| Rail | fixed, 216px, padding `0 12px 15px`; brand row 55px high, 19px / 680 | 224px, padding `14px 10px`; brand 17px |
| Header | padding `13px 3.4%`, 13px text | 56px bar, padding `0 24px` |
| Main | `max-width: 1650px`, padding `24px 3.4% 60px`, centred | padding 24px, no max width |
| Page head | h1 left, actions right on one row (`#heading.row`, margin-bottom 21px) | h1, summary, then actions on their own row |
| Grids | `.grid` 2 equal columns, `.home` `1.45fr / minmax(300px,1fr)`, gap 16–18px | `.grid` auto-fit ~380px columns; single panels stay ~640px wide and leave half the page empty (`provisioning-console.png`, `delivery-console.png`, `zones-console.png`) |
| Breakpoints | 1150px (2-col KPIs, 1-col home), 900px (rail hidden, nav becomes a `<select>` in the header), 680px (1-col grid, tighter padding, 36px controls) | 760px drawer |
| Short viewports | `@media (max-height: 850px)`: nav padding-block 6px, eyebrow margins `12px 5px` | none |
| Reduced motion | animations off under `prefers-reduced-motion` | n/a (no animation) |

### Components

| Component | Design | Shipped build | In `web/src/ui` now |
| --- | --- | --- | --- |
| Nav item | 14px / 480, `#c4cad4`, padding `9px 12px`, gap 11px, radius 5px; hover `#25292f`; active bg `#223453`, `box-shadow: inset 3px 0 #669aff`, text `#e0ecff` 600, icon `#90baff` | muted text, active = accent text on `#293546`, no bar | CSS only (`--nav-*`) |
| Nav groups | eyebrows MANAGE (Delivery … Protocols) and OPERATE (Operations … Alerts) | flat list | CSS `.eyebrow` only |
| Rail foot | user name (link to My account), role line, top border `#33373f` | "My account" nav link | CSS `.rail-user`, `.rail-role` only |
| Header scope | **cluster name** bold + `/ N servers · M sites` muted; right: live dot + state + `HH:MM:SS UTC` mono clock | search box, "Connected · version", bell, sign-out icon | CSS `.cluster-name`, `.cluster-scope`, `.utc-clock` only |
| Card with header | title row with right-aligned actions, optional flush table body | `.panel` with `h2` and free content | `Card` |
| KPI band | one bordered band, 4 cells divided by 1px lines, each cell a button that navigates | separate small tiles | `Kpi`, `KpiBand` |
| Performance chart | card with 15m / 1h / 24h segmented control, 4 metric tabs showing live values (active tab bottom border), one area chart with y grid labels, UTC x labels, end dot, hover tooltip | 8 mini charts with "Table" disclosure | `PerformanceChart`, `Segmented` |
| Ranked bars | name + value + 4px bar, sorted | none | `RankedBars`, `StatLine` |
| Event row | mono time, status dot, bold title, muted detail | list of links | `EventRow`, `EventStream` |
| Entry row (list button) | full-width row, 8px dot, bold title, 12.5px sub line, chevron `›` right; padding `13px 18px`; top border between rows | none | **missing** |
| Status badge / dot | filled badge, 8px dot | outlined pills | `StatusBadge`, `StatusDot` |
| Data table | uppercase head on `#24282e`, 13px cells, row hover, selected row tint, first column bold accent link without underline | `.table` | `DataTable` |
| Tabs | `gap: 20px`, weight 550, padding `9px 3px`, 2px bottom border; active `#a8caff` / `#79aaff`; at ≤ 620px a 2-column grid of filled buttons | similar underline tabs, wider padding, normal weight | CSS `.tabs` restyle only |
| Modal dialog | title row + Close, body, footer Cancel / primary; errors inside the dialog | forms are inline panels on the page | **missing** (only bulk-action and link-policy dialogs) |
| Review step | every change opens a "Review … → Confirm" dialog | inline confirm blocks | **missing** |
| Toast | status toast after an action | inline notices | **missing** |
| Choice cards | `.joinChoice`: padding 21px, eyebrow `#94bdff`, title 17px, description 13px / 1.6; 3 columns (2 in the wizard) | `.choice` radio rows in setup only | **missing** |
| Stepper | `.joinSteps`: 4 segments, `border-top: 3px solid #3a414b`, current `#699df6` + accent text; wizard: 5 segments, done = green | vertical numbered checklist | **missing** |
| Cost / quota meter | label + value row over a 4px bar | `.meter` 8px | **missing** as a component |
| World map | dotted-continent SVG, site labels, arcs coloured by state, animated dash flow (`stroke-dasharray: 5 39`, 2 s linear), legend | none | **missing** |
| Empty state | plain sentence inside the card ("No jobs yet. Choose a provider to add servers.") | dashed-border box with bold title | restyled in CSS |
| Brand mark | 26px globe outline, stroke `#82afff` | orange ring with three coloured dots (Eridian site mark) | unchanged — confirm which is wanted |

### Interactions and motion

| Design | Shipped |
| --- | --- |
| Live header: pulsing state dot (`cdnSignal` 2 s, `box-shadow` 0 → 5px), ticking UTC clock | static "Connected" dot |
| Numbers and bars update in place every tick; bar width transitions 0.65 s | charts refetch every few seconds, no transition |
| KPI cells and entry rows are buttons that navigate to the filtered view | only "Links affected" is a link |
| Back link above h1 remembers the previous view (`← Servers`) | fixed back link on detail pages only |
| Create / edit in dialogs or dedicated full pages reached from a primary button | create forms permanently open at the top of list pages |
| Selected table rows tint `#21324b` (`tr:has(input:checked)`) | no tint |

## Per-area gaps

"API" column: **yes** = the controller already returns it (file cited),
**partial** = derivable with extra calls, **no** = needs a backend field.

### Shell — `shell-*.png`, `shell-390-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Cluster scope in header | "Production / 500 servers · 13 sites" | absent | yes — `Cluster.name` via `api.wizard()` (`web/src/api/types.ts` `SetupWizard.cluster`), counts from `FleetPage.total` and `api.sites()` |
| Live state + UTC clock | right side of header | "Connected · 0.0.0-dev" | yes — `useConnection` health; clock is client-side |
| Nav groups MANAGE / OPERATE | eyebrow labels | flat | n/a (`web/src/nav.ts` has no group field) |
| Zones nav item | top-level "Zones" (File placement / Zone routing / Test URL) | folded into Delivery tabs and share Placement tab (decision recorded in `docs/console-parity.md`) | n/a — confirm the split stays |
| Active nav style | filled `#223453` + 3px left bar, white-blue bold text | accent text on tint | n/a |
| User block | name link + role in rail foot | "My account" link; sign-out icon in header | yes — `Session.user.display_name`, `.role` |
| Mobile nav (390) | header rows: cluster + badge + section `<select>`; no drawer | hamburger drawer, brand in header | n/a |
| Page head | h1 with actions on the same row, back link above | h1 + summary sentence + actions row | n/a |
| Search, inbox, sign-out | not in design | present | keep; needs a designed place in the new header |

### Overview — `overview-*.png`, `overview-lower-*.png`, `overview-390-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Title | "Cluster overview", actions right ("Add server", "+ Create share" primary) | "Overview" + summary, buttons below | n/a |
| CDN delivery strip | "4 published routes · 484 serving edges · 0 drained" + Manage routes / Provision servers | absent | yes — services list (`delivery/api.ts`), `FleetCounts.active` / `.draining` (`api/types.ts`) |
| Performance card | one chart, 15m / 1h / 24h, tabs RPS / Egress / Cache hit / p95 latency | 8 mini charts, ranges 1h / 6h / 24h | partial — `FleetTelemetry.points` (`network/api.ts`) gives requests, bytes, cache hits/misses, **mean** latency. **No p95**, **no 15-minute range** (bucket is 5 min, minimum range 1h) |
| Busiest sites | top-5 ranked bars + Origin misses + Replication rate | 13-row "Site summaries" table with 10 numeric columns | yes — `FleetTelemetry.sites[]` (`requests`, `cache_misses`, `replicated_bytes`) |
| CDN events | time · dot · event · site metrics, "Show history" | absent | partial — alerts (`ops/api.ts`) and audit events exist; **no latency-incident event with site metrics** |
| KPI band | Servers online 484/500 (offline · unknown), Shares 6 (conflicts · paused), Degraded links 8 (stalled), Pending updates 4 (target rN) | tiles: Nodes reporting, Requests, Egress, Error rate, Cache hit ratio, Replicated, Links affected | yes — `FleetCounts` online/offline/unknown; shares list; `FleetTelemetry.link_states`; pending = `Transport.counts.pending` (`network/api.ts`). Share conflict count needs one call per share (`ShareConflicts`) — **no fleet-wide conflict count** |
| Needs attention | issue rows grouped by site ("Cape Town · 12 offline — 6 shares affected") with badge "5 issues" | absent | partial — offline per site from `GET /api/v1/fleet?site=&connectivity=`; **no "shares affected" aggregate** |
| Share activity | per share: members + live MB/s badge or Conflict | absent | partial — members yes; **no per-share transfer rate** |
| Configuration card | "4 servers pending revision r18" + Group settings / Review rollout | absent | yes — `Transport.current.revision`, `.counts` |
| Recent activity | entry rows with chevron | link list (present) | yes |
| Controller status | not on overview | panel listing version, commit, Go version and ~100 `eridian.*/v1` schema chips | move to a diagnostics view |
| Density | first screen: delivery strip, chart, top sites, events, KPIs | first screen: tiles + 6 of 8 charts | n/a |

### Delivery · services — `delivery-*.png`, `delivery-create-design.png`, `delivery-services-console.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Landing | "CDN services · 4" list; buttons Zone routing / Add capacity / + Create service | tabs, explanatory paragraph, then "Publish a service" form; list at the bottom | n/a |
| Service row | URL as accent link; "Enabled · r1 · Redirect · Share"; right: "249/500 ready", "32,665 RPS", Trace, Purge | name, rev, domain, origin line; buttons Zones / Test a URL / Targets / Change… / Unpublish | ready count yes — `ServiceResolution.serving` and `targets.length` (one call per service). **RPS per service: no** (telemetry has no service dimension; `CustomerUsage.services` has period totals only) |
| Purge on the row | yes | only under Origins, proxy services | yes (`CachePurgeRequest`) |
| Create service | full page "Create service · r1 — Unpublished until confirmation", two cards (Route & transport, Origin & cache) + Placement; actions All services / Discard / Stage rollout | inline fieldsets in a half-width panel | yes for listener, TLS certificate, HTTP/2, HTTP/3 (`ServiceTLS`), cache TTL (`CachePolicy`), targets. **Response headers: no field.** "Fallback type" maps only loosely to proxy endpoints |
| Enabled flag | checkbox | publish / unpublish | n/a |

### Zones · routing — `zones-design.png`, `zones-console.png`, `zones-console-empty.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Service selector bar | select + "View share" / "View service" links | searchable filter | yes |
| Summary card | "Zone routing · <url>" + badge "HTTP 307 · Path preserved" + warn line "1 zone with fewer than two healthy lookup servers · Single point of failure" | paragraph of help text; "Redundancy" button per zone | yes — lookup hosts per zone + node health |
| Zone table | one row per site: code + city, hostname, lookup servers + "Auto" / "No lookup" badge, strategy, fallback, ready replicas, Edit | one card row per created zone | hostname, lookups, strategy, fallback yes (`ZoneRoute`). **Ready replicas per zone: partial** (resolve + placement). **City name: no** (`Site` has `name`, `description` only). **"Auto" lookup assignment: no** (lookups are explicit) |
| Create | Edit dialog per row | permanent "Route a service through a zone" form above the list | n/a |

### Test a URL — `route-test-design.png`, `route-test-console.png` (1440×1500)

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Input | full-width card "URL tester": Request URL field, then Zone / File (search + select) / Failure scenario / Run test in one row | half-width two-column form with Lookup host and Method added | yes |
| Result | numbered cards "1 · Zone lookup", "2 · …", label left, **bold value right-aligned**, scenario badge | one "Result" panel, definition list left-aligned, candidate table | yes (`RouteTest`, `RouteTrace`) |
| Extra in console | — | candidate edge table with load, live refresh | keep |

### Provisioning / Cloud — `provisioning-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Provider cards | AWS / Azure / Google Cloud, each: connected accounts, "3 regions · 0 servers", full-width primary "Provision <provider>" | one empty state "No connected cloud account" | yes — accounts and catalog in `cloud/api.ts`; server count per provider is derivable from jobs |
| Head | "Cloud capacity" + "Manage accounts" link, "Add server" right | h1 + summary | n/a |
| Jobs | plain card "No jobs yet. Choose a provider to add servers." | panel with two filters and a counts sentence | yes |
| Width | full width, 3 columns | two half-width stacked panels | n/a |

### Servers · inventory — `servers-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Head | "500 of 500 servers" + Group settings / **Add server** primary | h1 + summary + tabs; count at right | n/a |
| Filters | one card, one row: Search, Site, Group, Status, Version, Share, Reset | 8 count chips + collapsible block with 11 filters in two rows | yes (more than the design) |
| Table head row | "Select servers to pause or resume replication" + "Page 1 of 25" + Next | hint bar; pager at the bottom | yes (`next_cursor`; total pages from `matching`) |
| Columns | Server, Status (one filled badge), Site, Group, OS, Version, Config ("r18", "r18 · Custom"), Shares | Server, State (2–3 outlined pills, wraps), Connectivity, Site, Groups, Platform, Version, Shares, Config ("In sync") | Config revision yes (`NodeHealth.applied_revision`). "Custom" yes via agent-settings overrides |
| Row height | ~46px, one line | 44–64px, badges wrap | n/a |
| Server name | bold accent, no underline | underlined link | n/a |

### Server detail — `server-detail-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Head | "← Servers" button, name, one status badge; Pause / Revoke right | back link, name, id line, 3 badges, 4 link chips | n/a |
| Management connection card | "Managed agent · Server → Eridian" + state badge | absent | partial — enrollment direction is known for remote enrollments (`RemoteEnrollment.node_id`); **not stored on the node** |
| CDN delivery card | per service: URL, "Redirect · Site · No folder", state badge (Serving / Missing share membership), Test; Drain server / Manage services | "Services" list lower on the page | yes — `api.nodeServices()` (`NodeServicePlacement.state`) |
| Site card | "San Francisco · SFO": Agent, Peer ID, CPU / RAM / disk used, Last heartbeat, Outbound transfers | Identity + Health definition lists | **CPU and RAM: no** (`NodePoint` has `disk_used_ratio` only). Outbound transfer rate: partial (link telemetry by node). Site city: no |
| Edge settings card | 3 rows with right-aligned values + "Inherited" badge | "Agent settings" with "Agent default · Agent default" | yes (`/api/v1/nodes/{id}/agent-settings`) |
| Layout | full-width cards then a 2-column grid | 3-column grid of 9 equal panels | n/a |

### Add server — `add-server-*.png`, `setup-server-incoming-design.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Entry | own page "Add server" from the primary button | "Enrollment" tab of Servers | n/a |
| Choice | 3 cards: INCOMING "Server → Eridian", OUTGOING "Eridian → Server", CLOUD "Provision new server" | two panels side by side, cloud not offered here | yes |
| Incoming | card with Draft badge, Hostname, OS, "One-use invitation" inner card, expiry select, Create invitation | Label, Lifetime, Create invitation, invitation list | yes (`createInvitation(label, expiresIn)`); **hostname / OS are not part of an invitation** |
| Outgoing | 4-step stepper (Connect, Configure, Approve, Status), form: Hostname, OS, Connection method, Agent port, Connect to agent | Target combobox (pre-configured targets only), name, attempts | **no** — targets come from controller config (`RemoteTarget`); ad-hoc hostname, port and method cannot be entered |
| Pending approvals banner | not in design | "83 servers awaiting identity approval" | keep |

### Shares · list — `shares-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Head | card "Share inventory · 6" with File placement / **Create share** primary | intro sentence, "Create share" form panel, then "Share list (4)" | n/a |
| Filters | search + state select inline, compact | two full-width labelled fields | n/a |
| Columns | Share, State (Active / Conflict filled), Members, Schedule, **Now** (MB/s), Manage button | Share, State pills, Placement, Members, Size, Repair, Schedule | **Now rate: no** per-share figure (only link telemetry filtered by share) |
| Below list | nothing | "Placement and repair" / "Conflicts and restore" help panels | n/a |

### Share detail, members, conflicts — `share-detail-*.png`, `members-console.png`, `conflicts-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Head | "All shares" button, name, badges; File placement / Pause share / Network / Create share | back link, name, id, panel with badges + buttons + inline "Pause reason" input | n/a |
| Published paths | links to service URLs; Bulk edit paths / Delivery | present (empty in fixture) | yes |
| Sync policy card | one line "Continuous · 80 MB/s per transfer · 30 days retained", Exclusions, Edit policy (dialog) | Settings tab with three always-open form panels | yes (`SharePolicy`) |
| Versions card | conflicting file + version, "Resolve conflict" → dialog with one select | Conflicts tab: per-file rows with inline resolution, long version table | yes (`ShareConflicts`, `ShareVersions`) |
| Members | on the same page: search, live rate, table Server / Status / Role / Local folder / Edit / Remove; "Assign servers" primary | Members tab: "Add servers" form above the table; columns Server, Site, Role, Folder, State, Edit / Pause / Remove | yes; status is member state, design shows server online state (both available). Live rate: no |
| Single page vs tabs | one page | 4 tabs | n/a |

### Placement — `placement-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Head | share select, "Placement · Docs" + Hashed badge, Open share / **Edit policy** | inside share tab; policy edited under Settings | yes |
| Storage cost | Full replication "107.1 TB · $4,820/mo" bar, Current policy bar, "90% lower" | sizes and "27% less", one bar | sizes yes (`PlacementStatus.full_bytes`, `.planned_bytes`). **Price: no** |
| Repair & eviction | one card: "No repairs · 0 awaiting eviction" | "Repair progress" card with bar | yes |
| Zone table | Zone, State, Members, Available, Copies per file, Files served, Repairing, Surplus, Inspect | Site, State, Members, Available / eligible, Copies, Planned, Pending, Inspect | **Files served n/N per zone: no**; surplus per zone derivable from `PlacementNode.surplus` |
| Layout | 2 cards + full-width card + table | 3 equal cards + table (closest match of all areas) | n/a |

### Network — `network-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| View switch | buttons Routes / Topics / Transfers / Health / Matrix / Links; Add link primary; Protocols | tabs Sites / Links / Link policies | Topics: no (no pub/sub topics in the product). Transfers: partial (link bytes) |
| Scope filters | "All servers", "All shares", replay slider | filters inside Links | yes (`LinkQuery.node`, `.share`); **history replay: no** |
| Routes map | world map, "Outbound from <site>" select, arcs coloured by state, animated flow, legend, destination table | absent | link states yes (`net.siteLinks`). **Site coordinates: no** (`Site` has no location) |
| Matrix | one of six views | default view; cells are outlined pills | yes |
| "No site" row / column | n/a | shown as a site | n/a |

### Protocols — `protocols-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Content | GossipSub peers / heartbeat, Connectivity (discovery, relay, bootstrap), Dial peer | Peer transport knobs, validation, delivery of rN per server | product transport is HTTP/mTLS; GossipSub, relay and dial are **not product features** — not a gap to close |
| Head | "GossipSub · r18" + Rollout history button | "Peer transport · r0 (built-in defaults)" | yes (`Transport.history`) |
| Fields | 4 per row, muted labels, no hint text | 5 per row, bold labels, 2–3 line hints under every field | n/a |
| Primary action | "Review rollout" solid blue | "Validate change" grey | n/a |

### Operations — `operations-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Summary card | "Desired configuration · r18 — 4 ready to retry · 0 unreachable", Protocols / **Retry reachable** | absent | yes — `Transport.current.revision`, `.counts`, `.nodes[].state`; **bulk "retry reachable": no endpoint** (re-apply is per rollout / job) |
| Views | Pending (n) / Audit log buttons | Jobs / Audit log tabs | yes |
| Body | Pending servers (entry rows) + Rollout history (entry rows) side by side | job count tiles, filters, job table | pending servers yes; rollout history yes (`Transport.history`, service rollouts) |

### Automation — `automation-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Rules card | "Rules · Enabled" + Pause rules / **New rule**; rule row "High latency → Alert only — Fleet · 2 samples · 60s cooldown" + Preview matches / Edit / Disable / Delete | "Automation rules" + help paragraph + empty state (fixture has no rules) | yes (`ops/api.ts` rules, dry run, pause in settings) |
| Event log | card beside the rules | per-rule history | yes |
| Test a link | simulation panel | absent | preview-only |

### Accounts — `accounts-*.png`, `my-account-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Tabs | Customers / Team members / Cloud accounts / **My account** | first three; My account is a separate page in the rail foot | n/a |
| Customer card | name, email, state badge; "Owned services and domains" list; "Linked shares"; requests and GB vs quota; "Over quota · advisory" badge; Edit customer / Suspend delivery | empty in fixture; with data it is a table + detail | yes — `Customer.domains`, `.share_ids`, `.quota`, `.usage`, `api.services()` filtered by `customer_id` |
| Team table | Member (name, email, You), Role / Scope, **Status / Last active**, actions Manage / Permissions / Suspend / Revoke inline | Member, Role and scope, Status; actions on a detail page | **Last active: partial** — only via `api.userSessions(id)` `last_seen_at`, one call per user; no field on `User` |
| Team audit card | under the table | Invitations panel (half width) | yes (`userActivity`) |
| Cloud account card | name, "AWS · ca-1", Connected badge, "0 dependent servers · Last check", Check status / Disconnect; "Connect account" primary | summary line + two empty states (fixture) | yes (`cloud/api.ts`) |
| My account | 3 stacked full-width cards: profile line + Edit profile, MFA + Set up MFA, Sessions rows + Revoke | 3-column grid of 7 panels with always-open password form and permission list | yes |

### Alerts — `alerts-*.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Settings | "Heartbeat alerts" card: Delivery select, Heartbeat overdue seconds, Update alerts | under Automation → Settings and Alerts → Preferences | yes (`ops/api.ts` settings, preferences) |
| Notifications | compact entry rows: dot, server name, "Overdue heartbeat · Offline", chevron | large left-bordered cards with title, severity pill, raw detail text ("no heartbeat for 1m23s (threshold 60s, last 2026-12-19T16:59:00Z)"), two links and a button; ~5 per screen | yes |
| Inbox badge | none | "99+" pink badge on the bell | n/a |

### Setup wizard and sign-in — `setup-*.png`, `signin-console.png`

| Gap | Design | Console | API |
| --- | --- | --- | --- |
| Frame | no shell; centred card (≈520–780px) on `radial-gradient(ellipse at top,#1b2637 0,transparent 65%),#121417`; brand row above | inside the shell with rail and header | n/a |
| Progress | 5 horizontal segments: Cluster, Server, Share, Delivery, Review; "Step n of 5"; h1 29px | vertical list of 6 steps (Owner, Name, Join, Approve, Share, Finish) with strike-through for skipped | steps yes (`SetupWizard.steps`); **no Delivery step and no Review step** in `SetupStepId` |
| Step 1 | Cluster name + Admin email, "checks" card with green ticks (controller online, store writable, clock synchronized) | cluster name only | **preflight checks: no endpoint**; admin email is the owner account (earlier step) |
| Step 2 | Server source, Site, OS, Network, Available disk selects, "No new cloud spend" note, then Incoming / Outgoing choice cards | mode choice single host / invitation + commands | site assignment yes; source / network / disk are preview inputs |
| Buttons | Back left, **Continue** solid blue right | grey buttons | n/a |
| Sign-in | not in the preview | small card, brand as green text, no logo | n/a — follow the wizard frame |

## Data the API lacks

Needed for the design, not available from `api/v1` today:

1. p95 request latency (fleet and per site); only mean `latency_ms` exists.
2. Telemetry range shorter than 1h (design default is 15m) and finer than
   5-minute buckets.
3. Per-service request rate and egress (service row "RPS"); telemetry has no
   service dimension.
4. Per-share current transfer rate ("Now" column, Share activity, members
   header).
5. Site location (latitude / longitude) and city name for the network map and
   "SFO · San Francisco" labels.
6. Node CPU and memory use (server detail); only `disk_used_ratio`.
7. Fleet-wide open-conflict count per share (KPI "1 with conflicts") without
   one call per share.
8. "Shares affected" per site or per offline server (Needs attention rows).
9. Storage price per GB-month for the placement cost card.
10. Files served per zone (n of N) in placement status.
11. `last_active` on `User` (team table) — today only through per-user session
    lists.
12. Enrollment direction stored on the node ("Managed agent · Server →
    Eridian").
13. Custom response headers on a service.
14. Ad-hoc outgoing enrollment (hostname, port, method typed in the console);
    targets must be pre-configured in controller config.
15. Setup preflight checks (store writable, clock synchronized) and
    Delivery / Review wizard steps.
16. Bulk "retry reachable" for pending configuration.
17. Latency-incident events with site metrics for the CDN events strip.
18. Link history replay (network "Simulated replay" slider) — likely
    preview-only; confirm.

Already available and simply not shown: cluster name, server / site counts,
online / offline / unknown counts, per-site requests and cache misses,
pending configuration counts and target revision, service ready counts,
TLS certificate / HTTP/2 / HTTP/3 / cache TTL, per-node service state,
customer usage vs quota, link states between sites.

## Priority order

1. **Tokens, shell and shared components.** Finish and ship the in-progress
   `web/src/ui` layer; add the missing pieces (Dialog + review step, Toast,
   EntryRow, Stepper, ChoiceCard, Meter, page head with actions and back
   link). Rebuild the shell: 216px rail with groups and active bar, user
   block, header with cluster scope, live state and clock, `max-width: 1650px`
   main. Stop drawing the focus ring on programmatically focused headings.
   Every page inherits this.
2. **Overview.** Performance card, Busiest sites, KPI band, CDN delivery
   strip, Needs attention, Share activity, Configuration; move the controller
   build and schema list out. Uses existing data except p95, 15m range and
   share rates.
3. **List pages** (Servers, Shares, Delivery services): list first, primary
   create button in the page head, create / edit in a dialog or full page,
   filled badges, 13px uppercase-head tables, one-row filter card.
4. **Detail pages** (server, share): design card set and order; share detail
   on one page.
5. **Add server and Setup wizard:** choice cards, stepper, full-screen wizard
   frame; sign-in in the same frame.
6. **Delivery create page, Zones table, Test a URL step cards, Placement
   head / cost.**
7. **Network map** (after site coordinates exist) and view switch.
8. **Accounts cards, Operations summary, Automation rule rows, Alerts compact
   rows, Provisioning provider cards.**
9. **Backend fields** from the list above, in the order 1–6 (they unblock
   Overview, service rows, shares, the map and server detail).

## Open questions

- Keep "Zones" folded into Delivery and share Placement (as in
  `console-parity.md`), or restore the top-level nav item from the design?
- Brand mark: design globe outline (`#82afff`) or the orange Eridian site
  mark now in the console?
- My account: fourth Accounts tab (design) or rail-foot page (console)?
- Where do search, inbox and sign-out sit in the design header?
- Protocols: confirm the GossipSub / Dial peer panels are obsolete.
- Does the embedded build get rebuilt from the in-progress `web/src` before
  the next comparison? This audit should be re-captured after that.

## Screenshot index

All in `meridianCDN/dist/design-audit/`.

| Area | Design | Console |
| --- | --- | --- |
| Shell 1440 | `shell-design.png` | `shell-console.png` |
| Shell 390 | `shell-390-design.png` | `shell-390-console.png` (drawer open) |
| Overview | `overview-design.png`, `overview-lower-design.png` | `overview-console.png` (1440×1800), `overview-console-early.png`, `overview-lower-console.png` |
| Overview 390 | `overview-390-design.png` | `overview-390-console.png` |
| Delivery services | `delivery-design.png`, `delivery-create-design.png` | `delivery-console.png` (no services), `delivery-services-console.png` (route fixture) |
| Zones routing | `zones-design.png` | `zones-console.png` (route fixture), `zones-console-empty.png` |
| Test a URL | `route-test-design.png` | `route-test-console.png` (1440×1500) |
| Placement | `placement-design.png` | `placement-console.png` |
| Provisioning | `provisioning-design.png` | `provisioning-console.png` |
| Servers | `servers-design.png` | `servers-console.png` |
| Server detail | `server-detail-design.png` | `server-detail-console.png` |
| Add server | `add-server-design.png`, `add-server-outgoing-design.png`, `setup-server-incoming-design.png` | `add-server-console.png` |
| Shares | `shares-design.png` | `shares-console.png` |
| Share detail + members | `share-detail-design.png` | `share-detail-console.png`, `members-console.png` |
| Conflicts | `conflicts-design.png` | `conflicts-console.png`, `conflicts-lower-console.png` |
| Network | `network-design.png` | `network-console.png` |
| Protocols | `protocols-design.png` | `protocols-console.png` |
| Operations | `operations-design.png` | `operations-console.png` |
| Automation | `automation-design.png` | `automation-console.png` |
| Customers | `accounts-customers-design.png` | `accounts-customers-console.png` |
| Team | `accounts-team-design.png` | `accounts-team-console.png` |
| Cloud accounts | `accounts-cloud-design.png` | `accounts-cloud-console.png` |
| My account | `my-account-design.png` | `my-account-console.png` |
| Alerts | `alerts-design.png` | `alerts-console.png` |
| Setup wizard | `setup-design.png`, `setup-server-design.png` | `setup-console.png` (completed state), `signin-console.png` |

Not captured: design Cloud provisioning form (third Add server choice),
design wizard steps 3–5, console wizard in its unfinished state (the fixture
completes setup), console pages with customers / cloud accounts / automation
rules present.

## Functional gaps

Scope added after the visual audit: for every action the design lets an
operator do, does the console have a working flow, or does it send the
operator to a config file, the CLI or a restart?

Method: code reading only (`internal/config/*.go`, route registrations,
`web/src`, `previews/eridian-zones.html` and `previews/console/*.js`). The
fixtures were already stopped, so nothing in this section was re-clicked in
the running console except where a screenshot from the first pass shows it.

Note on the design: the preview is a simulation and never asks for a secret.
Its "Connect account" dialog takes a provider and a display name and says
"Do not enter keys, passwords or other secrets"
(`previews/console/cloudAccounts.js:30`). So the design fixes the *flow*
(done in the console, reviewed, no restart); how the secret gets in is not
designed and needs a decision per item below.

### Flows that end in a config file, the CLI or a restart

| # | Action | Design | Console today | Backend / API change needed | Security |
| --- | --- | --- | --- | --- | --- |
| F1 | Connect a cloud account | Accounts → Cloud accounts → "Connect account" dialog (provider, display name) → review → connected; Check status, Disconnect, Reconnect | `Connect` in `web/src/cloud/CloudAccounts.tsx` only lists `credential_refs` that already exist under `controller.cloud.credentials` (`internal/config/cloud.go` `CloudCredential{name, provider, file}`). With none configured it shows "Add provider credentials under controller.cloud.credentials … then restart it" (lines 117–121). Check, disconnect, reconnect and delete work | Credential store on the controller: create / replace / delete a named provider credential over the API, usable without restart; `CloudProviderInfo.credential_refs` then lists stored ones too. Run the access check as part of saving | Secret fields write-only: accepted once, never returned, never logged, never in audit `data`; show only name, provider, created-by, last-check. Encrypt at rest with a controller key, file mode owner-only (certificates already do this: "Stored encrypted; never shown again", `web/src/delivery/Domains.tsx:194`). Owner role only, CSRF + recent re-authentication (password or MFA) before save. Refuse over plain HTTP except loopback. Deleting must check dependent accounts |
| F2 | Provision cloud servers | Provisioning → provider card → Provision | Works once an account exists; needs the controller's egress address (`cloud.egress_addresses` or probe) and, for images without the agent, packages (release feed or `cloud.packages`, URL + sha256). `controller.cloud.callback_url` is retired (card PD2): the controller dials new servers, nothing connects to it | Settings API for egress addresses and package list (validated: https, sha256) | Package URL + hash decide what runs on new servers: owner only, audited, hash mandatory |
| F3 | Add server, outgoing (controller connects to the server) | Add server → Outgoing → type hostname / IPv4, OS, method (preinstalled agent, or remote install via SSH / WinRM), agent port → Connect → Configure → Approve (expected vs received fingerprint, Reject) → Status | `web/src/servers/Enrollment.tsx` offers only targets pre-listed in `controller.remote_enroll.targets`; address, host key pin, credential, package and roles all come from the config file (`internal/config/remote.go`). Empty list shows "Add targets and credential references under controller.remote_enroll in the controller configuration" (line 332). SSH / WinRM credentials are file references (`key_file`, `password_file`) | API to create and delete targets (address, transport, OS, roles, package) and to store SSH key / password credentials; a host-key step that fetches the key and makes the operator confirm it before the first attempt. `callback_url`, `package_dir` and `trusted_keys` settings | Today the API "never accepts an address" on purpose. Opening it lets a console user make the controller connect to arbitrary hosts: restrict to owner, allow-list CIDRs in config, rate-limit, audit every target. Never trust-on-first-use silently — pinned host key confirmed by a human. Credentials write-only as in F1. Keep package signing keys in config (they are the root of trust for what gets installed) |
| F4 | Add server, incoming (server connects with an invitation) | Add server → Incoming → hostname, expiry → Create invitation → agent checks in → approve | Works: create invitation, copy command, approve by fingerprint. Requires `controller.node_listen` in the config; without it the console says "set controller.node_listen and restart the controller" (`Enrollment.tsx:147`, `setup.tsx:550`). Running `eridian enroll` on the server is unavoidable | Either make the node listener on by default in packaged installs, or a settings API + controlled restart | Listener exposure is a network decision: show the bound address, keep mutual TLS, do not auto-open on public interfaces without confirmation |
| F5 | Managed TLS certificate for a service | Create service → "TLS certificate: Managed / Custom" select | Delivery → Domains: managed (ACME) and imported PEM both work in the console, with renew and rollback. But managed needs `controller.acme` (directory URL, email, `accept_terms`) in the config file (`internal/config/tls.go`) + restart; the console has no place to set it or to say it is missing before an order fails | ACME account settings API (directory, contact, explicit terms acceptance, optional CA bundle); account key generated and kept by the controller | Terms acceptance must be an explicit recorded action by an owner. Account key never leaves the controller. Imported private keys: already write-only — keep |
| F6 | HTTPS / HTTP/3 listener for a service | Listener select "HTTP → HTTPS", HTTP/2, HTTP/3 checkboxes | Checkboxes exist ("HTTP (edge.listen)", "HTTPS (edge.tls_listen)"), but the listeners themselves are per-edge config: `edge.tls_listen`, `edge.quic_listen`, `edge.public_https_port` (`internal/config/config.go` `Edge`). A service can be published to edges that have no TLS listener | Per-node / per-group listener settings delivered over the control stream (same channel as agent settings), with apply status per node; at minimum report each edge's listeners so the form can warn (heartbeats already carry `listeners`, `api/types.ts` `NodeIdentity.listeners`) | Binding ports is privileged on the host; limit to a fixed set of ports or require local opt-in |
| F7 | Bucket / upstream origin with credentials | Create service → Origin type Bucket / Proxy (design explicitly "without credentials") | Form takes a `credential_ref` name; the key file must exist on **every edge** under `edge.origin_credentials`, and ownership by customer is declared under `controller.origin_credentials`. Private origins also need `allow_origin_networks` on controller and edges. All config files + restarts | Origin credential store on the controller, distributed to the targeted edges encrypted to each node's key; ownership editable in the console; allowed origin networks as a setting | Write-only, least distribution (only edges serving that service), revoke on untarget. Private-network allow-list is an SSRF control: owner only, CIDR validated, audited |
| F8 | Zone hostnames and lookups | Zones → Zone routing table, Edit per zone; lookups "Auto" | Creating / editing a zone route (hostname, edge domain, lookup hosts, strategy, fallback) works in the console. Not covered: the DNS records the operator must create are not shown or checked; lookup listeners are config (`lookup.listen`, `lookup.tls_listen`); lookups are never auto-assigned | A "DNS check" endpoint that resolves the zone hostname and edge names and compares with lookup / edge addresses; show the records to create. Optional: automatic lookup selection | Resolver calls from the controller: fixed resolver, timeouts, no user-supplied resolver address |
| F9 | Alert delivery channel | Alerts → Heartbeat alerts → Delivery select + threshold → Update alerts | Thresholds, rate limits, per-user preferences and "Send test email" work (Automation → Settings, Alerts → Preferences). The SMTP server is `controller.smtp` with `password_file` (`internal/config/smtp.go`) → config + restart; console says "SMTP is not configured (controller.smtp in the configuration file)" (`AutomationPage.tsx:962`). Email is the only channel; no webhook | SMTP settings API with test-before-save; optionally a webhook channel | SMTP password write-only (F1 rules). Webhook: SSRF protections (no private ranges unless allow-listed), signed payloads, secret write-only |
| F10 | Remote MCP access | not in design | API credentials: full flow in My account (create, rotate, revoke, secret shown once). Enabling the remote MCP endpoint, allowed origins and pre-registered OAuth clients is `controller.mcp` (`internal/config/mcp.go`) + restart; also needs `controller.public_url`. The consent page reports "not enabled on this controller (controller.mcp.enabled)" | Settings API for enable, origins, clients, token lifetimes | Enabling an OAuth server is high impact: owner + re-authentication, audited; origins exact-match only |
| F11 | Backup and restore | not in design | CLI only (`eridian backup …`, `internal/cli/backup.go`); no API route, nothing in the console | Backup API: create, list, verify, download; show last backup age on Overview / Operations. Restore stays an offline CLI action | Backups contain the cluster CA and stored secrets: encrypt, owner + re-authentication to download, audit, never served from an unauthenticated path |
| F12 | Software upgrades | Overview "Pending updates · Target revision", version filter (this is configuration revision in the design, not software) | Version filter and per-node version only. Upgrading is `eridian upgrade` / the OS package on each host | Fleet upgrade rollout (signed packages, staged, per-node status) — large; at least show "n servers behind version X" | Same trust chain as remote install: signature verified on the node, signing keys not settable from the console |
| F13 | First-install wizard | 5 steps in the browser: Cluster, Server, Share, Delivery, Review | Owner creation needs the single-use bootstrap token from a file or `eridian setup-url` (CLI on the controller host). Cluster name, join (single host in-UI; other hosts by pasted command), approve, share work in the console. No Delivery step, no Review step, no preflight checks | Wizard steps for first service + review; preflight endpoint (store writable, clock, node listener, public URL) | The bootstrap token is the control that stops a stranger claiming a fresh controller — keep it; improve only how it is surfaced (printed at install, QR / link) |
| F14 | Controller address and listeners | implied by wizard "Controller online" | `controller.listen`, `controller.public_url`, `controller.node_listen` are config + restart; `public_url` drives setup links and MCP | Read-only "Controller settings" page first (what is set, what is missing, what each missing item blocks); edit later | Changing listen addresses remotely can lock everyone out: read-only is the safe first step |
| F15 | Per-server tuning beyond the three agent settings | Group settings dialog: cap, report interval, scan interval | Those three work (group defaults + per-server override, validate, apply). Config-only per node: `agent.transfer.min_free_bytes`, `agent.advertise`, `agent.listen`, `edge.capacity_bytes_per_second`, `edge.cache_max_bytes`, static `agent.roots` | Extend agent settings with capacity, cache size and min-free | Bounds validated server-side as today |
| F16 | Link management | Network → Add link / Edit link: desired state, route policy (automatic / direct / prefer relay), address preference, priority, caps, slow threshold, attempts; Remove link | Link policy with enable, forward / reverse cap, slow threshold, attempts works. Route policy, address preference and priority do not exist in the product (`docs/console-parity.md`) | Product decision, not a console gap | — |
| F17 | Retry pending configuration | Operations → "Retry reachable" | No bulk action; per-job retry only | Endpoint to re-push desired config to reachable pending nodes | Edit permission, rate-limited |
| F18 | Pause a server's replication | Servers: "Select servers to pause or resume replication"; server detail "Pause" | Hold / drain / maintenance for delivery, and pause per share member. A single server-wide replication pause was not found — verify | Possibly a fleet action `pause` / `resume` | — |

### Flows that work end to end in the console

No config file or CLI needed: sites and groups; share create, policy, pause,
members and per-member folders, bulk folder change, placement policy,
conflicts and restore; service create / stage / publish / roll back; zone
routes; Test a URL with failure scenarios; cache purge; certificates (once
ACME is configured) including PEM import; customers, quotas, suspension;
team invitations, roles, scopes, sessions, MFA; API credentials; agent
settings; transport settings with validation and rollback; link policies;
automation rules, dry runs, approvals; alert thresholds and preferences;
server approve / revoke / hold / drain / maintenance / decommission.

### Shared building block

F1, F3, F5, F7, F9 and F10 all need the same thing: a controller-side secret
and settings store that can change without a restart. Certificates already
have encrypted private-key storage; the same mechanism should back one
"stored credential" resource (kind, name, write-only material, created-by,
last-used, last-check) plus a "controller settings" document with revisions
and audit. Rules for every secret field:

- write-only: accepted on create / replace, never returned, not even masked
  with real characters; show a fingerprint or last-4 hint at most;
- encrypted at rest, key file owner-only, excluded from logs, audit `data`,
  error messages and MCP tool output (MCP already redacts, `mcpfleet`);
- owner role, CSRF, and a fresh password / MFA check for create, replace and
  delete;
- input type password, `autocomplete="off"`, cleared from component state
  after submit, never placed in a URL;
- existing file-reference mode keeps working, so installs that prefer
  secrets on disk do not have to change.

### Priority (functional)

1. Stored credentials + controller settings foundation, then **F1 cloud
   accounts** (the reported case) and **F9 SMTP**, which are the smallest
   users of it.
2. **F5 ACME settings** and **F6 listener visibility** — without them
   "Managed" certificates and HTTPS services fail for reasons the console
   cannot show.
3. **F3 outgoing enrollment targets** — largest security surface; needs the
   address allow-list decision first.
4. **F14 read-only controller settings page** and **F4 node listener** —
   removes most "edit the config and restart" messages.
5. **F7 origin credentials**, **F8 DNS check**, **F13 wizard steps**.
6. **F10 MCP settings**, **F11 backup API**, **F17 retry**, **F15 extra
   agent settings**.
7. **F12 fleet upgrades** — separate project.
