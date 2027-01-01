#!/usr/bin/env node
// Local stand-in for the controller parts of the site delivery contract
// (v51, docs/site-mode-contract.md) that the console needs and this branch
// does not have yet: the controller still refuses `delivery.mode: site`
// (feature_not_built) and has no /services/{id}/dns routes. Used only to
// drive the console in a browser against tools/routefixture:
//
//   go run ./tools/routefixture -dir .fixture/route -proxy -dns -port 7830
//   CONTROLLER_URL=http://127.0.0.1:7830 MOCK_PORT=7829 node web/mock/site-mock.mjs
//   ERIDIAN_DEV_API=http://127.0.0.1:7829 npm --prefix web run dev
//
// Everything is forwarded to the real controller. The mock keeps the
// `delivery` setting and the endpoints' `host_from_client` flag to itself
// (in memory), checks them the way section 8.2 and 5.1 say, and adds them
// back to services, drafts and previews. DNS status is made up: the first
// domain is in sync, the second has a conflict that can be adopted, the third
// an error. One edge (MOCK_OLD_EDGE, default lax-edge-01) plays a server too
// old for site delivery. Nothing here ships: the embedded console talks to
// the real controller.

import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import { Readable } from "node:stream";

const UP = (process.env.CONTROLLER_URL ?? "http://127.0.0.1:7490").replace(/\/$/, "");
const PORT = Number(process.env.MOCK_PORT ?? 7400);
const OLD_EDGE = process.env.MOCK_OLD_EDGE ?? "lax-edge-01";
const MIN_BODY = 1024;
const MAX_BODY = 2 ** 30;
const DEFAULT_BODY = 32 * 2 ** 20;

/** service or draft ID -> { delivery, hosts: { endpoint name: true } } */
const services = new Map();
const drafts = new Map();
/** "service name type" of conflicts taken over. */
const adopted = new Set();

// The controller never sees `delivery`, so a draft that only changes the mode
// would be "no change" to it. The mock marks a site service in its description
// (taken out again on the way back), which makes the switch a real change with
// a real preview, rollout and revision.
const MARK = " \u2063site-mode-";
const MARKED = / \u2063site-mode-[0-9a-f]*/g;
/** The marker of one setting: any change to it is a change to the controller. */
const markOf = (ov) => MARK + crypto.createHash("sha1").update(JSON.stringify(ov)).digest("hex").slice(0, 10);
// MOCK_STATE: a file that keeps the settings across restarts of the mock.
const STATE = process.env.MOCK_STATE ?? "";
if (STATE && fs.existsSync(STATE)) {
  const s = JSON.parse(fs.readFileSync(STATE, "utf8"));
  for (const [k, v] of s.services ?? []) services.set(k, v);
  for (const [k, v] of s.drafts ?? []) drafts.set(k, v);
  for (const k of s.adopted ?? []) adopted.add(k);
}
const save = () => STATE && fs.writeFileSync(STATE, JSON.stringify({ services: [...services], drafts: [...drafts], adopted: [...adopted] }));
function clean(o) {
  if (typeof o?.description !== "string" || !o.description.includes(MARK)) return;
  o.description = o.description.replace(MARKED, "");
  if (!o.description) delete o.description;
}

const fail = (status, code, message, field, details) => ({ status, body: { schema: "eridian.error/v1", error: { code, message, ...(field ? { field } : {}), ...(details ? { details } : {}) } } });

function headersOf(req, body) {
  const h = {};
  for (const [k, v] of Object.entries(req.headers)) if (!["host", "connection", "content-length", "accept-encoding"].includes(k)) h[k] = v;
  // The controller sees itself as the page's origin, as it does when it serves the console.
  if (h.origin) h.origin = UP;
  if (h.referer) h.referer = UP + "/";
  if (body !== undefined) h["content-type"] = "application/json";
  return h;
}

async function upstream(req, path, { method = req.method, body } = {}) {
  return fetch(UP + path, { method, headers: headersOf(req, body), redirect: "manual", ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
}

async function upJSON(req, path) {
  const r = await upstream(req, path, { method: "GET" });
  return r.ok ? r.json() : null;
}

function relayHeaders(r, res) {
  for (const [k, v] of r.headers) if (!["content-encoding", "content-length", "transfer-encoding", "connection", "set-cookie"].includes(k)) res.setHeader(k, v);
  const cookies = r.headers.getSetCookie?.() ?? [];
  if (cookies.length) res.setHeader("set-cookie", cookies);
}

function sendJSON(res, status, body, from) {
  if (from) relayHeaders(from, res);
  res.statusCode = status;
  res.setHeader("content-type", "application/json");
  res.end(JSON.stringify(body));
}

async function readBody(req) {
  const chunks = [];
  for await (const c of req) chunks.push(c);
  const text = Buffer.concat(chunks).toString("utf8");
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

/** Takes delivery and host_from_client out of spec; returns what was taken (null: files mode). */
function take(spec) {
  if (!spec || typeof spec !== "object") return null;
  clean(spec);
  const d = spec.delivery;
  delete spec.delivery;
  const hosts = {};
  for (const e of spec.origin?.endpoints ?? []) {
    if (e.host_from_client) hosts[e.name] = true;
    delete e.host_from_client;
  }
  if (!d || d.mode !== "site") return Object.keys(hosts).length ? { delivery: null, hosts } : null;
  const delivery = { ...d, max_body_bytes: d.max_body_bytes || DEFAULT_BODY };
  if (delivery.dns) delivery.dns = { ...delivery.dns, ttl: delivery.dns.ttl || 60 };
  spec.description = (spec.description ?? "") + markOf({ delivery, hosts });
  return { delivery, hosts };
}

function put(spec, ov) {
  if (!spec) return spec;
  clean(spec);
  if (!ov?.delivery) return spec;
  spec.delivery = ov.delivery;
  for (const e of spec.origin?.endpoints ?? []) if (ov.hosts[e.name]) e.host_from_client = true;
  return spec;
}

/** Sections 8.2 and 5.1 for one spec; pre is "" for services and "spec." for drafts. */
function validate(spec, ov, pre, zones) {
  const bad = (field, message) => fail(400, "invalid_argument", message, pre + field);
  if (!ov) return null;
  if (!ov.delivery) {
    const i = (spec.origin?.endpoints ?? []).findIndex((e) => ov.hosts[e.name]);
    return i < 0 ? null : bad(`origin.endpoints[${i}].host_from_client`, "host_from_client needs delivery mode site");
  }
  const d = ov.delivery;
  if (spec.origin?.kind !== "proxy") return bad("origin.kind", "delivery mode site needs a proxy origin (origin.kind proxy)");
  const eps = spec.origin.endpoints ?? [];
  for (let i = 0; i < eps.length; i++) {
    if (eps[i].kind !== "upstream") return bad(`origin.endpoints[${i}].kind`, "delivery mode site needs upstream endpoints, not object storage");
    if (ov.hosts[eps[i].name] && eps[i].host_header) return bad(`origin.endpoints[${i}].host_from_client`, "host_from_client cannot be set together with host_header");
  }
  if (d.max_body_bytes < MIN_BODY || d.max_body_bytes > MAX_BODY) return bad("delivery.max_body_bytes", `max_body_bytes must be ${MIN_BODY}-${MAX_BODY}`);
  if (spec.cache && spec.cache.default_ttl_seconds) return bad("cache.default_ttl_seconds", "in delivery mode site only answers with cache headers or a path rule with cache are kept; default_ttl_seconds must be 0");
  if (spec.cache?.share) return bad("cache.share", "cache.share is not available in delivery mode site: a share holds one file per path, a site's answers also depend on host and scheme");
  if (d.dns) {
    if (!/^dnsp_/.test(d.dns.provider_id ?? "")) return bad("delivery.dns.provider_id", "provider_id must be a DNS provider ID");
    if (d.dns.ttl < 30 || d.dns.ttl > 86400) return bad("delivery.dns.ttl", "ttl must be 30-86400");
  }
  const domains = spec.domains ?? [];
  for (let i = 0; i < domains.length; i++) {
    const z = zones.find((x) => x.hostname === domains[i]);
    if (z) return fail(409, "conflict", `domain ${domains[i]} is the hostname of zone ${z.id}`, `${pre}domains[${i}]`, { reason: "zone_hostname", zone_id: z.id });
    const e = zones.find((x) => domains[i].endsWith("." + x.edge_domain) && !domains[i].slice(0, -x.edge_domain.length - 1).includes("."));
    if (e) return fail(409, "conflict", `domain ${domains[i]} could be an edge host name of zone ${e.id}`, `${pre}domains[${i}]`, { reason: "edge_domain", zone_id: e.id });
  }
  return null;
}

const zonesOf = async (req) => (await upJSON(req, "/api/v1/zones?limit=1000"))?.items ?? [];
const servicesOf = async (req) => (await upJSON(req, "/api/v1/services?limit=1000"))?.items ?? [];

function hasZones(zones, serviceId) {
  const mine = zones.filter((z) => z.service_id === serviceId);
  if (!mine.length) return null;
  return { message: `service has zone routes (${mine.map((z) => z.id).join(", ")}); a site is served without a lookup`, details: { reason: "site_has_zones", zone_ids: mine.map((z) => z.id).join(",") } };
}

function dnsStatus(svc, ov) {
  const dns = ov?.delivery?.dns;
  const records = [];
  if (dns) {
    (svc?.domains ?? []).forEach((name, i) => {
      const now = new Date().toISOString();
      const wanted = ["203.0.113.11", "203.0.113.13"].filter((_, k) => !(k === 1 && OLD_EDGE === "lax-edge-01"));
      const base = { name, type: "A", role: "site", node_names: OLD_EDGE === "lax-edge-01" ? ["sfo-edge-01"] : ["sfo-edge-01", "lax-edge-01"], wanted, checked_at: now };
      const took = adopted.has(`${svc.id} ${name} A`);
      if (i % 3 === 1 && !dns.adopt && !took) records.push({ ...base, found: ["198.51.100.7"], state: "conflict", managed: false, reason: "a record not created by Eridian exists" });
      else if (i % 3 === 2) records.push({ ...base, found: [], state: "error", managed: false, reason: "The DNS provider refused the change: rate limited (HTTP 429). Eridian tries again in 60 s." });
      else {
        records.push({ ...base, found: wanted, state: "in_sync", managed: true, changed_at: now });
        if (dns.families !== "ipv4" && i === 0) records.push({ ...base, type: "AAAA", wanted: ["2001:db8::11"], found: ["2001:db8::11"], state: "in_sync", managed: true, changed_at: now });
      }
    });
  }
  const n = (s) => records.filter((r) => r.state === s).length;
  return {
    schema: "eridian.service_dns_status/v1",
    service_id: svc?.id ?? "",
    ...(dns ? { dns, provider_name: "cloudflare-route", provider_kind: "cloudflare" } : {}),
    records,
    in_sync: n("in_sync"),
    conflicts: n("conflict"),
    errors: n("error"),
    pending: records.length - n("in_sync") - n("conflict") - n("error"),
    last_sync: new Date().toISOString(),
    next_sync: new Date(Date.now() + 300_000).toISOString(),
  };
}

async function handle(req, res) {
  const url = new URL(req.url, "http://mock");
  const path = url.pathname;
  const full = url.pathname + url.search;
  const method = req.method;
  let m;

  // ---- services ----
  if (path === "/api/v1/services" && method === "POST") {
    const body = await readBody(req);
    const ov = take(body);
    const err = validate(body, ov, "", ov?.delivery ? await zonesOf(req) : []);
    if (err) return sendJSON(res, err.status, err.body);
    const r = await upstream(req, full, { body });
    const out = await r.json();
    if (r.ok && ov?.delivery) services.set(out.id, ov);
    return sendJSON(res, r.status, r.ok ? put(out, ov) : out, r);
  }
  if (path === "/api/v1/services" && method === "GET") {
    const r = await upstream(req, full);
    const out = await r.json();
    if (r.ok) for (const s of out.items ?? []) put(s, services.get(s.id));
    return sendJSON(res, r.status, out, r);
  }
  if ((m = /^\/api\/v1\/services\/([^/]+)$/.exec(path)) && method === "DELETE") {
    const r = await upstream(req, full);
    if (r.ok) services.delete(m[1]);
    res.statusCode = r.status;
    relayHeaders(r, res);
    return res.end(await r.text());
  }
  if ((m = /^\/api\/v1\/services\/([^/]+)\/dns$/.exec(path)) && method === "GET") {
    const svc = (await servicesOf(req)).find((s) => s.id === m[1]);
    if (!svc) return sendJSON(res, 404, fail(404, "not_found", "service not found").body);
    return sendJSON(res, 200, dnsStatus(svc, services.get(svc.id)));
  }
  if ((m = /^\/api\/v1\/services\/([^/]+)\/dns\/adopt$/.exec(path)) && method === "POST") {
    const body = await readBody(req);
    const svc = (await servicesOf(req)).find((s) => s.id === m[1]);
    if (!svc) return sendJSON(res, 404, fail(404, "not_found", "service not found").body);
    adopted.add(`${svc.id} ${body?.name} ${body?.type}`);
    return sendJSON(res, 200, dnsStatus(svc, services.get(svc.id)));
  }
  if ((m = /^\/api\/v1\/services\/([^/]+)\/targets$/.exec(path)) && method === "GET") {
    const r = await upstream(req, full);
    const out = await r.json();
    if (r.ok && services.get(m[1])?.delivery) {
      for (const t of out.targets ?? []) {
        if (t.name !== OLD_EDGE || t.state !== "serving") continue;
        t.state = "unsupported";
        t.delivered = false;
        t.missing = ["site_delivery"];
        t.message = "This server runs a version without site delivery. Upgrade it to serve this service.";
        out.serving = Math.max(0, (out.serving ?? 1) - 1);
      }
    }
    return sendJSON(res, r.status, out, r);
  }

  // ---- drafts ----
  if (path === "/api/v1/drafts" && method === "POST") {
    const body = await readBody(req);
    let ov = body?.spec ? take(body.spec) : null;
    if (body?.spec) {
      const err = validate(body.spec, ov, "spec.", ov?.delivery ? await zonesOf(req) : []);
      if (err) return sendJSON(res, err.status, err.body);
    } else if (body?.service_id) ov = services.get(body.service_id) ?? null;
    const r = await upstream(req, full, { body });
    const out = await r.json();
    if (r.ok) {
      if (ov) drafts.set(out.id, ov);
      put(out.spec, ov);
    }
    return sendJSON(res, r.status, out, r);
  }
  if (path === "/api/v1/drafts" && method === "GET") {
    const r = await upstream(req, full);
    const out = await r.json();
    if (r.ok) for (const d of out.items ?? []) put(d.spec, drafts.get(d.id));
    return sendJSON(res, r.status, out, r);
  }
  if ((m = /^\/api\/v1\/drafts\/([^/]+)$/.exec(path)) && method === "PUT") {
    const body = await readBody(req);
    const ov = take(body?.spec);
    const err = validate(body?.spec ?? {}, ov, "spec.", ov?.delivery ? await zonesOf(req) : []);
    if (err) return sendJSON(res, err.status, err.body);
    const r = await upstream(req, full, { body });
    const out = await r.json();
    if (r.ok) {
      if (ov) drafts.set(m[1], ov);
      else drafts.delete(m[1]);
      put(out.spec, ov);
    }
    return sendJSON(res, r.status, out, r);
  }
  if ((m = /^\/api\/v1\/drafts\/([^/]+)$/.exec(path)) && method === "DELETE") {
    const r = await upstream(req, full);
    if (r.ok) drafts.delete(m[1]);
    res.statusCode = r.status;
    relayHeaders(r, res);
    return res.end(await r.text());
  }
  if ((m = /^\/api\/v1\/drafts\/([^/]+)\/preview$/.exec(path)) && method === "GET") {
    const r = await upstream(req, full);
    const out = await r.json();
    const ov = drafts.get(m[1]);
    const was = services.get(out.service_id);
    if (r.ok && (ov?.delivery || was?.delivery)) {
      if (JSON.stringify(ov ?? null) !== JSON.stringify(was ?? null)) {
        // The marker's change is the delivery change.
        out.changes = out.changes.filter((c) => c !== "description" && c !== "delivery");
        out.changes.push("delivery");
      }
      if (ov?.delivery) {
        const zones = hasZones(await zonesOf(req), out.service_id);
        if (zones) {
          out.valid = false;
          out.problems.push({ severity: "error", code: "failed_precondition", field: "delivery.mode", message: zones.message, details: zones.details });
        }
        for (const t of out.targets ?? []) {
          if (t.name !== OLD_EDGE || t.after !== "serving") continue;
          t.after = "unsupported";
          if (t.change === "unchanged" || t.change === "none") t.change = "update";
          out.summary.serving_after = Math.max(0, out.summary.serving_after - 1);
          out.problems.push({
            severity: "warning",
            code: "unsupported",
            field: "delivery.mode",
            message: `${t.name} does not support site_delivery: it will answer 503 for this service until it is upgraded`,
            details: { reason: "unsupported", node_id: t.node_id, feature: "site_delivery" },
          });
        }
      }
    }
    return sendJSON(res, r.status, out, r);
  }
  if ((m = /^\/api\/v1\/drafts\/([^/]+)\/rollout$/.exec(path)) && method === "POST") {
    const body = await readBody(req);
    const ov = drafts.get(m[1]);
    if (ov?.delivery) {
      const d = ((await upJSON(req, "/api/v1/drafts?limit=1000"))?.items ?? []).find((x) => x.id === m[1]);
      const zones = d?.service_id ? hasZones(await zonesOf(req), d.service_id) : null;
      if (zones) {
        const e = fail(422, "failed_precondition", zones.message, "delivery.mode", zones.details);
        return sendJSON(res, e.status, e.body);
      }
    }
    const r = await upstream(req, full, { body });
    const out = await r.json();
    if (r.ok && out.service_id) {
      if (ov?.delivery) services.set(out.service_id, ov);
      else services.delete(out.service_id);
      drafts.delete(m[1]);
    }
    return sendJSON(res, r.status, out, r);
  }

  // ---- zones: a site service gets no zone route (section 5.1) ----
  if ((path === "/api/v1/zones" && method === "POST") || (/^\/api\/v1\/zones\/[^/]+$/.test(path) && method === "PUT")) {
    const body = await readBody(req);
    if (services.get(body?.service_id)?.delivery) {
      const e = fail(422, "failed_precondition", "service is in delivery mode site; it is served without a lookup", "service_id", { reason: "site_mode" });
      return sendJSON(res, e.status, e.body);
    }
    const owner = (await servicesOf(req)).find((s) => services.get(s.id)?.delivery && s.domains.includes(body?.hostname));
    if (owner) {
      const e = fail(409, "conflict", `hostname is a domain of site service ${owner.id}`, "hostname", { reason: "site_domain", service_id: owner.id });
      return sendJSON(res, e.status, e.body);
    }
    const r = await upstream(req, full, { body });
    return sendJSON(res, r.status, await r.json(), r);
  }

  // ---- everything else: as the controller answers ----
  const body = ["GET", "HEAD"].includes(method) ? undefined : await readBody(req);
  const r = await fetch(UP + full, {
    method,
    headers: headersOf(req, typeof body === "object" && body !== null ? body : undefined),
    redirect: "manual",
    ...(body !== undefined ? { body: typeof body === "string" ? body : JSON.stringify(body) } : {}),
  });
  res.statusCode = r.status;
  relayHeaders(r, res);
  if (!r.body) return res.end();
  Readable.fromWeb(r.body).pipe(res);
}

http
  .createServer((req, res) => {
    handle(req, res)
      .then(save)
      .catch((e) => {
        if (!res.headersSent) res.statusCode = 502;
        res.end(JSON.stringify(fail(502, "unavailable", `site mock: ${e?.message ?? e}`).body));
      });
  })
  .listen(PORT, "127.0.0.1", () => console.log(`site mock on http://127.0.0.1:${PORT} -> ${UP} (old edge: ${OLD_EDGE})`));
