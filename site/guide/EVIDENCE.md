# Eridian guide — test log

Date: 2026-12-19, 07:22–07:31 UTC. Host: Linux amd64, one machine. The binary was built from `./cmd/eridian` in
this checkout. Data lived in a new, empty, mode-700 directory under `dist/`. Listeners were on `127.0.0.1`, ports
18400–18423, checked free beforehand. No root, systemd, DNS, cloud, real customer data or external network was
used. The owner account, password, invitation tokens and backup passphrase were throwaway values for this run and
are not recorded here. Commands are shown as you would type them, with `$R` for the data directory.

Pages backed by this log: [`index.html`](index.html) (tutorial) and parts of [`reference.html`](reference.html)
(see the last section). [`mcp.html`](mcp.html) and [`your-site.html`](your-site.html) have their own sections below.

## Build

| Command | Result |
| --- | --- |
| `go build -trimpath -o dist/eridian ./cmd/eridian` | exit 0 |
| `eridian version` | `eridian 0.0.0-dev (commit 8a6aa51e…-dirty, built 2026-12-19T02:51:04Z) go1.26.5 linux/amd64 api v1` |
| `VERSION=0.0.0-guide sh scripts/build.sh $R/build` | `build eridian-0.0.0-guide-linux-amd64`, `…-linux-arm64`, `…-windows-amd64.exe`, three digest lines; `SHA256SUMS` has 3 lines |
| `eridian-0.0.0-guide-linux-amd64 version` | `eridian 0.0.0-guide (commit unknown, built 1970-01-01T00:00:00Z) go1.26.5 linux/amd64 api v1` |
| `eridian config example --role controller` | `"schema": "eridian.config/v1"` (same value the tutorial uses) |

The console already built into the binary was used. `npm run build` was not run.

## Topology

| Process | Config | Roles | Listeners |
| --- | --- | --- | --- |
| controller | `ctl.json` | controller | console 127.0.0.1:18400, nodes 127.0.0.1:18404 |
| n1 | `n1.json` | agent, lookup, edge | agent 18411, lookup 18412, edge 18413 |
| n2 | `n2.json` | agent, edge | agent 18421, edge 18423 |

The configs are the ones in the tutorial, step 3 Path B. `eridian config validate` printed
`…/ctl.json: valid (roles: controller)`, `…/n1.json: valid (roles: agent,lookup,edge)` and
`…/n2.json: valid (roles: agent,edge)`, each exit 0.

## Steps and observations

The console was driven in a headless browser (1280 × 720).

1. **Controller start.** Log: `cluster CA ready … ca_fingerprint=sha256:2907a091…`, then
   `owner setup pending: read the single-use bootstrap token from the token file and open the setup page …
   setup_url=http://127.0.0.1:18400/setup expires_at=2026-12-20T07:22:09Z` (24 h), then `control stream ready … nodes=0`.
2. **Owner.** "Create the owner account" had the fields Bootstrap token, Email (sign-in name), Display name, Password
   ("At least 12 characters.") and Confirm password. After **Create owner and continue** the wizard "Set up Eridian"
   listed Owner account, Name the cluster, Join the first server, Approve its identity, Create the first share, Finish.
   The cluster was named and **Save and continue** chosen. The controller log showed
   `owner account created; first-boot setup closed`. Later, the controller directory no longer held `bootstrap-token`.
3. **Invitation (wizard).** "This host (single-host setup)" was disabled ("this controller runs no agent role").
   "Another server (incoming invitation)" was selected; Invitation lifetime offered 15 minutes, 1 hour (selected),
   24 hours, 7 days. **Create invitation** showed the token with "Single use. Shown once; copy it now." and a copy box
   `sudo -u eridian env ERIDIAN_ENROLL_TOKEN='…' eridian enroll` and `sudo systemctl start eridian`.
4. **Enroll n1.** `eridian enroll --config $R/n1.json --token-file $R/n1.token --name n1`, exit 0:
   `Enrolled as node_43q3pvvfa20zbg3sq2r5v3pg0m (membership pending, delivery held).`,
   `Node key fingerprint: sha256:42f0e93f…`, `… Delivery stays held until an operator releases it.`
   With n1 running, `node status` exited 1 with `Ready: no` and
   `Next: awaiting approval: confirm fingerprint sha256:42f0e93f… in the console; the running service collects its certificate within 15s`.
5. **Approve n1.** "Approve its identity" showed Server, Node ID, Platform (`linux/amd64 · agent, lookup, edge · 0.0.0-dev`)
   and Fingerprint, with **Approve server** disabled until the fingerprint from `eridian identity` was pasted.
   n1 log: `node certificate issued … delivery=held` (07:23:09), `control stream connected` (07:23:14).
   `node status`: `membership approved, delivery held`, `Ready: yes`, exit 0.
6. **First share.** Share name `files` (default folder offered: `/srv/eridian/files`), folder `$R/n1-files`, role
   Read and write (options: Read and write, Receive only, Send only). The wizard showed `files at … (pending)` and
   "Waiting for the server to accept the folder…", then `(active)`. n1 log: `share folder created`, then
   `share folder state … state=active`. **Finish setup** led to "Setup is complete".
7. **Enroll and approve n2.** Servers → Enrollment, label `n2`, **Create invitation**; enrolled like n1
   (`node_0srwpvvn…`, `sha256:e2f2e1a1…`). **Review pending servers** listed n2 as "Awaiting approval". On its page the
   fingerprint was pasted and **Approve server** chosen: "Approved. Delivery stays held until you release it."
8. **Replicate.** The share page said "Membership alone never publishes files. Only the services below serve this
   share from edges." Members → Add servers: Add = One server, Server = n2 (searchable), Role = Receive only
   (default), Folder on Linux servers = `$R/n2-files`, **Add 1 server** → "1 server(s) added to files." n2 showed
   Pending report, then Active about 11 s later.
   `echo 'Hello from the Eridian tutorial (v1).' > $R/n1-files/hello.txt` at 07:25:22 (38 bytes). At about 07:25:40
   `sha256sum` gave `413a50c5…7365743` for both copies, `stat` 38 bytes each. Placement first read 50% (38 B / 76 B);
   after the next reports: Fully placed, 100%, Held / planned 76 B / 76 B, site row Healthy 2, 2 / 2.
9. **Publish.** Delivery → Services → Publish a service: name `files-web`, Domains `files.example.test`, Path prefix `/`,
   HTTP (edge.listen) ticked, Origin type Share folder, Share `files`, Target servers n1 and n2. **Publish** →
   "Published files-web. Add a zone to route it through lookups."
   `curl -i -H 'Host: files.example.test' http://127.0.0.1:18413/hello.txt` → `503 Service Unavailable`,
   `Retry-After: 30`, `"message":"delivery is held on this node"`.
10. **Release.** Servers → Inventory → Select all servers on this page ("2 selected") → Release for delivery →
    Review → dialog "Release 2 servers" → **Release 2**. Controller log: `fleet bulk action … action=release nodes=2 succeeded=2`.
    The same curl on 18413 and 18423: `200 OK`, `Content-Length: 38`, `Etag: "26-18f296e79a29efd0"` on both, body v1.
11. **Zone.** Site `lab` created; both servers moved with Move to site… → Review → `lab` → **Move 2** (rows then
    showed `Approved Serving Online … lab … In sync`). Delivery → Zones: Service files-web, Site lab, Zone hostname
    `lab.cdn.example.test`, Edge domain `cdn.example.test`, Lookup hosts n1, Strategy Least utilization (default) →
    "Zone lab.cdn.example.test created." and the row warning "single point of failure".
    - `curl -i -H 'Host: lab.cdn.example.test' http://127.0.0.1:18412/hello.txt` → `307 Temporary Redirect`,
      `Cache-Control: no-store`, `Location: http://n2.cdn.example.test/hello.txt`.
    - `curl -i -H 'Host: n2.cdn.example.test' http://127.0.0.1:18423/hello.txt` and the n1 equivalent on 18413 → `200`, 38 bytes.
    - `/missing.txt` on the zone → `404`, `"message":"not found"`.
    - `Host: files.example.test` on the lookup → `404`, `"message":"no zone route for this host and path"`.
    - `Host: other.example.test` on the n1 edge → `404`, `"message":"no published service for this host"`.
12. **Test URL (console).** Zone lab.cdn.example.test, path `/hello.txt`, **Run test** → Result **Served**:
    "1 · Lookup HTTP 307", `307 → http://n2.cdn.example.test/hello.txt`, "Candidate edges (2): 2 eligible, 0 rejected
    or not consulted" (n1 "Eligible, not chosen"); "2 · Edge HTTP 200", 38 bytes, SHA-256 `413a50c5…7365743`
    (same as n1's file).
13. **Edit.** hello.txt on n1 rewritten as v2 (38 bytes) at 07:29:05; n2's copy changed at 07:29:12 and n2's edge
    served v2 with a new Etag.
14. **Monitoring.** Overview: Nodes reporting 2 / 2, Requests (1h) 6, Egress (1h) 228 B, Replicated (1h) 76 B;
    site summary `lab` 2/2.
15. **Backup.** With the controller running, `backup create --out … --passphrase-file …` printed
    `Wrote … (schema 11, CA key encrypted with the passphrase, cluster CA sha256:2907a091…).`
    `backup verify` printed 6 `ok` lines (archive, database, schema history, compatibility, cluster CA, CA key) and
    `Backup is valid and restorable by this build.` `upgrade check` printed
    `Compatible: this build can run on this data directory.` (with a note that the controller was running).
16. **Controller outage.** With the controller stopped (console refused connections), the lookup still answered `307`
    and both edges `200` with 38 bytes (v2).
17. **Restore.** `backup restore … --force` printed the 6 checks, `revoked 1 sign-in sessions from the backup`, the
    previous state kept in `controller.replaced-20261219T073019Z`, and the rejoin window to 2027-01-19. After a
    restart the log showed `control stream ready … nodes=2`; n2 `node status`: `membership approved, delivery active`,
    `Ready: yes`. The console showed Sign in; signing in as the owner succeeded.
18. **Clean up.** All three processes stopped on SIGTERM with `shutdown complete` and exit 0.

The log of the first controller process was read in full after the run: it holds node IDs, fingerprints and the token
file path, but no bootstrap token, invitation token, password or passphrase. The node logs and the restarted
controller's log were only read in part.

## Not verified

- Package install, upgrade and removal with apt, dnf and systemd.
- The Windows installer and its node service; the Windows enrollment command was not displayed in this run.
- Multiple hosts, real DNS, port forwarding of 80/443, HTTPS/ACME/imported certificates, HTTP/3.
- `npm run build` of the console.
- Cloud provisioning (real spend, deliberately not run).
- Bootstrap-token rotation after loss or expiry (taken from `docs/operator-guide.md`).
- The share's Placement → Storage cost panel was not opened in this run.
- The fleet-scale figures quoted in the reference come from `docs/fleet-scale.md`, not from this run.

## AI assistants (MCP) — page `mcp.html`

Isolated fixtures only (loopback listeners, temporary data directories, fixture accounts and secrets). No real client
apps, cloud, DNS or customer data.

- `go test ./internal/e2e/ -run TestMCPEndToEnd -count=1`: ok. One real controller process; `eridian mcp stdio`
  started exactly as `docs/mcp-clients/claude-desktop-stdio.json` and `vscode-stdio.json` configure it;
  credentials made through the console API; hidden tools; guide search; `eridian_config_check`; preview and
  confirmation (forged, reused, foreign codes refused); customer isolation; demotion; revocation; expiry; remote OAuth
  with consent; grant revoke; no secrets in events, controller log or stderr.
- `go test ./site/guide/ -run TestMCPExamples`: every argument block on the page passes the tool's live input
  schema, read-only marks match the tool definitions, the four client configurations equal the shipped samples, the
  tool count (51) is the server's, and no secret-shaped text appears.
- Console flows (create, use, revoke a credential; consent page; disconnect a client) were checked in the browser at
  1280 px and 375 px.

Not verified: Claude Desktop, Claude Code and VS Code themselves (their configurations were run through the official
Go SDK client); remote OAuth over a real `https` address (loopback `http` end to end, HTTPS in unit tests only).

## Add Eridian to your site — page `your-site.html`

Date: 2027-01-01. **The steps on this page were not run against servers.** They are written from
`docs/operator-guide.md` (§4e, §4g to §4i, §5 and §10), `docs/signed-links.md`, the console's forms
(`web/src/shares/Upload.tsx`, `web/src/delivery/ServiceForm.tsx`, `web/src/delivery/Origins.tsx`,
`web/src/delivery/edge/EdgeSections.tsx`) and the code the page cites. The features themselves have their own
tests in the product; this page repeats none of them.

- `go test ./site/...`: every source the page cites still contains the cited text, every link and fragment
  resolves, `eridian sign-url` is a command the CLI dispatches, and the signed link shown has the parameters
  `internal/urlsign` uses (`eri_exp`, `eri_sig`).
- Browser: the page was opened in Chromium, Firefox and WebKit at 1440, 1280, 768 and 375 px with every control
  used (contents list, copy buttons), without console errors, failed requests, sideways overflow or low contrast.

Not verified: real DNS and certificates for the example names, a real build reading the changed base address,
and browsers loading fonts or module scripts through the CORS setting.
