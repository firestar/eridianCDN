import { describe, expect, it } from "vitest";
import { certCovers, SCENARIOS, type ServiceRequest } from "./api";
import { strategyOf } from "./Rollouts";
import { holdsFileText, PROXY_NA, requestPath, utilization } from "./RouteTest";
import {
  edgeTargets,
  emptyForm,
  fromRequest,
  listenerText,
  lookupState,
  missing,
  newEndpoint,
  neverServes,
  nameServiceInMessage,
  originSummary,
  parseTestUrl,
  proxyCacheOff,
  readyEdges,
  serviceHref,
  servicesOfShare,
  serviceStatus,
  toRequest,
  ttlText,
  zoneTestHref,
} from "./serviceModel";
import { subjectHref } from "../ops/model";

const proxy: ServiceRequest = {
  name: "media",
  domains: ["media.example.com"],
  path_prefix: "/v/",
  listeners: ["http", "https"],
  origin: {
    kind: "proxy",
    endpoints: [
      { name: "primary", kind: "upstream", url: "https://origin.example.com/media", host_header: "origin.example.com", timeout_seconds: 30 },
      { name: "archive", kind: "object", url: "https://s3.eu-west-1.amazonaws.com", bucket: "media-archive", region: "eu-west-1", key_prefix: "v1", credential_ref: "archive-ro" },
    ],
    health_check: { path: "healthz", interval_seconds: 10, unhealthy_threshold: 3 },
  },
  targets: { site_ids: ["site_a"], node_ids: ["node_b"], exclude_node_ids: ["node_c"] },
  policy_ttl_seconds: 600,
  cache: { default_ttl_seconds: 300, max_ttl_seconds: 86400, query: "allowlist", query_params: ["w", "h"], key_headers: ["Accept-Language"], max_object_bytes: 1024, stale_if_error_seconds: 60 },
  tls: { certificate_id: "crt_x", redirect_http: true, http2: true, http3: true },
  customer_id: "cust_1",
};

describe("service form model", () => {
  it("round-trips a proxy service with cache, TLS and placement", () => {
    expect(toRequest(fromRequest(proxy))).toEqual(proxy);
  });

  it("round-trips a share service and drops proxy-only fields", () => {
    const share: ServiceRequest = {
      name: "site",
      domains: ["cdn.example.com"],
      path_prefix: "/",
      listeners: ["http"],
      origin: { share_id: "shr_1", path: "public" },
      targets: { group_ids: ["grp_1"] },
      index_document: "index.html",
    };
    expect(toRequest(fromRequest(share))).toEqual(share);
    const f = fromRequest(share);
    f.cacheOn = true; // ignored for share origins
    f.tlsH2 = true; // ignored without https
    expect(toRequest(f)).toEqual(share);
  });

  it("normalizes input and omits defaults", () => {
    const f = emptyForm();
    Object.assign(f, { name: " a ", domains: "a.example.com, b.example.com", share: "shr_1", sub: "/x/y/", sites: ["site_1"], prefix: "" });
    const r = toRequest(f);
    expect(r).toEqual({
      name: "a",
      domains: ["a.example.com", "b.example.com"],
      path_prefix: "/",
      listeners: ["http"],
      origin: { share_id: "shr_1", path: "x/y" },
      targets: { site_ids: ["site_1"] },
      index_document: "index.html",
      // A new service starts with compression on (contract v47 section 14); nothing else is added.
      compression: { mode: "gzip_br" },
    });
  });

  it("redirect needs both listeners", () => {
    const f = fromRequest(proxy);
    f.listeners = ["https"];
    expect(toRequest(f).tls).toEqual({ certificate_id: "crt_x", http2: true, http3: true });
  });

  it("lists what blocks submitting", () => {
    expect(missing(emptyForm())).toEqual(["a name", "a domain", "a share", "a target"]);
    const f = fromRequest(proxy);
    expect(missing(f)).toEqual([]);
    f.endpoints = [...f.endpoints, newEndpoint("upstream", 3)];
    expect(missing(f)).toEqual(["an endpoint name and URL"]);
  });

  it("summarizes origins", () => {
    expect(originSummary(proxy, (id) => id)).toBe("Proxy · primary (https://origin.example.com/media) → archive (bucket media-archive)");
    expect(originSummary({ origin: { share_id: "shr_1", path: "p" } }, () => "Media")).toBe("Share Media / p");
  });
});

describe("rollout strategy", () => {
  it("builds stages with canaries and omits defaults", () => {
    expect(
      strategyOf(
        [
          { percent: "0", nodes: ["node_a"] },
          { percent: "50", nodes: [] },
          { percent: "100", nodes: [] },
        ],
        { manual: false, bake: "60", timeout: "", maxFailed: "0", disconnected: "skip" },
      ),
    ).toEqual({ stages: [{ percent: 0, node_ids: ["node_a"] }, { percent: 50 }, { percent: 100 }], bake_seconds: 60, disconnected: "skip" });
    expect(strategyOf([{ percent: "100", nodes: [] }], { manual: true, bake: "", timeout: "120", maxFailed: "2", disconnected: "wait" })).toEqual({
      stages: [{ percent: 100 }],
      manual: true,
      stage_timeout_seconds: 120,
      max_failed_nodes: 2,
      disconnected: "wait",
    });
  });
});

describe("route test helpers", () => {
  it("matches certificate names like api/v1 CertificateCovers", () => {
    expect(certCovers(["*.example.com"], "a.example.com")).toBe(true);
    expect(certCovers(["*.example.com"], "example.com")).toBe(false);
    expect(certCovers(["*.example.com"], "a.b.example.com")).toBe(false);
    expect(certCovers(["CDN.example.com."], "cdn.example.com")).toBe(true);
  });

  it("encodes listing paths for requests", () => {
    expect(requestPath("/share/a b/ü.jpg")).toBe("/share/a%20b/%C3%BC.jpg");
    expect(requestPath("/share/dir/")).toBe("/share/dir/");
  });

  it("computes utilization", () => {
    expect(utilization({ bytes_per_second: 50, capacity_bytes_per_second: 200 })).toBe(25);
    expect(utilization({ bytes_per_second: 500, capacity_bytes_per_second: 200 })).toBe(100);
    expect(utilization({})).toBeNull();
  });

  it("renders replica-index columns as n/a for proxy routes", () => {
    expect(holdsFileText({ holds_file: true }, true)).toBe(PROXY_NA);
    expect(holdsFileText({ holds_file: false }, true)).toBe("n/a (proxy)");
    expect(holdsFileText({ holds_file: true }, false)).toBe("Yes");
    expect(holdsFileText({ holds_file: false }, false)).toBe("No");
  });

  it("offers every simulation scenario of api/v1", () => {
    expect(SCENARIOS.map((s) => s.value)).toEqual(["", "edge_offline", "edge_stale", "site_unavailable", "lookup_offline"]);
  });

  it("names the other service of a refusal only when the user may see it", () => {
    const msg = "http://media.route.test/ is already bound by service svc_01aaa";
    const visible = [{ id: "svc_01aaa", name: "media" }];
    expect(nameServiceInMessage(msg, "svc_01aaa", visible)).toBe("http://media.route.test/ is already bound by service “media”");
    // Another customer's service is not in the list: its ID stays, no name appears.
    expect(nameServiceInMessage(msg, "svc_01aaa", [{ id: "svc_01bbb", name: "mine" }])).toBe(msg);
    expect(nameServiceInMessage(msg, undefined, visible)).toBe(msg);
    expect(nameServiceInMessage("domains: at least one is required", "svc_01aaa", visible)).toBe("domains: at least one is required");
  });

  it("knows a proxy service without an edge cache, the default of a new one", () => {
    // The form's default is unchanged: caching starts off.
    const fresh = toRequest({ ...emptyForm(), originKind: "proxy", endpoints: [newEndpoint()] });
    expect(fresh.cache).toBeUndefined();
    expect(proxyCacheOff(fresh)).toBe(true);
    expect(proxyCacheOff(toRequest({ ...emptyForm(), originKind: "proxy", endpoints: [newEndpoint()], cacheOn: true }))).toBe(false);
    expect(proxyCacheOff(proxy)).toBe(false);
    // A share service has no edge cache to speak of.
    expect(proxyCacheOff(toRequest(emptyForm()))).toBe(false);
  });

  it("deep-links services and finds the services publishing a share", () => {
    expect(serviceHref("svc 1")).toBe("/delivery?service=svc%201#services");
    expect(serviceHref("svc_1", "zones")).toBe("/zones?service=svc_1#zones");
    expect(zoneTestHref("zone 1")).toBe("/zones?zone=zone+1#test");
    expect(zoneTestHref()).toBe("/zones#test");
    expect(subjectHref({ kind: "service", id: "svc_1" })).toBe("/delivery?service=svc_1#services");
    const list = [
      { name: "web", origin: { share_id: "sh_a" } },
      { name: "assets", origin: { kind: "share" as const, share_id: "sh_a" } },
      { name: "other", origin: { share_id: "sh_b" } },
      { name: "proxy", origin: { kind: "proxy" as const, share_id: "sh_a" } },
    ];
    expect(servicesOfShare(list, "sh_a").map((s) => s.name)).toEqual(["assets", "web"]);
    expect(servicesOfShare(list, "sh_none")).toEqual([]);
  });

  it("summarizes listeners, lifetimes and service state", () => {
    expect(listenerText({ listeners: ["http"] })).toBe("HTTP");
    expect(listenerText({ listeners: ["http", "https"] })).toBe("HTTP + HTTPS");
    expect(listenerText({ listeners: ["http", "https"], tls: { redirect_http: true } })).toBe("HTTP → HTTPS");
    expect(listenerText({ listeners: ["https"] })).toBe("HTTPS");
    expect([45, 300, 3600, 172800].map(ttlText)).toEqual(["45 s", "5 min", "1 h", "2 d"]);
    const t = (...states: string[]) => states.map((state) => ({ state }));
    expect(serviceStatus(undefined).text).toBe("Checking");
    expect(serviceStatus({ serving: 2, targets: t("serving", "serving"), suspended: "overdue" })).toEqual({ text: "Suspended", tone: "bad" });
    expect(serviceStatus({ serving: 0, targets: [] }).text).toBe("No targets");
    expect(serviceStatus({ serving: 0, targets: t("held") }).tone).toBe("bad");
    expect(serviceStatus({ serving: 1, targets: t("serving", "draining") }).text).toBe("Partly serving");
    expect(serviceStatus({ serving: 2, targets: t("serving", "serving") })).toEqual({ text: "Serving", tone: "good" });
  });

  it("leaves servers without the edge role out of the ready count and the status", () => {
    // SFO and LAX: three edges and the two lookups of the site.
    const targets = ["serving", "not_edge", "serving", "not_edge", "serving"].map((state, i) => ({ state, node_id: `n${i}` }));
    expect(edgeTargets(targets).map((x) => x.node_id)).toEqual(["n0", "n2", "n4"]);
    expect(readyEdges({ serving: 3, targets })).toEqual({ serving: 3, total: 3 });
    expect(serviceStatus({ serving: 3, targets })).toEqual({ text: "Serving", tone: "good" });
    expect(readyEdges({ serving: 2, targets: [...targets.slice(0, 4), { state: "held", node_id: "n4" }] })).toEqual({ serving: 2, total: 3 });
    expect(serviceStatus({ serving: 2, targets: [...targets.slice(0, 4), { state: "held", node_id: "n4" }] }).text).toBe("Partly serving");
    // Only lookups selected: nothing can serve.
    expect(serviceStatus({ serving: 0, targets: [{ state: "not_edge" }] })).toEqual({ text: "No targets", tone: "warn" });
  });

  it("leaves servers excluded on purpose out too, while blocked edges still count", () => {
    const t = (...states: string[]) => states.map((state) => ({ state }));
    // Two edges serve, one is excluded by the placement: a healthy service.
    expect(readyEdges({ serving: 2, targets: t("serving", "serving", "excluded") })).toEqual({ serving: 2, total: 2 });
    expect(serviceStatus({ serving: 2, targets: t("serving", "serving", "excluded") })).toEqual({ text: "Serving", tone: "good" });
    expect(serviceStatus({ serving: 0, targets: t("excluded", "not_edge") }).text).toBe("No targets");
    // Held, draining, in maintenance, not approved, without the share or its folder: meant to serve, so they count.
    for (const s of ["held", "draining", "maintenance", "not_approved", "no_member", "folder_unavailable"]) {
      expect(neverServes(s)).toBe(false);
      expect(readyEdges({ serving: 1, targets: t("serving", s, "excluded") })).toEqual({ serving: 1, total: 2 });
      expect(serviceStatus({ serving: 1, targets: t("serving", s, "excluded") }).text).toBe("Partly serving");
    }
    expect(neverServes("excluded")).toBe(true);
    expect(neverServes("not_edge")).toBe(true);
    expect(neverServes(undefined)).toBe(false);
  });

  it("flags zones without two healthy lookups", () => {
    expect(lookupState(0, 0)).toMatchObject({ text: "No lookup", weak: true });
    expect(lookupState(2, 0)).toMatchObject({ text: "All lookups down", weak: true });
    expect(lookupState(1, 1)).toMatchObject({ text: "Single lookup", weak: true });
    expect(lookupState(3, 2)).toMatchObject({ text: "1 down", weak: false });
    expect(lookupState(2, 1)).toMatchObject({ text: "1 down", weak: true });
    expect(lookupState(2, 2)).toMatchObject({ text: "", weak: false });
    // Health unknown: only the assignment counts.
    expect(lookupState(2, null)).toMatchObject({ text: "", weak: false });
    expect(lookupState(1, null).weak).toBe(true);
  });

  it("maps a full URL to its zone and path", () => {
    const zones = [
      { id: "z1", hostname: "sfo.cdn.example.com" },
      { id: "z2", hostname: "lax.cdn.example.com" },
    ];
    expect(parseTestUrl("http://SFO.cdn.example.com/a/b.css?v=1", zones)).toEqual({ zone: zones[0], path: "/a/b.css?v=1" });
    expect(parseTestUrl(" https://lax.cdn.example.com ", zones)).toEqual({ zone: zones[1], path: "/" });
    expect(parseTestUrl("http://other.example.com/x", zones)).toBeNull();
    expect(parseTestUrl("ftp://sfo.cdn.example.com/x", zones)).toBeNull();
    expect(parseTestUrl("/just/a/path", zones)).toBeNull();
  });
});
