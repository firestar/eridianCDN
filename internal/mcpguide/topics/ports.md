---
id: ports
title: Ports and listeners
category: architecture
summary: Default ports per role, which config key sets each listener, what must be reachable from where, and forwarding 80/443.
keywords: port, firewall, listener, 7400, 7401, 7402, 7403, 7404, 7405, 80, 443, forward, bind, network
related: controller.listen, controller.node_listen, agent.listen, lookup.listen, edge.listen, edge.tls_listen, edge.quic_listen, edge.public_https_port, accept_enrollment.listen
sources: docs/operator-guide.md, internal/config/example.go, internal/config/config.go
---
These are the ports `eridian config example` and the packages use. They are
conventions, not built-in defaults: every listener is set explicitly in the
configuration file.

| Port | Config key | Protocol | Open to |
| --- | --- | --- | --- |
| 7400 | `controller.listen` | HTTP console and API | operators (loopback by default) |
| 7404 | `controller.node_listen` | HTTPS, mutual TLS | every node |
| 7405 | `accept_enrollment.listen` | HTTPS, mutual TLS | the controller (preinstalled agents only) |
| 7401 | `agent.listen` | peer transfers, mutual TLS | share peers and lookups |
| 7402 | `lookup.listen` | HTTP zone requests | clients |
| 7403 | `edge.listen` | HTTP content | clients |
| your choice | `edge.tls_listen`, `edge.quic_listen` (UDP), `lookup.tls_listen` | HTTPS, HTTP/3 | clients |

The service runs without capabilities and cannot bind ports below 1024.
Forward at the firewall, for example 80→7403 and 443→`edge.tls_listen`
(plus UDP 443 when `edge.quic_listen` is set), and set
`edge.public_https_port: 443` so redirects and `Alt-Svc` carry the public port.

Rules checked by `eridian config validate`: every listener is `host:port`;
two listeners may not bind the same port on overlapping interfaces (an empty
host or `0.0.0.0` overlaps everything; port 0 never conflicts).

Nodes only dial out to the controller on 7404; the controller carries no
content, so size its bandwidth for control traffic only.
