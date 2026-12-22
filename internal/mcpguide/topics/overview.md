---
id: overview
title: What Eridian is
category: overview
summary: Self-hosted file replication and CDN: sync folders between your servers and publish them to clients from your own edges.
keywords: purpose, product, introduction, cdn, file sync, replication, self-hosted, what is
related: architecture, workflow-first-install, config-file
sources: docs/operator-guide.md, docs/architecture.md
---
Eridian keeps folders ("shares") in sync across your servers and, when you
choose, publishes them to clients through edge servers you run. Everything is
one binary, `eridian`, with four roles:

- **controller** — console, API and cluster state (Linux only). It never
  serves published content.
- **agent** — indexes share folders and replicates files node to node.
- **lookup** — answers a zone hostname with a `307` redirect to a healthy edge.
- **edge** — serves published services over HTTP, HTTPS and HTTP/3.

What it does not need: Docker, a Node runtime, an external database or a
message broker. Controller state is a local SQLite database; nodes keep local
SQLite indexes.

Key principles:

- **Replication is separate from publication.** Placing a share on servers
  copies files between them; nothing reaches clients until you publish a
  service for that share.
- **Content traffic stays off the controller.** Files move node↔node and
  edge↔client only. The exception is a single file you upload into or read from a
  share through the controller, which passes it on and keeps no copy.
- **The controller can be private.** Servers on its network dial it
  (`node_dials`); it dials cloud servers and other sites itself
  (`controller_dials`). See `reachability`.
- **Enrolled nodes start held.** A new server receives no content or service
  until an operator approves it by fingerprint, and serves no clients until it
  is released.
- **Settings are live.** The configuration file only starts a server; after
  that, settings are changed in the console, the API or over MCP
  (`config-precedence`).
- **Built for fleets.** Designed and benchmarked for 500+ nodes.

Platforms: controller on Linux amd64/arm64 (`.deb`, `.rpm`, systemd); agent,
lookup and edge on Linux amd64/arm64 and Windows x64 (service `EridianNode`).

## Where to start

- **You are an AI agent:** `eridian_status`, then `eridian_identity` (what you may
  do) and `eridian_discover` (which tools exist, and why some are hidden). To
  publish a site, follow `workflow-mcp-publish`. `eridian_help` answers
  questions about any topic, setting or tool.
- **You are installing:** `workflow-first-install`, then `workflow-enroll-node`
  and `workflow-sfo-site`.
