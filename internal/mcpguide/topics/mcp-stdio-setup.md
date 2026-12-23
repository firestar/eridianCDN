---
id: mcp-stdio-setup
title: Connect an AI client locally (eridian mcp stdio and API credentials)
category: workflow
summary: Run the MCP server as `eridian mcp stdio` on your computer with an API credential in a protected file, and add it to Claude Desktop, Claude Code, VS Code or another MCP client.
keywords: mcp, stdio, local, api credential, erdk1, claude, claude desktop, vscode, cursor, client configuration, mcpServers, credential file, ERIDIAN_API_URL, ERIDIAN_API_CREDENTIAL_FILE, ERIDIAN_API_CA_FILE, ai agent, assistant
related: mcp-remote-setup, accounts-access, env.ERIDIAN_API_URL, env.ERIDIAN_API_CREDENTIAL_FILE, env.ERIDIAN_API_CREDENTIAL, env.ERIDIAN_API_CA_FILE
sources: docs/mcp.md, docs/mcp-guide.md, docs/api-credentials.md, internal/mcpserver/credential.go, internal/mcpserver/stdio.go, internal/cli/mcp.go, docs/mcp-clients/claude-desktop-stdio.json, docs/mcp-clients/vscode-stdio.json
---
`eridian mcp stdio` is the local MCP transport: the client starts the
`eridian` binary, talks JSON-RPC on its stdin/stdout, and the server calls
the controller's API over HTTPS as the owner of one **API credential**.
It serves the same tools and guide resources as the remote endpoint
(see `mcp-remote-setup`).

## 1. Create an API credential

Console: **My account → API credentials → New credential**. Pick a name,
an expiry and only the permissions the agent needs (read-only is the
default; `cluster.edit`, `service.edit`, `customer.edit`/`customer.manage`
allow changes). `credentials.secret_write` lets the agent store secrets and
change the settings that ask for a password in the console;
`share_content.read` lets it read the contents of share files;
`service_log.read` lets it read access logs, which hold personal data of
visitors. None of the three is a default: grant one only when you want that.
The secret (`erdk1_…`) is shown **once**. A credential can
never do more than its owner may do at that moment.

## 2. Store it in a protected file

```
umask 077
mkdir -p ~/.config/eridian
cat > ~/.config/eridian/mcp.credential   # paste, Enter, Ctrl-D
```

On Unix the file must be a regular file with no group or other access
(`chmod 600`); otherwise the server starts with only the status tools and
says why. Never paste the secret into a chat or a client configuration's
arguments.

## 3. Add the server to the client

| Variable | Meaning |
| --- | --- |
| `ERIDIAN_API_URL` | Console/API base URL: `https://…`, or `http://127.0.0.1:7400` on the controller host. |
| `ERIDIAN_API_CREDENTIAL_FILE` | Path of the credential file (preferred). |
| `ERIDIAN_API_CREDENTIAL` | The secret itself, for clients with a secret store; refused together with the file variable. |
| `ERIDIAN_API_CA_FILE` | PEM bundle of a private CA (replaces the system roots). |

Claude Desktop (`claude_desktop_config.json`) or Claude Code (`.mcp.json`):

```json
{
  "mcpServers": {
    "eridian": {
      "command": "eridian",
      "args": ["mcp", "stdio"],
      "env": {
        "ERIDIAN_API_URL": "https://eridian.example.net",
        "ERIDIAN_API_CREDENTIAL_FILE": "/home/YOU/.config/eridian/mcp.credential"
      }
    }
  }
}
```

VS Code (`.vscode/mcp.json`):

```json
{
  "servers": {
    "eridian": {
      "type": "stdio",
      "command": "eridian",
      "args": ["mcp", "stdio"],
      "env": {
        "ERIDIAN_API_URL": "https://eridian.example.net",
        "ERIDIAN_API_CREDENTIAL_FILE": "/home/YOU/.config/eridian/mcp.credential"
      }
    }
  }
}
```

Replace `https://eridian.example.net` with your console address and
`YOU` with your user name; use the full path of `eridian` (or
`eridian.exe` on Windows) if it is not on `PATH`. Add
`"ERIDIAN_API_CA_FILE": "/path/to/ca.pem"` for a private CA.

## 4. Check it

Ask the agent to run `eridian_status` (controller reachable, TLS, API
compatibility, credential valid and expiry) and `eridian_identity` (owner,
role and effective permissions). `eridian_help` lists guide topics and
tool groups; `eridian_discover` lists every tool, including those hidden
because the credential lacks a permission.

## Rotation and revocation

Rotate or revoke the credential on the same console page. After rotating,
write the new secret into the file: the server reads it at start, so
restart the client's server. Changing the owner's role takes effect on the
next tool list refresh (within a minute) and on the controller at once.
