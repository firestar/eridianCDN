---
id: mcp-remote-setup
title: Connect an AI client remotely (Streamable HTTP with OAuth)
category: workflow
summary: Enable the controller's /mcp endpoint, add it to an MCP client as a remote server, and approve the client on the console consent page; no API credential is copied anywhere.
keywords: mcp, remote, streamable http, oauth, consent, authorize, dynamic registration, client_id, redirect, scopes, connected clients, controller.mcp, public_url, claude, vscode, ai agent
related: mcp-stdio-setup, accounts-access, controller.mcp.enabled, controller.mcp.allowed_origins, controller.mcp.dynamic_registration, controller.mcp.clients, controller.public_url
sources: docs/mcp-remote.md, docs/mcp-guide.md, internal/config/mcp.go, internal/mcpremote/service.go, docs/mcp-clients/claude-code-remote.json, docs/mcp-clients/vscode-remote.json, docs/examples/mcp/controller.json
---
The controller can serve MCP itself at `<public_url>/mcp` (Streamable
HTTP). The controller is its own OAuth 2.1 authorization server: a client
discovers it from the `401` challenge, registers (or uses a pre-registered
`client_id`), sends the user to the console consent page, and receives
short-lived tokens limited to the scopes the user approved. Tools and guide
resources are the same as `eridian mcp stdio`.

## Where it works

- **On your network.** `public_url` is just the controller's https
  address as clients reach it; a LAN name such as
  `https://eridian.corp.internal` is fine. Any MCP client that can reach
  that address (an agent on your workstation, a build host on the LAN)
  connects. The controller does not need to be public and does not need
  inbound access from the internet.
- **Over stdio.** On a machine with the `eridian` binary, `eridian mcp
  stdio` needs no endpoint at all (see `mcp-stdio-setup`).
- **Hosted AI apps** (running in someone else's cloud) only connect if
  you choose to expose the address to them yourself, for example through
  your own reverse proxy or tunnel. Eridian never requires this.

## 1. Enable it on the controller

In the console: **Settings › Remote MCP** → turn on **Remote MCP
endpoint** (applies at once; needs your password). It needs an https
`public_url` (**Settings › Listen addresses**), which may be a name on
your own network. Or in the controller's `eridian.json`:

```json
"controller": {
  "listen": "127.0.0.1:7400",
  "public_url": "https://eridian.corp.internal",
  "mcp": {"enabled": true}
}
```

Optional settings: `controller.mcp.allowed_origins` (browser-based
clients), `controller.mcp.access_token_ttl` (1h),
`controller.mcp.refresh_token_ttl` (720h),
`controller.mcp.dynamic_registration` (true) and `controller.mcp.clients`
(pre-registered public clients). Ask `eridian_help` for any of these keys.

## 2. Add it to the client

Claude Code (`.mcp.json`) or another client using `mcpServers`:

```json
{
  "mcpServers": {
    "eridian": {"type": "http", "url": "https://eridian.corp.internal/mcp"}
  }
}
```

VS Code (`.vscode/mcp.json`):

```json
{
  "servers": {
    "eridian": {"type": "http", "url": "https://eridian.corp.internal/mcp"}
  }
}
```

Replace `https://eridian.corp.internal` with `controller.public_url`. The
URL ends in `/mcp`; no header or token goes into the configuration.

A client without dynamic registration needs a pre-registered client
(redirect URIs must be https, or http to a loopback address):

```json
"mcp": {"enabled": true, "dynamic_registration": false,
        "clients": [{"id": "desk-agent", "name": "Desk agent",
                     "redirect_uris": ["http://127.0.0.1/callback"]}]}
```

## 3. Approve on the consent page

The client opens `/oauth/authorize` in the browser. Sign in if asked,
check the client name and redirect host, untick permissions the agent does
not need and approve. Scopes are the API credential permission names; the
default request is read-only. A tool needing a scope you did not grant
answers `insufficient_scope`, and the client can ask again with more.

## 4. Manage connected clients

**My account → Connected MCP clients** lists every grant with its scopes
and last use; revoke one to disconnect that client at once. Disabling or
demoting the user applies to every grant on the next request.

## Troubleshooting

- `401` on every request: the endpoint is off (`controller.mcp.enabled`)
  or the client sent an API credential (`erdk1_…`) instead of an OAuth
  token; MCP tokens and API credentials are not interchangeable.
- `403` "origin not allowed": a browser client's origin is missing from
  `controller.mcp.allowed_origins`.
- The consent page says the redirect is unknown: the client's redirect URI
  is not registered for its `client_id`.
