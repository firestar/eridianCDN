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
  edge↔client only; nodes dial out to the controller for control traffic.
- **Enrolled nodes start held.** A new server receives no content or service
  until an operator approves it by fingerprint.
- **Built for fleets.** Designed and benchmarked for 500+ nodes.

Platforms: controller on Linux amd64/arm64 (`.deb`, `.rpm`, systemd); agent,
lookup and edge on Linux amd64/arm64 and Windows x64 (MSI, service
`EridianNode`).

Start with `workflow-first-install`, then `workflow-enroll-node` and
`workflow-sfo-site`.
