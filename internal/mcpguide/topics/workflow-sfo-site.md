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

Firewall on sfo1: 80→7403, 443→7443 (tcp; udp too only with
`edge.quic_listen`), 7402 open to clients, 7401 open to peers.

Enroll sfo1 (`workflow-enroll-node`), then in the console:

1. **Approve** `sfo1` after matching the fingerprint.
2. **Sites:** create site `sfo`; set sfo1's site to `sfo`.
3. **Shares:** create share `assets`; place it on sfo1 at `/srv/eridian/assets`.
4. **Delivery:** publish a service for `assets` bound to `files.example.net`
   (http and https). Issue a managed certificate for `files.example.net` and
   `sfo1.cdn.example.net` (add `sfo.cdn.example.net` only if a lookup runs
   `lookup.tls_listen`).
5. **Zone:** hostname `sfo.cdn.example.net`, edge domain `cdn.example.net`,
   site `sfo`, lookup sfo1, strategy `least_utilization`.
6. **DNS:** `sfo.cdn.example.net` and `sfo1.cdn.example.net` → sfo1's public IP.
   Clients fetch `http://sfo.cdn.example.net:7402/…` (lookup.listen; 443 on
   this host is the edge, which does not answer the zone hostname). For
   `https://` at the lookup, set `lookup.tls_listen` on an address whose 443
   is not the edge's. No CNAME from `files.example.net`: lookups match zone
   hostnames only (404 otherwise); to route it through the lookup, make it
   the zone hostname.
7. **Route test** in Delivery: expect `307` to `https://sfo1.cdn.example.net/…`.
