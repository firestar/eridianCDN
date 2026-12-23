import { describe, expect, it } from "vitest";
import { ApiClient, ApiError, checkSchema, codeForStatus, etagFor, fieldMatches, mfaRequired, revisionFromETag } from "./client";

type Call = { url: string; init: RequestInit };

function fakeFetch(respond: (call: Call) => Response | Promise<Response>) {
  const calls: Call[] = [];
  const f = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const call = { url: String(input), init: init ?? {} };
    calls.push(call);
    return respond(call);
  }) as typeof fetch;
  return { f, calls };
}

const json = (status: number, body: unknown, headers: Record<string, string> = {}) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } });

const version = {
  schema: "eridian.version/v1",
  version: "0.1.0",
  commit: "abc",
  build_date: "2026-12-18T00:00:00Z",
  go_version: "go1.26.5",
  platform: { os: "linux", arch: "amd64" },
  api_version: "v1",
  schemas: ["eridian.version/v1"],
  future_field: true,
};

describe("ApiClient", () => {
  it("decodes version and ignores unknown fields", async () => {
    const { f, calls } = fakeFetch(() => json(200, version));
    const v = await new ApiClient({ fetch: f }).version();
    expect(v.version).toBe("0.1.0");
    expect(calls[0]?.url).toBe("/api/v1/version");
    expect(calls[0]?.init.credentials).toBe("same-origin");
  });
  it("sends the console origin on every call (card PD4: per-request cookie mode)", async () => {
    const prev = (globalThis as { location?: unknown }).location;
    (globalThis as { location?: unknown }).location = { origin: "http://10.0.0.5:7400" };
    try {
      const { f, calls } = fakeFetch(() => json(200, version));
      await new ApiClient({ fetch: f }).version();
      expect((calls[0]?.init.headers as Record<string, string>)["X-Eridian-Origin"]).toBe("http://10.0.0.5:7400");
    } finally {
      (globalThis as { location?: unknown }).location = prev;
    }
  });

  it("returns health body on 503 (starting/stopping)", async () => {
    const { f } = fakeFetch(() =>
      json(503, { schema: "eridian.health/v1", status: "stopping", role: "controller", version: "0.1.0" }),
    );
    const h = await new ApiClient({ fetch: f }).health();
    expect(h.status).toBe("stopping");
  });

  it("maps error envelopes to typed ApiError", async () => {
    const { f } = fakeFetch(() =>
      json(412, {
        schema: "eridian.error/v1",
        error: { code: "revision_mismatch", message: "share changed", field: "x", details: { current: "4" } },
      }),
    );
    const err = await new ApiClient({ fetch: f }).get("/api/v1/shares/x").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    const e = err as ApiError;
    expect(e.code).toBe("revision_mismatch");
    expect(e.status).toBe(412);
    expect(e.field).toBe("x");
    expect(e.details?.current).toBe("4");
    expect(e.retryable).toBe(false);
  });

  it("maps non-envelope failures by status", async () => {
    const { f } = fakeFetch(() => new Response("<html>bad gateway</html>", { status: 502 }));
    const e = (await new ApiClient({ fetch: f }).get("/api/v1/x").catch((x: unknown) => x)) as ApiError;
    expect(e.code).toBe("unavailable");
    expect(e.retryable).toBe(true);
    expect(e.offline).toBe(false);
  });

  it("reports network failure as offline", async () => {
    const { f } = fakeFetch(() => {
      throw new TypeError("Failed to fetch");
    });
    const e = (await new ApiClient({ fetch: f }).version().catch((x: unknown) => x)) as ApiError;
    expect(e.code).toBe("unavailable");
    expect(e.offline).toBe(true);
  });

  it("times out with deadline_exceeded", async () => {
    const { f } = fakeFetch(
      ({ init }) =>
        new Promise<Response>((_, reject) => {
          init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
        }),
    );
    const e = (await new ApiClient({ fetch: f, timeoutMs: 10 }).version().catch((x: unknown) => x)) as ApiError;
    expect(e.code).toBe("deadline_exceeded");
  });

  it("reports caller abort as canceled", async () => {
    const { f } = fakeFetch(
      ({ init }) =>
        new Promise<Response>((_, reject) => {
          init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
        }),
    );
    const ctl = new AbortController();
    const p = new ApiClient({ fetch: f }).version(ctl.signal).catch((x: unknown) => x);
    ctl.abort();
    expect(((await p) as ApiError).code).toBe("canceled");
  });

  it("rejects a newer major schema", async () => {
    const { f } = fakeFetch(() => json(200, { ...version, schema: "eridian.version/v2" }));
    const e = (await new ApiClient({ fetch: f }).version().catch((x: unknown) => x)) as ApiError;
    expect(e.code).toBe("unsupported_schema");
  });

  it("sends JSON body, If-Match and query; reads ETag revision", async () => {
    const { f, calls } = fakeFetch(() => json(200, { schema: "eridian.node/v1" }, { ETag: '"8"' }));
    const res = await new ApiClient({ fetch: f, baseUrl: "https://ctl.example/" }).request("PATCH", "/api/v1/nodes/n", {
      body: { name: "a" },
      ifMatch: 7,
      query: { dry_run: true, skip: undefined },
      schema: "eridian.node/v1",
    });
    expect(res.revision).toBe(8);
    const c = calls[0]!;
    expect(c.url).toBe("https://ctl.example/api/v1/nodes/n?dry_run=true");
    const h = c.init.headers as Record<string, string>;
    expect(h["If-Match"]).toBe('"7"');
    expect(h["Content-Type"]).toBe("application/json");
    expect(c.init.body).toBe('{"name":"a"}');
  });
});

describe("helpers", () => {
  it("round-trips entity tags like api/v1", () => {
    expect(etagFor(3)).toBe('"3"');
    expect(revisionFromETag('"3"')).toBe(3);
    expect(revisionFromETag('"0"')).toBeNull();
    expect(revisionFromETag('W/"3"')).toBeNull();
    expect(revisionFromETag(null)).toBeNull();
    expect(() => etagFor(0)).toThrow();
  });

  it("checks schemas like api/v1 CheckSchema", () => {
    expect(checkSchema("eridian.node/v1", "eridian.node/v1")).toBeNull();
    expect(checkSchema("eridian.node/v2", "eridian.node/v1")?.code).toBe("unsupported_schema");
    expect(checkSchema("eridian.event/v1", "eridian.node/v1")?.code).toBe("invalid_argument");
    expect(checkSchema(undefined, "eridian.node/v1")?.code).toBe("invalid_argument");
  });

  it("maps statuses to codes", () => {
    expect(codeForStatus(401)).toBe("unauthenticated");
    expect(codeForStatus(412)).toBe("revision_mismatch");
    expect(codeForStatus(503)).toBe("unavailable");
    expect(codeForStatus(418)).toBe("internal");
  });
});

const session = {
  schema: "eridian.session/v1",
  id: "ses_x",
  csrf_token: "csrf-123",
  user: { schema: "eridian.user/v1", id: "usr_x", email: "o@example.com", display_name: "O", role: "owner", status: "active" },
  created_at: "",
  expires_at: "",
  idle_expires_at: "",
};

describe("sessions and setup wizard", () => {
  it("sends the session CSRF token on writes only, and If-Match with the wizard revision", async () => {
    const { f, calls } = fakeFetch((c) => {
      if (c.url.endsWith("/api/v1/session")) return json(201, session);
      if (c.url.endsWith("/api/v1/setup/join")) return json(200, { schema: "eridian.setup_join/v1", wizard: {}, token: "erdn1.t.p" });
      return json(200, { schema: "eridian.setup_wizard/v1", completed: false, current: "cluster", steps: [], revision: 0, commands: [] });
    });
    const c = new ApiClient({ fetch: f });
    await c.login("o@example.com", "pw");
    await c.wizard();
    await c.nameCluster("West", 0);
    const j = await c.joinFirstServer({ mode: "invitation", expires_in: 600 }, 2);
    expect(j.token).toBe("erdn1.t.p");
    const h = (i: number) => calls[i]!.init.headers as Record<string, string>;
    expect(h(1)["X-CSRF-Token"]).toBeUndefined(); // GET wizard
    expect(h(2)["X-CSRF-Token"]).toBe("csrf-123");
    expect(h(2)["If-Match"]).toBeUndefined(); // creating the cluster
    expect(calls[2]!.init.body).toBe('{"schema":"eridian.cluster_request/v1","name":"West"}');
    expect(h(3)["If-Match"]).toBe('"2"');
    expect(JSON.parse(String(calls[3]!.init.body))).toEqual({ schema: "eridian.setup_join_request/v1", mode: "invitation", expires_in: 600 });
  });

  it("treats 401 on GET session as signed out and forgets the CSRF token", async () => {
    const { f, calls } = fakeFetch((c) =>
      c.init.method === "GET"
        ? json(401, { schema: "eridian.error/v1", error: { code: "unauthenticated", message: "sign in" } })
        : json(201, session),
    );
    const c = new ApiClient({ fetch: f });
    c.setCsrf("stale");
    expect(await c.session()).toBeNull();
    await c.completeSetup(true, 3).catch(() => undefined);
    expect((calls[1]!.init.headers as Record<string, string>)["X-CSRF-Token"]).toBeUndefined();
  });
});

describe("team access (card 20)", () => {
  it("asks for an MFA code, then sends it", async () => {
    const { f, calls } = fakeFetch((c) => {
      const body = JSON.parse(String(c.init.body));
      return body.mfa_code
        ? json(201, session)
        : json(401, {
            schema: "eridian.error/v1",
            error: { code: "unauthenticated", message: "enter the code", field: "mfa_code", details: { mfa_required: "true" } },
          });
    });
    const c = new ApiClient({ fetch: f });
    const err = await c.login("o@example.com", "pw").catch((e: unknown) => e);
    expect(mfaRequired(err)).toBe(true);
    expect(mfaRequired(new ApiError("unauthenticated", "bad", 401))).toBe(false);
    expect(JSON.parse(String(calls[0]!.init.body))).toEqual({ schema: "eridian.login/v1", email: "o@example.com", password: "pw" });
    await c.login("o@example.com", "pw", "123456");
    expect(JSON.parse(String(calls[1]!.init.body)).mfa_code).toBe("123456");
  });

  it("looks up and accepts invitations, keeping the new CSRF token", async () => {
    const inv = { schema: "eridian.team_invitation/v1", id: "tinv_x", email: "n@example.com", role: "viewer", scope: "infrastructure", state: "pending" };
    const { f, calls } = fakeFetch((c) => (c.url.endsWith("/lookup") ? json(200, inv) : c.url.endsWith("/accept") ? json(201, session) : json(200, {})));
    const c = new ApiClient({ fetch: f });
    expect((await c.lookupInvitation("tok")).email).toBe("n@example.com");
    expect(JSON.parse(String(calls[0]!.init.body))).toEqual({ schema: "eridian.team_invitation_token/v1", token: "tok" });
    await c.acceptInvitation({ token: "tok", password: "a long password" });
    expect(JSON.parse(String(calls[1]!.init.body)).schema).toBe("eridian.team_invitation_accept/v1");
    await c.logout();
    expect((calls[2]!.init.headers as Record<string, string>)["X-CSRF-Token"]).toBe("csrf-123");
  });
});

describe("member API credentials (card MCP3)", () => {
  it("lists and revokes a member's credentials on the team.manage routes with CSRF", async () => {
    const cred = { schema: "eridian.api_credential/v1", id: "apic_1", user_id: "usr_a b", name: "CI", permissions: [], effective_permissions: [], hint: "abcd", state: "active" };
    const { f, calls } = fakeFetch((c) =>
      c.url.endsWith("/session") ? json(201, session) : c.init.method === "DELETE" ? new Response(null, { status: 204 }) : json(200, { schema: "eridian.page/v1", items: [cred] }),
    );
    const c = new ApiClient({ fetch: f });
    await c.login("o@example.com", "pw");
    const list = await c.userAPICredentials("usr_a b");
    expect(list.map((x) => x.id)).toEqual(["apic_1"]);
    expect(calls[1]!.url).toContain("/api/v1/users/usr_a%20b/api-credentials");
    expect(calls[1]!.init.method).toBe("GET");
    await c.revokeUserAPICredential("usr_a b", "apic_1");
    expect(calls[2]!.url).toContain("/api/v1/users/usr_a%20b/api-credentials/apic_1");
    expect(calls[2]!.init.method).toBe("DELETE");
    expect((calls[2]!.init.headers as Record<string, string>)["X-CSRF-Token"]).toBe("csrf-123");
  });
});

describe("field errors", () => {
  it("matches an indexed element to the field that edits its list", () => {
    expect(fieldMatches("domains", "domains")).toBe(true);
    expect(fieldMatches("domains[0]", "domains")).toBe(true);
    expect(fieldMatches("targets.site_ids[12]", "targets.site_ids")).toBe(true);
    expect(fieldMatches("matrix[1][2]", "matrix")).toBe(true);
    // A row's own field is addressed exactly.
    expect(fieldMatches("origin.endpoints[0].url", "origin.endpoints")).toBe(false);
    expect(fieldMatches("origin.endpoints[0].url", "origin.endpoints[0].url")).toBe(true);
    // Not a prefix match: other fields and malformed indexes stay apart.
    expect(fieldMatches("domains_extra", "domains")).toBe(false);
    expect(fieldMatches("domains[x]", "domains")).toBe(false);
    expect(fieldMatches("domains[0]", "domain")).toBe(false);
    expect(fieldMatches(undefined, "domains")).toBe(false);
    expect(fieldMatches("domains[0]", "")).toBe(false);
  });
});