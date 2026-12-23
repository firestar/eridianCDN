// Local mock for browser work on the edge feature screens (contract v47).
//
//   go run ./tools/routefixture -dir .fixture/console -proxy -port 7730
//   node web/mock/edge-mock.mjs --listen 7721 --upstream http://127.0.0.1:7730
//
// It stands in front of a routefixture controller on 127.0.0.1 and passes
// every request through, except for what a build without the edge features
// cannot do yet:
//
//  - Edge settings of services and drafts. The controller refuses settings
//    whose feature is not built, so the mock takes them out of each write,
//    keeps them in memory and puts them back into each read.
//  - Preview problems, `protection`, rollout plan `warnings`, the
//    `unsupported` target state and the allow_unprotect refusal, made up from
//    those settings in the shape of api/v1.
//  - Signing keys (stored credentials of kind edge.url_signing), and the
//    endpoints signed-links, edge-check and access-log of section 5.4.
//
// Nothing here is the product: it exists so the screens can be used before
// the packages behind them are merged. State is lost when it stops.

import { createHmac, randomBytes } from "node:crypto";
import http from "node:http";
import { readFile } from "node:fs/promises";
import path from "node:path";

const arg = (name, def) => {
  const i = process.argv.indexOf(`--${name}`);
  return i > 0 ? process.argv[i + 1] : def;
};
const LISTEN = Number(arg("listen", "7721"));
// --dist <dir>: serve the console from a freshly built bundle instead of the one embedded in the fixture's binary.
const DIST = arg("dist", "");
const TYPES = { ".html": "text/html; charset=utf-8", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml" };
const UP = new URL(arg("upstream", "http://127.0.0.1:7730"));
if (UP.hostname !== "127.0.0.1" && UP.hostname !== "localhost") throw new Error("the mock only talks to a local fixture");

// --only compression: the controller has every feature but the named ones. Only those settings are kept here;
// keys, the three endpoints, targets, validation and preview problems are the controller's own.
const ONLY = arg("only", "");
const EDGE = ONLY ? ONLY.split(",") : ["compression", "headers", "cors", "signed_urls", "access", "rate_limit", "rules", "access_log"];
const services = new Map(); // service ID -> edge settings (with `negative`)
const drafts = new Map(); // draft ID -> edge settings
const keys = new Map(); // credential ID -> { entry, key }
const log = [];

function split(spec) {
  const edge = {};
  if (!spec || typeof spec !== "object") return edge;
  for (const k of EDGE)
    if (spec[k] !== undefined) {
      edge[k] = spec[k];
      delete spec[k];
    }
  if (!ONLY && spec.cache?.negative !== undefined) {
    edge.negative = spec.cache.negative;
    delete spec.cache.negative;
  }
  return edge;
}
function merge(spec, edge) {
  if (!spec || !edge) return spec;
  for (const k of EDGE) if (edge[k] !== undefined) spec[k] = edge[k];
  if (edge.negative !== undefined && spec.cache) spec.cache.negative = edge.negative;
  return spec;
}
const clone = (v) => JSON.parse(JSON.stringify(v ?? {}));

// ---- problems, in the shape of api/v1 ValidationProblem ----

const problem = (severity, field, reason, message) => ({ severity, code: "failed_precondition", field, message, details: { reason } });
const ADDR = /^(\d{1,3}(\.\d{1,3}){3}|[0-9a-f:]+)(\/\d{1,3})?$/i;

function lost(cur, next) {
  const out = [];
  if (!cur) return out;
  const n = next ?? {};
  if (cur.signed_urls && !n.signed_urls) out.push("signed_urls");
  if (!cur.access) return out;
  if (!n.access) return [...out, "access"];
  for (const k of ["deny_ips", "allow_ips", "allow_countries", "deny_countries"]) if (cur.access[k]?.length && !n.access[k]?.length) out.push(`access.${k}`);
  return out;
}

/** Errors a write would get: the checks of api/v1 ValidateFeatures that the screens show next to a field. */
function invalid(e, spec) {
  if (ONLY) return null;
  for (const list of ["deny_ips", "allow_ips"])
    for (const [i, v] of (e.access?.[list] ?? []).entries()) if (!ADDR.test(v) || v.endsWith("/0")) return ["invalid_argument", `access.${list}[${i}]`, `${v} is not an IP address or a network such as 203.0.113.0/24`];
  for (const [i, o] of (e.cors?.origins ?? []).entries())
    if (o !== "*" && !/^[a-z][a-z0-9+.-]*:\/\/[^/\s]+$/.test(o)) return ["invalid_argument", `cors.origins[${i}]`, "an origin is scheme://host[:port] in lowercase without a path"];
  if (e.cors && !e.cors.origins?.length) return ["invalid_argument", "cors.origins", "cors needs at least one origin"];
  if (e.signed_urls && !e.signed_urls.key_ids?.length) return ["invalid_argument", "signed_urls.key_ids", "signed_urls needs one or two keys"];
  if (e.headers?.hsts && !(spec?.listeners ?? []).includes("https")) return ["invalid_argument", "headers.hsts", "hsts needs the https listener"];
  if (e.rate_limit && !(e.rate_limit.requests >= 1 && e.rate_limit.requests <= 1000000)) return ["invalid_argument", "rate_limit.requests", "requests must be between 1 and 1000000"];
  for (const [i, r] of (e.rules ?? []).entries()) {
    if (!r.name) return ["invalid_argument", `rules[${i}].name`, "a rule needs a name"];
    if (r.redirect && !/^(\/|https?:\/\/)/.test(r.redirect.to ?? "")) return ["invalid_argument", `rules[${i}].redirect.to`, "a redirect goes to an absolute path or an http(s) URL"];
    if (r.cache?.mode === "ttl" && !(r.cache.ttl_seconds >= 1)) return ["invalid_argument", `rules[${i}].cache.ttl_seconds`, "ttl_seconds must be at least 1"];
  }
  if (e.negative && e.negative.not_found_ttl_seconds > 3600) return ["invalid_argument", "cache.negative.not_found_ttl_seconds", "not_found_ttl_seconds must be between 0 and 3600"];
  return null;
}

function previewProblems(cur, next, spec) {
  if (ONLY) return [];
  const out = [];
  const bad = invalid(next, spec);
  if (bad) out.push({ severity: "error", code: bad[0], field: bad[1], message: bad[2] });
  for (const f of lost(cur, next)) out.push(problem("warning", f, "unprotect", `this change removes ${f === "signed_urls" ? "signed URLs" : f === "access" ? "the access rules" : `the list ${f}`} from the service; publishing it needs allow_unprotect`));
  if (next.signed_urls) out.push(problem("warning", "signed_urls", "unsupported", "1 server run a version without signed URLs and will not serve this service: lax-edge-01; upgrade them first"));
  if (next.signed_urls && (spec?.listeners ?? []).includes("http") && !spec?.tls?.redirect_http) out.push(problem("warning", "signed_urls", "signed_http", "signed links also work over plain HTTP, where anyone on the network can read them; redirect HTTP to HTTPS"));
  if (next.cors && next.cors.origins[0] !== "*") out.push(problem("warning", "cors", "cors_zone", "browsers reaching this service through zone sfo.cdn.route.test send Origin: null; use *, or point the domain at the edges"));
  if (next.headers?.hsts?.include_subdomains) out.push(problem("warning", "headers.hsts", "hsts_subdomains", "include_subdomains makes browsers refuse plain HTTP for every subdomain of the service's domains"));
  if (next.access?.allow_countries?.length || next.access?.deny_countries?.length)
    out.push(problem("warning", next.access.allow_countries?.length ? "access.allow_countries" : "access.deny_countries", "country_database", "3 servers download the country database: about 390 MB a month from the controller"));
  if (next.rate_limit) out.push(problem("warning", "rate_limit", "client_address", "if a load balancer or proxy stands in front of an edge, all clients share its address and one limit"));
  if (next.rules?.length) out.push(problem("warning", "rules", "unsupported", "1 server run a version without path rules and will serve this service without it: sfo-edge-02"));
  return out;
}

const added = (cur, next) => lost(next, cur ?? {});

// ---- signed links (contract section 9.2) ----

function signedUrl(serviceId, key, req, scheme) {
  const exp = Math.floor(Date.now() / 1000) + req.expires_in_seconds;
  const ip = req.client_ip ?? "";
  const query = req.scope === "prefix" ? "" : (req.query ?? "");
  const msg = ["eridian-url-v1", serviceId, String(exp), req.scope, req.path, ip, query].join("\n");
  const sig = createHmac("sha256", Buffer.from(key, "base64url")).update(msg).digest("base64url");
  const q = [query, `eri_exp=${exp}`, req.scope === "prefix" ? `eri_prefix=${encodeURIComponent(req.path)}` : "", ip ? `eri_ip=${encodeURIComponent(ip)}` : "", `eri_sig=${sig}`].filter(Boolean).join("&");
  return { url: `${scheme}://${req.host}${encodeURI(req.path)}?${q}`, expires_at: new Date(exp * 1000).toISOString() };
}

// ---- edge-check (contract section 11.4), a rough stand-in for the pure functions ----

function edgeCheck(svc, e, req) {
  const u = new URL(req.url);
  const path = decodeURIComponent(u.pathname);
  const steps = [];
  let status = 200;
  let stopped = false;
  let rule;
  const step = (name, used, stop, reason) => {
    if (stopped) return steps.push({ step: name, result: "not_used", reason: "the request was answered before this step" });
    if (!used) return steps.push({ step: name, result: "not_used", ...(reason ? { reason } : {}) });
    steps.push({ step: name, result: stop ? "stop" : "pass", ...(reason ? { reason } : {}) });
    if (stop) {
      stopped = true;
      status = stop;
    }
  };
  const preflight = req.method === "OPTIONS" && !!req.origin;
  step("method", true, req.method === "OPTIONS" && !(e.cors && preflight) ? 405 : 0, req.method === "OPTIONS" ? (e.cors ? "a CORS preflight" : "OPTIONS is answered only as a CORS preflight") : "GET and HEAD are served");
  const a = e.access;
  const denied = !!req.client_ip && (a?.deny_ips ?? []).some((x) => x.split("/")[0].split(".").slice(0, 3).join(".") === req.client_ip.split(".").slice(0, 3).join("."));
  step("access", !!(a?.deny_ips?.length || a?.allow_ips?.length), denied ? 403 : 0, !req.client_ip ? "no visitor address given: nothing to compare" : denied ? "address_denied: the address is in the blocked list" : "the address is not blocked");
  // The controller cannot run these: shown as not checked, never as passed (api/v1 EdgeCheckNotChecked).
  const usesAccess = !!(a?.deny_ips?.length || a?.allow_ips?.length || a?.allow_countries?.length || a?.deny_countries?.length);
  if (usesAccess && !req.client_ip && !stopped) Object.assign(steps[steps.length - 1], { result: "not_checked", reason: "no visitor address given, so the address and country rules were not run" });
  if (e.rate_limit && !stopped) steps.push({ step: "rate_limit", result: "not_checked", reason: "counted on each server; the controller does not know the count" });
  step("cors", !!e.cors && preflight, e.cors && preflight ? 204 : 0, "answered at the edge with GET, HEAD");
  const signed = !!e.signed_urls;
  const sig = u.searchParams.get("eri_sig");
  const exp = Number(u.searchParams.get("eri_exp") ?? 0);
  step("signature", signed, signed && !sig ? 403 : signed && exp * 1000 < Date.now() ? 403 : 0, !sig ? "signature_missing: the address has no eri_sig" : exp * 1000 < Date.now() ? "link_expired" : "the signature is valid");
  const m = (e.rules ?? []).find((r) => (r.match.kind === "prefix" ? path.startsWith(r.match.path) : r.match.kind === "suffix" ? path.endsWith(r.match.path) : path === r.match.path));
  if (m && !stopped) rule = m.name;
  step("rule", !!e.rules?.length, m?.redirect ? (m.redirect.status ?? 308) : 0, m ? `rule ${m.name} matched` : "no rule matched");
  const headers = [];
  if (m?.redirect && rule) headers.push({ name: "Location", value: m.redirect.to + (m.redirect.keep_rest ? path.slice(m.match.path.length) : "") }, { name: "Cache-Control", value: signed ? "no-store" : "max-age=300" });
  if (e.cors && req.origin && (e.cors.origins[0] === "*" || e.cors.origins.includes(req.origin))) headers.push({ name: "Access-Control-Allow-Origin", value: e.cors.origins[0] === "*" ? "*" : req.origin });
  if (e.cors && e.cors.origins[0] !== "*") headers.push({ name: "Vary", value: "Origin" });
  if (e.headers?.hsts && u.protocol === "https:") headers.push({ name: "Strict-Transport-Security", value: `max-age=${e.headers.hsts.max_age_seconds}${e.headers.hsts.include_subdomains ? "; includeSubDomains" : ""}` });
  for (const h of [...(e.headers?.set ?? []), ...(m?.headers?.set ?? [])]) if (status < 300) headers.push(h);
  if (status === 200 && e.compression && e.compression.mode !== "off" && req.accept_encoding) headers.push({ name: "Content-Encoding", value: e.compression.mode === "gzip_br" && /br/.test(req.accept_encoding) ? "br" : "gzip" });
  const ttl = m?.cache?.ttl_seconds ?? svc.cache?.default_ttl_seconds;
  const cache =
    status !== 200
      ? undefined
      : svc.origin?.kind !== "proxy"
        ? { mode: "share" }
        : m?.cache?.mode === "bypass"
          ? { mode: "bypass" }
          : svc.cache
            ? { mode: "cache", ttl_seconds: ttl, ttl_from: m?.cache?.ttl_seconds ? "rule" : "origin", ...(e.negative ?? {}) }
            : { mode: "uncached" };
  const ri = rule ? e.rules.findIndex((r) => r.name === rule) : -1;
  return {
    schema: "eridian.edge_check/v1",
    service_id: svc.id,
    revision: svc.revision,
    status,
    complete: !steps.some((s) => s.result === "not_checked"),
    ...(m?.redirect && rule ? { location: headers[0].value } : {}),
    steps: steps.map((s) => ({ step: s.step, result: s.result, ...(s.reason ? { message: s.reason } : {}) })),
    ...(rule ? { rule: { index: ri, name: rule } } : {}),
    ...(cache ? { cache } : {}),
    headers,
    notes: ["Rate limits are counted on each server and are not part of this check.", "Whether the file exists is not checked: 200 stands for the content."],
  };
}

// ---- access log (contract section 12) ----

function logLines(svc, n) {
  const paths = ["/", "/index.html", "/assets/app.css", "/assets/logo.svg", "/docs/guide.txt", "/downloads/big.bin", "/missing.png", "/a very long path/with spaces/and-a-long-file-name-that-must-wrap-somewhere.html"];
  const out = [];
  const now = Date.now();
  for (let i = n - 1; i >= 0; i--) {
    const refused = i % 11 === 5 ? "address_denied" : i % 17 === 3 ? "signature_missing" : "";
    const status = refused ? 403 : i % 7 === 6 ? 404 : i % 13 === 4 ? 206 : 200;
    out.push(
      JSON.stringify({
        time: new Date(now - i * 1700).toISOString(),
        service_id: svc.id,
        host: svc.domains[0],
        method: i % 9 === 0 ? "HEAD" : "GET",
        path: paths[i % paths.length],
        status,
        bytes: status === 200 ? 1200 + ((i * 7919) % 90000) : 148,
        duration_ms: 1 + (i % 23),
        cache: refused ? "" : i % 3 === 0 ? "MISS" : "HIT",
        encoding: i % 2 ? "br" : "",
        protocol: "HTTP/2.0",
        tls: "1.3",
        client_ip: i % 4 === 0 ? "2001:db8:1::/48" : `203.0.${113 + (i % 3)}.0/24`,
        country: ["DE", "AT", "US", "JP"][i % 4],
        referer_host: i % 5 === 0 ? "app.example.com" : "",
        user_agent: "Mozilla/5.0 (X11; Linux x86_64) Chrome/140.0",
        ...(refused ? { refused } : {}),
      }),
    );
  }
  return out.join("\n") + "\n";
}

// ---- proxy ----

function upstream(req, path, method, body) {
  return new Promise((resolve, reject) => {
    const headers = { ...req.headers, host: UP.host, "accept-encoding": "identity" };
    delete headers["content-length"];
    delete headers["transfer-encoding"];
    // The controller compares the console's origin with its own address.
    for (const h of ["origin", "referer", "x-eridian-origin"]) if (headers[h]) headers[h] = String(headers[h]).replace(/^https?:\/\/[^/]+/, UP.origin);
    if (body !== undefined) headers["content-length"] = Buffer.byteLength(body);
    const r = http.request({ host: UP.hostname, port: UP.port, path, method, headers }, (res) => {
      const chunks = [];
      res.on("data", (c) => chunks.push(c));
      res.on("end", () => resolve({ status: res.statusCode ?? 502, headers: res.headers, body: Buffer.concat(chunks) }));
    });
    r.on("error", reject);
    if (body !== undefined) r.write(body);
    r.end();
  });
}

function send(res, status, body, headers = {}) {
  const buf = Buffer.isBuffer(body) ? body : Buffer.from(typeof body === "string" ? body : JSON.stringify(body));
  const h = { ...headers, "content-length": buf.length };
  delete h["transfer-encoding"];
  delete h["content-encoding"];
  if (!Buffer.isBuffer(body) && typeof body !== "string") h["content-type"] = "application/json";
  res.writeHead(status, h);
  res.end(buf);
}
const refuse = (res, status, code, field, message, details) =>
  send(res, status, { schema: "eridian.error/v1", error: { code, message, ...(field ? { field } : {}), ...(details ? { details } : {}) } }, { "cache-control": "no-store" });
const json = (r) => {
  try {
    return JSON.parse(r.body.toString("utf8"));
  } catch {
    return null;
  }
};
const ok = (r) => r.status >= 200 && r.status < 300;
const relay = (res, r, body) => send(res, r.status, body === undefined ? r.body : body, r.headers);

async function service(req, id) {
  const r = await upstream(req, "/api/v1/services?limit=1000", "GET");
  return (json(r)?.items ?? []).find((s) => s.id === id) ?? null;
}

async function handle(req, res) {
  const url = new URL(req.url, "http://mock");
  const p = url.pathname;
  const chunks = [];
  for await (const c of req) chunks.push(c);
  const raw = Buffer.concat(chunks);
  const body = raw.length && /json/.test(req.headers["content-type"] ?? "") ? JSON.parse(raw.toString("utf8")) : undefined;
  const pass = async (b = body) => upstream(req, req.url, req.method, b === undefined ? (raw.length ? raw : undefined) : JSON.stringify(b));
  let m;

  if (DIST && req.method === "GET" && !p.startsWith("/api/") && p !== "/healthz") {
    const rel = path.normalize(p).replace(/^[/\\]+/, "");
    const file = rel.startsWith("assets") || rel === "favicon.svg" ? rel : "index.html";
    try {
      return send(res, 200, await readFile(path.join(DIST, file)), { "content-type": TYPES[path.extname(file)] ?? "application/octet-stream", "cache-control": "no-store" });
    } catch {
      return send(res, 404, "not found");
    }
  }

  if (ONLY && (p === "/api/v1/credentials" || /\/(signed-links|edge-check|access-log|access-log\/content|targets)$/.test(p))) return relay(res, await pass());
  // Signing keys.
  if (p === "/api/v1/credentials" && req.method === "GET" && url.searchParams.get("kind") === "edge.url_signing") return send(res, 200, { items: [...keys.values()].map((k) => k.entry) });
  if (p === "/api/v1/credentials" && req.method === "POST" && body?.kind === "edge.url_signing") {
    if (!body.password || body.password === "wrong") return refuse(res, 403, "permission_denied", "password", "the password is not correct");
    const raw32 = Buffer.from(body.data?.key ?? "", "base64url");
    if (raw32.length < 32 || raw32.length > 64) return refuse(res, 400, "invalid_argument", "data.key", "the key must have 32 to 64 bytes");
    if ([...keys.values()].some((k) => k.entry.name === body.name)) return refuse(res, 409, "conflict", "name", `a credential named ${body.name} exists`);
    const entry = { schema: "eridian.stored_credential/v1", id: `scred_${randomBytes(13).toString("hex")}`, revision: 1, kind: body.kind, name: body.name, created_by: "owner", created_at: new Date().toISOString(), used_by: 0 };
    keys.set(entry.id, { entry, key: body.data.key });
    return send(res, 201, entry);
  }

  // Section 5.4.
  if ((m = p.match(/^\/api\/v1\/services\/([^/]+)\/(signed-links|edge-check|access-log|access-log\/content)$/))) {
    const svc = await service(req, m[1]);
    if (!svc) return refuse(res, 404, "not_found", "", "service not found");
    const e = services.get(svc.id) ?? {};
    if (m[2] === "signed-links") {
      if (!e.signed_urls) return refuse(res, 422, "failed_precondition", "signed_urls", "this service does not use signed URLs");
      if (/%2f/i.test(body.path)) return refuse(res, 400, "invalid_argument", "path", "a path with an encoded slash cannot be signed");
      if (!body.path.startsWith(svc.path_prefix)) return refuse(res, 400, "invalid_argument", "path", `the path must start with ${svc.path_prefix}`);
      if (body.scope === "prefix" && !body.path.endsWith("/")) return refuse(res, 400, "invalid_argument", "path", "a prefix ends with /");
      const key = keys.get(e.signed_urls.key_ids[0]);
      if (!key) return refuse(res, 422, "failed_precondition", "signed_urls.key_ids[0]", "the signing key is not stored");
      return send(res, 200, signedUrl(svc.id, key.key, body, svc.listeners.includes("https") ? "https" : "http"), { "cache-control": "no-store" });
    }
    if (m[2] === "edge-check") {
      let u;
      try {
        u = new URL(body.url);
      } catch {
        return refuse(res, 400, "invalid_argument", "url", "url must be a full http(s) address");
      }
      if (!svc.domains.includes(u.hostname)) return refuse(res, 400, "invalid_argument", "url", `${u.hostname} is not a domain of this service`);
      return send(res, 200, edgeCheck(svc, body.draft_id ? (drafts.get(body.draft_id) ?? e) : e, body));
    }
    const t = json(await upstream(req, `/api/v1/services/${m[1]}/targets`, "GET"))?.targets ?? [];
    const edges = t.filter((x) => x.state !== "not_edge" && x.state !== "excluded");
    if (m[2] === "access-log") {
      const day = 86400000;
      const files = [
        { name: "current.jsonl", size: 3 << 20, started_at: new Date(Date.now() - 3600000).toISOString(), ended_at: new Date().toISOString(), current: true },
        { name: "2026-12-22T00-00-00Z.jsonl.gz", size: 11 << 20, started_at: new Date(Date.now() - day).toISOString(), ended_at: new Date(Date.now() - 3600000).toISOString() },
      ];
      return send(res, 200, {
        schema: "eridian.access_log_list/v1",
        service_id: svc.id,
        enabled: !!e.access_log?.enabled,
        nodes: edges.map((x, i) => ({
          node_id: x.node_id,
          name: x.name,
          state: i === 1 ? "offline" : "ok",
          ...(i === 1
            ? { message: "its logs stay on it until it is back" }
            : { log: { files, total: 2, total_bytes: 14 << 20, oldest_at: new Date(Date.now() - day).toISOString(), ...(i === 0 ? {} : { dropped: 42, paused: "less than 512 MiB of the disk is free" }) } }),
        })),
      });
    }
    const n = Number(url.searchParams.get("tail") ?? 0);
    if (n) return send(res, 200, logLines(svc, Math.min(n, 1000)), { "content-type": "application/x-ndjson", "cache-control": "no-store" });
    return send(res, 200, logLines(svc, 200), { "content-type": "application/x-ndjson", "content-disposition": `attachment; filename="${url.searchParams.get("file") ?? "log"}"` });
  }

  // Services.
  if (p === "/api/v1/services" && req.method === "POST") {
    const e = split(body);
    const bad = invalid(e, body);
    if (bad) return refuse(res, 400, bad[0], bad[1], bad[2]);
    const r = await pass(body);
    const out = json(r);
    if (ok(r) && out?.id) services.set(out.id, e);
    return relay(res, r, ok(r) ? merge(out, e) : undefined);
  }
  if (p === "/api/v1/services" && req.method === "GET") {
    const r = await pass();
    const out = json(r);
    if (ok(r)) for (const s of out?.items ?? []) merge(s, services.get(s.id));
    return relay(res, r, ok(r) ? out : undefined);
  }
  if ((m = p.match(/^\/api\/v1\/services\/([^/]+)$/))) {
    const r = await pass();
    if (req.method === "DELETE" && ok(r)) services.delete(m[1]);
    const out = json(r);
    return relay(res, r, ok(r) && out?.id ? merge(out, services.get(m[1])) : undefined);
  }
  if ((m = p.match(/^\/api\/v1\/services\/([^/]+)\/targets$/))) {
    const r = await pass();
    const out = json(r);
    if (ok(r) && services.get(m[1])?.signed_urls) {
      const t = out.targets.find((x) => x.name === "lax-edge-01" && x.state === "serving");
      if (t) {
        Object.assign(t, { state: "unsupported", delivered: false, missing: ["signed_urls"], message: "this server runs a version without signed URLs; upgrade it" });
        out.serving--;
      }
    }
    return relay(res, r, ok(r) ? out : undefined);
  }

  // Drafts.
  if (p === "/api/v1/drafts" && req.method === "POST") {
    const e = body?.spec ? split(body.spec) : clone(services.get(body?.service_id));
    const r = await pass(body);
    const out = json(r);
    if (ok(r) && out?.id) drafts.set(out.id, e);
    return relay(res, r, ok(r) ? (merge(out.spec, e), out) : undefined);
  }
  if (p === "/api/v1/drafts" && req.method === "GET") {
    const r = await pass();
    const out = json(r);
    if (ok(r)) for (const d of out?.items ?? []) merge(d.spec, drafts.get(d.id));
    return relay(res, r, ok(r) ? out : undefined);
  }
  if ((m = p.match(/^\/api\/v1\/drafts\/([^/]+)$/))) {
    const e = req.method === "PUT" && body?.spec ? split(body.spec) : undefined;
    const r = await pass(body);
    const out = json(r);
    if (ok(r) && e) drafts.set(m[1], e);
    if (ok(r) && req.method === "DELETE") drafts.delete(m[1]);
    return relay(res, r, ok(r) && out?.spec ? (merge(out.spec, drafts.get(m[1])), out) : undefined);
  }
  if ((m = p.match(/^\/api\/v1\/drafts\/([^/]+)\/(preview|rollout|rollout\/preview)$/))) {
    const d = json(await upstream(req, `/api/v1/drafts/${m[1]}`, "GET"));
    const next = drafts.get(m[1]) ?? {};
    const cur = d?.base_revision ? (services.get(d.service_id) ?? {}) : undefined;
    const removed = lost(cur, next);
    const plus = added(cur, next);
    if (m[2] === "rollout" && removed.length && url.searchParams.get("allow_unprotect") !== "1")
      return refuse(res, 422, "failed_precondition", removed[0], `this removes ${removed[0]} from the service; repeat the request with allow_unprotect=1 if that is intended`, { reason: "unprotect", fields: removed.join(",") });
    if (m[2] === "rollout" && invalid(next, d?.spec)) {
      const bad = invalid(next, d?.spec);
      return refuse(res, 400, bad[0], `spec.${bad[1]}`, bad[2]);
    }
    const r = await pass(body);
    const out = json(r);
    if (!ok(r) || !out) return relay(res, r);
    if (m[2] === "preview") {
      const probs = previewProblems(cur, next, d?.spec);
      out.problems = [...(out.problems ?? []), ...probs];
      if (probs.some((x) => x.severity === "error")) out.valid = false;
      if (removed.length || plus.length) out.protection = { ...(plus.length ? { added: plus } : {}), ...(removed.length ? { removed } : {}) };
      for (const k of EDGE) if (JSON.stringify(next[k]) !== JSON.stringify(cur?.[k]) && !out.changes.includes(k)) out.changes.push(k);
    }
    if (m[2] === "rollout/preview" && plus.length && (out.stages?.length ?? 1) > 1)
      out.warnings = ["servers of later stages keep serving without the new protection until their stage is released; a new protection is complete only when the rollout is complete"];
    if (m[2] === "rollout") {
      services.set(out.service_id, next);
      drafts.delete(m[1]);
    }
    return relay(res, r, out);
  }

  const r = await pass();
  return relay(res, r);
}

http
  .createServer((req, res) => {
    handle(req, res).catch((e) => {
      log.push(String(e));
      if (!res.headersSent) refuse(res, 502, "unavailable", "", `mock: ${e?.message ?? e}`);
      else res.end();
    });
  })
  .listen(LISTEN, "127.0.0.1", () => console.log(`edge mock on http://127.0.0.1:${LISTEN} in front of ${UP.origin}`));
