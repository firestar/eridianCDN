# PD3 evidence: replication and lookup reads dialed from the private side

2026-12-21, linux/amd64, build of the working tree (not deployed).

Real processes (`.fixture/pd3`, git-ignored): controller + agent `lan-src`
(node_dials, peer listener 127.0.0.1:17511) and agent `cloud-recv` enrolled by
the controller dialing its control listener (PD1, address marked public →
off the controller's network; peer listener 127.0.0.1:17521).

- Share `files`: `lan-src` read/write, `cloud-recv` receive-only. The
  controller delivered `cloud-recv` pull=reverse and `lan-src` serve=reverse
  (address 127.0.0.1:17521); `hello.txt` replicated to `cloud-recv` over the
  connection `lan-src` opened (`desktop-cloud-node-reachability.png`,
  `mobile-cloud-node-peer-links.png`).
- Both processes restarted; a file written meanwhile (`after-restart.txt`)
  caught up over the reversed link.
- Exposure set per server in the Reachability editor (review dialog
  `desktop-exposure-review.png`; mode and addresses kept), and per site on
  Sites and groups (`desktop-sites-exposure.png`, `mobile-sites-exposure.png`;
  rename keeps exposure and location override).
- `cloud-recv` restarted without a peer listener: no path either way; the
  share's placement and what-if warn (`desktop-placement-link-warning.png`,
  `mobile-placement-link-warning.png`).

Automated: `go test ./internal/transfer -run TestReverse` (LAN origin → cloud
with the sender never listening; cloud → LAN direct at the link address; mixed;
refusals), `./internal/routing -run 'TestLookupInternalEdgesEveryStrategy|TestLookupNoPathEdge|TestLookupReversedEdge'`,
`./internal/control -run 'TestPeerLinks|TestInternalExposure'`,
`./api/v1 -run 'TestChooseLink|TestProbeHost|TestInternalClient|TestResolveExposure'`,
`./internal/shares -run TestPlacementLinkWarnings`, `./internal/mcpfleet -run TestSiteExposureTool`,
`web: vitest src/servers/reach.test.ts`.
