# Eridian MCP server — core, registry and local stdio

Source: `internal/mcpserver/` (core), `internal/cli/mcp.go` (`eridian mcp stdio`),
controller route `GET /api/v1/credential` (`internal/auth/credentials_http.go`).
SDK: the official `github.com/modelcontextprotocol/go-sdk` (pinned in `go.mod`).

Related: [mcp-guide.md](mcp-guide.md) · [mcp-remote.md](mcp-remote.md) ·
[mcp-fleet.md](mcp-fleet.md) · [mcp-delivery.md](mcp-delivery.md) ·
[api-credentials.md](api-credentials.md).

## Running it locally

```
eridian mcp stdio [--url URL] [--credential-file FILE] [--ca-file FILE] [--log-level info]
```

| Setting | Flag | Environment | Notes |
| --- | --- | --- | --- |
| Controller URL | `--url` | `ERIDIAN_API_URL` | Console/API base URL. `https://…`, or `http://` only to a loopback address (`127.0.0.1`, `::1`, `localhost`) on the controller host. No user info, query or fragment; a path prefix (reverse proxy) is kept. |
| API credential | `--credential-file` | `ERIDIAN_API_CREDENTIAL_FILE`, else `ERIDIAN_API_CREDENTIAL` | The secret (`erdk1_…`) comes only from a file or the environment, never a flag or a tool argument. On Unix the file must be a regular file with no group/other access (`chmod 600`). Setting a file and the variable together is refused. The variable is removed from the process environment after it is read. |
| CA bundle | `--ca-file` | `ERIDIAN_API_CA_FILE` | PEM bundle that replaces the system roots (private CA). TLS is always verified (TLS 1.2+); there is no insecure mode. |

stdout carries only the protocol (newline-delimited JSON-RPC); diagnostics
go to stderr. Exit codes: 0 when the client closes stdin, 2 usage, 3 bad
URL or CA file, 1 other failures.

A missing, malformed, insecure or rejected credential does **not** stop the
server: it starts with only `eridian_status`, `eridian_identity` and
`eridian_discover`, which explain the problem and how to fix it.

Example client entry (Claude Desktop/Code style):

```json
{"mcpServers": {"eridian": {
  "command": "eridian", "args": ["mcp", "stdio"],
  "env": {"ERIDIAN_API_URL": "https://eridian.example.net",
          "ERIDIAN_API_CREDENTIAL_FILE": "/home/me/.config/eridian/mcp.credential"}}}}
```

Create the credential in the console (My account → API credentials), save it
with `umask 077; cat > ~/.config/eridian/mcp.credential`, and grant only
what the agent needs (the default is read-only). The `erdk1_` prefix is the
credential format and is unchanged. `credentials.secret_write` lets the agent
store secrets and change re-auth settings; `share_content.read` lets it read the
contents of share files; `service_log.read` lets it read access logs, which hold
personal data of visitors. None of them is ever granted by default.

Agents should start with `eridian_status`, `eridian_identity` and the guide topic
`workflow-mcp-publish` (`eridian_help`).

## Destination and TLS rules

The client (`mcpserver.Client`) talks only to the configured origin:

- redirects are refused (`failed_precondition`), so the bearer never
  follows a `Location`;
- `HTTP(S)_PROXY` is ignored;
- tool code passes fixed paths; `checkPath` accepts only clean paths under
  `/api/v1/` (or `/healthz`) and refuses `..`, `//`, `?`, `#`, backslashes
  and escaped slashes; IDs from tool input go through `PathEscape`;
- answers are capped at 8 MiB; requests time out after 30 s;
- certificate failures are `unavailable` with `retryable: false` and a hint
  naming `ERIDIAN_API_CA_FILE`.

## Identity: `GET /api/v1/credential`

API credentials cannot call `/api/v1/me`, so the controller has one route
only a bearer credential may call (browser sessions get `403`):

```json
{"schema":"eridian.credential_identity/v1",
 "credential":{…eridian.api_credential/v1, never the secret…},
 "user":{…eridian.user/v1 of the owner…},
 "server_time":"…"}
```

`credential.effective_permissions` (grants ∩ the owner's current
permissions) drives discovery.

## Tools served by the core

| Tool | Needs | Result |
| --- | --- | --- |
| `eridian_identity` | — | credential (ID, name, hint, state, expiry, grants, effective permissions), owner (role, scope, customers), credential source, warnings (expiring within 14 days, grants the owner lost). Re-reads the identity. |
| `eridian_status` | — | server version/transport; controller URL, TLS, custom CA, reachability, latency, version, `api_compatible`, health; credential configured/valid/state/expiry/error; tool counts. Works without a credential. |
| `eridian_discover` | — | every registered tool with group, permissions, read-only/destructive, `available`, `missing`, `reason`. Filters `group` (enum), `available_only`; paginated (`cursor`, `limit` 1–200, default 50). |

All results are JSON (structured content plus the same JSON as text) and
carry `_meta["eridian/audit"]`.

## Permission-aware discovery

`tools/list` contains only tools whose `Permissions` are all in the
credential's effective permissions (anonymous tools always). The identity
is re-read when it is older than one minute before any list, call or
resource read, after `eridian_identity`/`eridian_status`, and right after
a call fails with `unauthenticated` or `permission_denied`. Tools are then
added or removed and the SDK sends `notifications/tools/list_changed`. A
hidden tool called anyway is an unknown tool; a tool whose permission
disappeared between list and call gets a structured `permission_denied`.
The controller enforces permissions on every request regardless.

## Structured errors

A failed call is `isError: true` with one text item holding:

```json
{"error":{"code":"permission_denied","message":"this API credential is not granted cluster.edit",
          "field":"…","details":{"permission":"cluster.edit","http_status":"403"},
          "retryable":false,"hint":"This needs cluster.edit. …"},
 "audit":{"request_id":"mcp_…","tool":"…","transport":"stdio","credential_id":"apic_…","actor_user_id":"usr_…"}}
```

`code` is the controller's stable code (`api/v1/errors.go`). Only
`*apiv1.Error` messages are passed through; anything else becomes
`internal error`. Invalid arguments (schema validation, unknown fields) are
`invalid_argument`.

## Audit context

Each call gets a request ID (`mcp_<16 hex>`). It is sent to the controller
as `X-Request-Id`, the `User-Agent` is `eridian-mcp/<version> (<transport>;
tool=<name>)`, it is returned in `_meta["eridian/audit"]` and in error
bodies, and one stderr log line records tool, request ID, transport,
credential ID, outcome code and duration — never arguments or secrets. The
controller records writes with the owner as actor and denials as
`access.denied` with `via_id` = the credential ID.

## Secret handling

- `mcpserver.Secret` formats, logs and marshals as `[redacted]`.
- `Register` panics if any input property (at any depth) is named like a
  secret (`password`, `token`, `secret`, `credential`, `api_key`,
  `authorization`, `cookie`, `otp`, …). The only exception is a top-level
  property the tool lists in `ToolSpec.SecretInputs` (today `secret_data` of
  `eridian_credential_change` and `private_key_pem` of
  `eridian_certificate_change`): it is write-only, never logged, input errors do
  not echo it, and a result or error that contains it is withheld. The
  controller accepts `secret_data` only with `credentials.secret_write`.
- Results and resource contents containing the configured secret or
  anything shaped like `erdk1_…` are withheld (`internal`, "result was
  withheld").
- Error messages about credential files and malformed secrets never echo
  the value.

## Adding tools

```go
// A feature package exports a Module:
func Tools(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_fleet_list", Title: "List servers", Group: mcpserver.GroupFleet,
		Description: "…", Permissions: []string{"cluster.read"}, ReadOnly: true,
		Schema: mcpserver.PageSchema, // bounds cursor/limit
	}, func(ctx context.Context, c *mcpserver.Call, in ListIn) (mcpserver.Page[Node], error) {
		return mcpserver.ListControllerPage[Node](ctx, c.Controller, "/api/v1/fleet", q, in.Cursor, in.Limit)
	})
	r.AddResource(mcpserver.ResourceSpec{Template: &mcp.ResourceTemplate{…}, Anonymous: true, Read: …})
	r.AddInstructions("…")
}
```

- **Tools**: `Register[In, Out]` infers the input schema from `In` (a
  struct; `jsonschema:"…"` tags give descriptions; unknown fields are
  rejected) and the output schema from `Out` when it is a struct.
  `ToolSpec.Permissions` must be grantable permissions
  (`mcpserver.KnownPermissions`, tested against
  `auth.GrantablePermissions`). Use `c.Controller.Call` with
  `mcpserver.Request{Method, Path, Query, Body, IfMatch}`; errors from the
  controller are already typed.
- **Guide**: `mcpguide.Tools` registers `eridian_help`,
  `eridian_config_check` and the `eridian://guide/…` resources (last in
  `internal/mcpmodules`, so it writes a page for every tool). Tool pages
  use `Registry.ToolDocs()`; examples are checked with
  `Registry.ValidateArguments`. See [mcp-guide.md](mcp-guide.md), which also
  has the stdio and remote client setup with sample configurations
  (`docs/mcp-clients/`).
- **Wiring**: add modules to the list in `internal/mcpmodules/modules.go`.
  Both `eridian mcp stdio` (`internal/cli/mcp.go`) and the controller's
  remote endpoint read it, so every tool is served on both transports.
- **Remote transport**: `internal/mcpremote` builds one `Registry` at
  start-up and calls `reg.NewServer` per Streamable HTTP session with an
  in-process `mcpserver.HandlerController` (no token passthrough) and an
  identity derived from the OAuth grant. Tools need no changes:
  `c.Controller.Call` works the same. See [mcp-remote.md](mcp-remote.md).

## Tests

```
go test ./internal/mcpserver ./internal/cli ./internal/roles/controller
```

- `internal/mcpserver/e2e_test.go` — SDK client against the real controller
  handler: grant-filtered `tools/list`, identity, status, discovery,
  owner-attributed writes, secret-shaped output withheld, revocation
  mid-session, `list_changed` notifications.
- `internal/mcpserver/core_test.go` — credential parsing and file mode,
  `Secret` formatting, URL and path rules, TLS with and without a CA file,
  redirect refusal, error decoding, pagination.
- `internal/cli/mcp_test.go` — `eridian mcp stdio` over pipes with the SDK
  client; config errors and exit codes.
- `internal/roles/controller/credential_routes_test.go` — `GET /api/v1/credential`.
