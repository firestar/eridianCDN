---
id: workflow-sfo-site
title: Example: one site serving files.example.net
category: workflow
summary: Copyable end-to-end example with a controller and one San Francisco node (agent, lookup, edge) publishing a share under a domain.
keywords: example, sfo, site, walkthrough, end to end, publish, zone, dns, cname, route test, tutorial
related: publishing, zones-routing, certificates, ports, edge.public_https_port, agent.advertise
sources: docs/operator-guide.md, docs/examples/sfo/controller.json, docs/examples/sfo/sfo-node.json
---
Files: `docs/examples/sfo/controller.json` and `docs/examples/sfo/sfo-node.json`
(both pass `eridian config validate`).

Node file essentials:

```json
{
  "schema": "eridian.config/v1",
  "roles": ["agent", "lookup", "edge"],
  "data_dir": "/var/lib/eridian",
  "controller_url": "https://ctl.example.net:7404",
  "agent": { "listen": "0.0.0.0:7401", "advertise": "sfo1.cdn.example.net:7401" },
  "lookup": { "listen": "0.0.0.0:7402" },
  "edge": { "listen": "0.0.0.0:7403", "tls_listen": "0.0.0.0:7443",
            "public_https_port": 443, "capacity_bytes_per_second": 125000000 }
}
```

Firewall on sfo1: 80→7403 and 443→7443 (tcp; also udp with `edge.quic_listen`)
open to clients, 7401 open to peers. 7402 may stay closed: sfo1 has both the
lookup and edge roles, so it answers the zone hostname on 80 and 443 too.

Enroll sfo1 (`workflow-enroll-node`), then in the console (for the same steps
over MCP see `workflow-mcp-publish`):

1. **Approve** `sfo1` after matching the fingerprint, then **release** it so it
   may serve clients.
2. **Sites:** create site `sfo`; set sfo1's site to `sfo`.
3. **Shares:** create share `assets`; place it on sfo1 at `/srv/eridian/assets`.
4. **Certificate:** order a managed certificate for `files.example.net`,
   `sfo.cdn.example.net` and `sfo1.cdn.example.net`. Use DNS-01: the zone
   hostname cannot be validated with HTTP-01.
5. **Delivery:** publish a service for `assets` bound to `files.example.net`
   (http and https) with that certificate.
6. **Zone:** hostname `sfo.cdn.example.net`, edge domain `cdn.example.net`,
   site `sfo`, lookup sfo1, strategy `least_utilization`.
7. **DNS:** `sfo.cdn.example.net` and `sfo1.cdn.example.net` → sfo1's public IP
   (or let the zone manage them, see `zones-routing`). Clients fetch
   `https://sfo.cdn.example.net/…`. No CNAME from `files.example.net`: lookups
   match zone hostnames only (404 otherwise). To use that name, make it the
   zone hostname.
8. **Route test** in Delivery: expect `307` to `https://sfo1.cdn.example.net/…`.

With a separate lookup server, clients use its own `lookup.listen` and
`lookup.tls_listen`; forward 80 and 443 to those instead.
