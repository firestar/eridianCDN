import { describe, expect, it } from "vitest";
import { approvedScopes, disconnectNames, preselectedScopes, requestFromQuery, revokeReasonText, sortGrants, type MCPGrant } from "./api";

describe("consent request", () => {
  it("carries the query parameters as received, optional ones only when present", () => {
    const r = requestFromQuery(
      "response_type=code&client_id=mcpc_x&redirect_uri=http%3A%2F%2F127.0.0.1%3A5%2Fcb&code_challenge=abc&code_challenge_method=S256&state=s%201",
    );
    expect(r).toEqual({
      schema: "eridian.oauth_authorization_request/v1",
      response_type: "code",
      client_id: "mcpc_x",
      redirect_uri: "http://127.0.0.1:5/cb",
      code_challenge: "abc",
      code_challenge_method: "S256",
      state: "s 1",
    });
    expect("scope" in r).toBe(false);
  });

  it("grants only checked scopes the account holds", () => {
    const choices = [
      { name: "cluster.read", requested: true, held: true },
      { name: "cluster.edit", requested: true, held: false },
      { name: "service.read", requested: false, held: true },
    ];
    expect(approvedScopes(choices, new Set(["cluster.read", "cluster.edit"]))).toEqual(["cluster.read"]);
    expect(approvedScopes(choices, new Set())).toEqual([]);
  });

  it("ticks requested scopes the account holds, but never the sensitive ones", () => {
    const choices = [
      { name: "cluster.read", requested: true, held: true },
      { name: "cluster.edit", requested: true, held: false },
      { name: "service.read", requested: false, held: true },
      { name: "share_content.read", requested: true, held: true },
      { name: "credentials.secret_write", requested: true, held: true },
    ];
    expect(preselectedScopes(choices)).toEqual(["cluster.read"]);
    // Ticked by hand, it is granted.
    expect(approvedScopes(choices, new Set(["cluster.read", "share_content.read"]))).toEqual(["cluster.read", "share_content.read"]);
  });
});

describe("connected clients", () => {
  const g = (id: string, state: MCPGrant["state"], created: string): MCPGrant => ({
    schema: "eridian.mcp_grant/v1",
    id,
    user_id: "usr_x",
    client_id: "c",
    client_name: id,
    client_kind: "registered",
    redirect_host: "127.0.0.1",
    scopes: [],
    effective_scopes: [],
    state,
    created_at: created,
    expires_at: created,
  });
  it("lists active first, newest first", () => {
    const out = sortGrants([g("a", "revoked", "2026-01-03"), g("b", "active", "2026-01-01"), g("c", "active", "2026-01-02")]);
    expect(out.map((x) => x.id)).toEqual(["c", "b", "a"]);
  });
  it("explains revocations", () => {
    expect(revokeReasonText("refresh_token_reuse")).toContain("used twice");
    expect(revokeReasonText("revoked_by_user")).toBe("disconnected by you");
  });
  it("gives every Disconnect button a unique accessible name", () => {
    const named = (id: string, name: string, created: string) => ({ ...g(id, "active", created), client_name: name });
    const day = (iso: string) => iso.slice(0, 10);
    const out = disconnectNames(
      [
        named("mcpg_aaaaaa111111", "Claude", "2026-01-01T10:00:00Z"),
        named("mcpg_bbbbbb222222", "Claude", "2026-01-02T10:00:00Z"),
        named("mcpg_cccccc333333", "Claude", "2026-01-02T11:00:00Z"),
        named("mcpg_dddddd444444", "Cursor", "2026-01-02T11:00:00Z"),
      ],
      day,
    );
    expect(out.get("mcpg_dddddd444444")).toBe("Disconnect Cursor");
    expect(out.get("mcpg_aaaaaa111111")).toBe("Disconnect Claude, approved 2026-01-01");
    expect(out.get("mcpg_bbbbbb222222")).toBe("Disconnect Claude, approved 2026-01-02, grant …222222");
    expect(out.get("mcpg_cccccc333333")).toBe("Disconnect Claude, approved 2026-01-02, grant …333333");
    expect(new Set(out.values()).size).toBe(4);
  });
});
