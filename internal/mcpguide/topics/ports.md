---
id: ports
title: Ports and listeners
category: architecture
summary: Default ports per role, which config key sets each listener, what must be reachable from where, forwarding 80/443, and port 53 for nameservers.
keywords: port, firewall, listener, 7400, 7401, 7402, 7403, 7404, 7405, 80, 443, 53, dns, nameserver, forward, bind, network, private controller, control listener
related: reachability, listen-recovery, troubleshoot-dns, controller.listen, controller.node_listen, agent.listen, lookup.listen, edge.listen, edge.tls_listen, edge.quic_listen, edge.public_https_port, accept_enrollment.listen, control_listener
sources: docs/operator-guide.md, internal/config/example.go, internal/config/config.go, packaging/linux/eridian.service
---
`eridian_listen` shows the addresses in use now. To change one, see
`listen-recovery`: do not edit the file on a running installation.

These are the ports `eridian config example` and the packages use. They are
conventions, not built-in defaults: every listener is set explicitly.

| Port | Config key | Protocol | Open to |
| --- | --- | --- | --- |
| 7400 | `controller.listen` | HTTP console and API | operators (loopback by default) |
| 7404 | `controller.node_listen` | HTTPS, mutual TLS | LAN nodes that dial the controller (`node_dials`); optional on a private controller |
| 7405 | `control_listener.listen` | TLS, mutual, ALPN `eridian-reach/1` | the controller only (`controller_dials` nodes: cloud, other sites) |
| 7405 | `accept_enrollment.listen` | HTTPS, mutual TLS | the controller (preinstalled LAN agents only) |
| 7401 | `agent.listen` | peer transfers, mutual TLS; on lookups without the agent role, reversed links from edges | share peers, lookups and edges |
| 7402 | `lookup.listen` | HTTP zone requests | clients |
| 7403 | `edge.listen` | HTTP content | clients |
| your choice | `edge.tls_listen`, `edge.quic_listen` (UDP), `lookup.tls_listen` | HTTPS, HTTP/3 | clients |
| 53 | node setting `nameserver.listen` (default `:53`; only while `nameserver.enabled`) | DNS over UDP and TCP | the internet (resolvers) |

A server with both the lookup and edge roles answers its zone hostnames on the
edge listeners too, so it does not need 7402 open.

A lookup without the agent role gets `agent.listen: :7401` too (config
example, packages, cloud servers): edges it cannot dial open reversed links
to it there. Without a file value, the console's per-server "Peer listener"
setting (`listen.agent`) starts it.

The Linux service's only capability is `CAP_NET_BIND_SERVICE` (1.3.0), so the
nameserver can bind port 53; the content listeners keep their high ports.
Forward at the firewall, for example 80→7403 and 443→`edge.tls_listen`
(plus UDP 443 when `edge.quic_listen` is set), and set
`edge.public_https_port: 443` so redirects and `Alt-Svc` carry the public port.

Rules checked by `eridian config validate`: every listener is `host:port`;
two listeners may not bind the same port on overlapping interfaces (an empty
host or `0.0.0.0` overlaps everything; port 0 never conflicts).

The controller may be private: nothing needs to dial into it. LAN nodes may
dial out to it on 7404; servers elsewhere run a control listener (7405) that
only the controller's egress address may reach, and the controller dials
them. The controller carries no content, so size its bandwidth for control
traffic only.

A nameserver (`dns-hosting`) needs UDP and TCP 53 open to the internet on its
public address; resolvers never use another port. From 1.4.4 the default `:53`
works beside systemd-resolved (127.0.0.53:53); setting `nameserver.listen` to
one address stays possible, and older servers need it (`troubleshoot-dns`).
The controller only sends DNS queries out
(delegation and port checks); nothing dials it on 53.
