---
id: reachability
title: "Reachability: who dials whom"
category: feature
summary: How servers and the controller connect (node_dials or controller_dials), advertised addresses, and internal or public edges.
keywords: reach, reachability, controller_dials, node_dials, private controller, nat, firewall, control listener, 7405, exposure, internal, public, advertise, split horizon, peer link, dns, nameserver, glue
related: control_listener, controller_url, ports, workflow-enroll-node, remote-enrollment, cloud-provisioning, troubleshoot-enrollment, dns-hosting
sources: api/v1/reach.go, api/v1/peerlink.go, internal/mcpfleet/reach.go, internal/mcpfleet/exposure.go, docs/architecture.md, docs/operator-guide.md
---
The controller can be private: it only needs to dial out. Each server has one of
two modes:

| Mode | Who opens the control connection | Use it for |
| --- | --- | --- |
| `node_dials` (default) | the server dials `controller_url` (port 7404) | servers on the controller's network |
| `controller_dials` | the controller dials the server's `control_listener` (port 7405) | cloud servers and other sites |

Everything else (settings, shares, rollouts, certificates) works the same in
both modes. The control listener accepts only this cluster's controller.

## Look first

- `eridian_reach`: every server's mode, addresses, last connection and dial
  errors. Filter with `reach_mode`, or give a `node_id` for one server.
- `eridian_fleet_list` with `reach` filters servers by mode.

## Enroll a server the controller dials

1. On the server, install Eridian with a control listener
   (`ERIDIAN_CONTROL_LISTEN=:7405`, `ERIDIAN_CONTROLLER_CA=sha256:...`; on
   Windows `CONTROL_LISTEN` and `CONTROLLER_CA`). `eridian_reach_enrollments`
   returns the CA value. Let only the controller's outgoing address reach 7405.
2. Ask the user for the output of `eridian identity` on the server.
3. `eridian_reach_enrollment_change` with `action: "start"`, `address`
   (`host:7405`) and `host_key`.
4. `eridian_reach_enrollments` until it says `enrolled`, then approve and
   release the server (`workflow-enroll-node`).

`eridian_cloud_provision` does all of this for new cloud servers.

## Change an enrolled server

`eridian_reach_change` (preview, ask the user, apply) sets for a server or group:

- `reach_mode` and `addresses`. `controller_dials` needs an address with role
  `control`. Roles `peer`, `lookup_http`, `edge_http`, `edge_https` and `dns`
  tell others where to reach the server; each has a `lan` and a `public` part.
  Role `dns` (1.3.0) is the nameserver's address: its public part must be an
  IP address on port 53 and is what registrars get as glue and what the
  delegation and port checks ask. Without it the public host of the other
  roles is used. Cloud servers created with the nameserver planned get it.
- `controller_urls`: the URLs these servers use for the controller.
- `exposure`: `internal` or `public`.

A wrong mode or control address cuts the control connection. Files already
published are still served until the service's `policy_ttl_seconds` runs out.

## Internal and public edges

`eridian_site_exposure` marks all edges of a site. Clients on public addresses
are never sent to an `internal` edge; a file that only internal edges hold is
`404` for them. A server or group can override its site
(`eridian_reach_change` `exposure`). Test with `eridian_zone_test` and
`client_network: "public"`.

## Replication between private and public servers

The side that can dial opens the connection, and transfers run both ways over
it. If neither side can dial, `eridian_reach` lists the pair as having no path:
give one of them a reachable `peer` address.
