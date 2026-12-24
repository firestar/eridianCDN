# MCP end-to-end verification

Date: 2026-12-19. linux/amd64,
binary `0.0.0-dev` (test binary re-executed as `eridian`). Isolated
fixtures only: loopback listeners, temp data directories, fixture accounts
and fixture secrets. No cloud, DNS, deployment or real data.

## How to re-run

```
go test ./internal/e2e/ -run TestMCPEndToEnd -count=1 -v
ERIDIAN_EVIDENCE_DIR=/some/dir go test ./internal/e2e/ -run TestMCPEndToEnd   # keeps evidence.json + controller.log
```

`TestMCPStdioExternal` drives `eridian mcp stdio` against a controller
started elsewhere (e.g. `go run ./tools/mcpfixture`) with a credential made
in the browser: set `ERIDIAN_E2E_API_URL`, `ERIDIAN_E2E_CREDENTIAL_FILE`
(chmod 600) and optionally `ERIDIAN_E2E_EXPECT` / `ERIDIAN_E2E_HIDDEN`
(comma-separated tool names).

## TestMCPEndToEnd (one controller process, real modules, real SDK clients)

| Step | Result |
| --- | --- |
| Controller | `eridian run` with `controller.mcp.enabled`, `config validate` exit 0; owner, customers Acme/Bravo, Acme-scoped operator and viewer, infrastructure operator via invitations |
| Credentials | Created through the console API (session, CSRF, password); wrong password refused; viewer cannot grant `customer.edit`; list never carries the secret; a bearer credential cannot list credentials |
| stdio | `eridian mcp stdio` started exactly as `docs/mcp-clients/claude-desktop-stdio.json` and `vscode-stdio.json` configure it, chmod 600 credential file: 32 tools for a 4-grant credential; ungranted tools hidden; identity correct |
| Guide | search "connect claude with an api credential" → `mcp-stdio-setup`, `mcp-remote-setup`; tool pages report availability/missing permission; key `controller.mcp.enabled`; setup resources readable |
| Config accuracy | `eridian_config_check` of the running controller's file: valid, `controller.mcp.enabled` = file/true, `access_token_ttl` default 1h; `docs/examples/mcp/controller.json` valid; MCP without `public_url` invalid with the same key `config validate` reports |
| Confirmation | Preview changes nothing; forged and argument-changed codes refused (`field=confirm`); code applies once; reuse refused; another credential's code refused; stdio code refused on the remote endpoint |
| DNS (1.3.0, card D7) | Credential with `dns.read` + `dns.edit` over stdio: DNS tools listed, nameserver switch hidden (no `cluster.edit`); hosted domain created; a 61-set change set previewed (nothing written) and applied with its code as history entry 1; records paged 20 at a time; zone file export re-imported as a no-op; undo preview reverses 61 sets; guide topic `dns-hosting` and search for port 53 → `troubleshoot-dns`; delete applied only with its code. No DNS query leaves the host |
| Restricted users | Acme-scoped operator/viewer see only Acme; reading or suspending Bravo refused; infrastructure tools hidden (calling one: unknown tool); viewer has no write tools |
| Demotion | Operator demoted to viewer: a code issued before the demotion is refused by the controller (`permission_denied`); identity drops `customer.edit` and warns; tool list follows |
| Revocation | Credential revoked in the console API: the running stdio server's next call is `unauthenticated`; `eridian_status` explains |
| Expiry | Stored expiry moved into the past with the controller stopped; after restart the still-running stdio server's call is `unauthenticated`; console lists it `expired` |
| Remote OAuth | Anonymous `/mcp` → 401 with `resource_metadata`; API credential on `/mcp` → 401; SDK clients register dynamically, PKCE S256 + `resource`, consent via the console API; scoped tool lists; customer isolation; remote confirmation applied |
| Remote revoke | Grant on My account (last use, no token); revoking it ends the session; disabling the user ends its grant |
| Audit/redaction | `api_credential.created/revoked`, `mcp.client_registered`, `mcp.grant_created/revoked` events present; 16 secrets (password, invitation tokens, credentials, access/refresh tokens, confirmation codes) absent from event log, controller log and every stdio stderr |
| Shutdown | SIGTERM with an open remote MCP session: exit 0 in 9 ms |

Run time about 3.6 s (2.3 s before the DNS step).

## Browser (packaged console, `go run ./tools/mcpfixture`, desktop 1280×720 and mobile 375×812)

- My account → API credentials: created "browser agent" (read-only
  defaults, expiry via select "7 days", password re-auth); secret shown
  once with Copy and an "I stored this secret" gate before Done.
- That browser-created secret, in a chmod 600 file, worked through
  `eridian mcp stdio` (`TestMCPStdioExternal`: 30 tools, effective
  `audit.read team.read cluster.read customer.read service.read`,
  `eridian_fleet_list`, guide search). The console then showed "last used
  … from 127.0.0.1", no secret on the page.
- Revoked on mobile (Revoke → Confirm revoke); the same stdio run then got
  `unauthenticated` with the rotate/create hint.
- Consent page: client name with "self-registered" badge, redirect host,
  resource; unticking `cluster.edit` → callback `scope=cluster.read
  service.read`; Deny → `error=access_denied`; foreign redirect URI →
  "Cannot authorize this client", nothing sent.
- Connected MCP clients: Disconnect → Confirm disconnect → status "Fixture
  agent disconnected. Its tokens stop working at once."; access history
  lists the events.
- `npm run build` reproduced the embedded bundle byte-for-byte
  (`index-CksW_Pm_.js`, `index-JUBQayE4.css`).

## Gaps (not fixed here)

- Remote OAuth E2E runs over loopback `http` (`public_url`
  `http://127.0.0.1:…`); the https issuer path is covered only by
  `internal/mcpremote` unit tests on `httptest` TLS.
- Expiry is exercised by editing the stored `expires_at` (minimum lifetime
  is one day), not by waiting.
- The stdio tool list follows a demotion only on the next identity
  refresh (≤ 60 s or `eridian_identity`); until then a preview of a
  now-forbidden change can still return a code, which the controller
  refuses on apply. Documented behavior.
- Two grants for clients with the same self-chosen name get identical
  "Disconnect <name>" button labels on My account (distinguishable only by
  the visible dates).
- `go vet ./internal/roles/controller/` reports a pre-existing unkeyed
  struct literal in `agent_settings_routes_test.go:191` (not touched).
- No real third-party MCP client (Claude Desktop, VS Code) was run; their
  configs were exercised through the official Go SDK client with the
  shipped sample files.
