// Edge settings on the service page (contract v47 section 15): what is on,
// and the three tools "Check a request", "Create link" and "Access log".

import { useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { can } from "../../access";
import type { ApiError } from "../../api/client";
import type { Session } from "../../api/types";
import { Loading } from "../../components/States";
import { linkHandler } from "../../router";
import { nodePath, when } from "../../servers/common";
import { CopyButton, Field, fieldError, InlineError, toApiError } from "../../setup";
import { Card, Dialog, StatusBadge } from "../../ui";
import { delivery, type DeliveryService, type ServiceDraft } from "../api";
import { Facts } from "../parts";
import { edgeApi } from "./api";
import { accessSummary, checkGaps, deliverySummary, fromEdge, linkHosts, logsSummary, logTime, orderSteps, protections, reasonText, rulesSummary, secondsText, sizeText, stepName } from "./model";
import type { AccessLogLine, AccessLogList, EdgeCheck, EdgeCheckRequest, EdgeCheckStep, SignedLink, SignedLinkRequest } from "./types";
import "./edge.css";

/** "Protected": the service has a setting without which a server must not serve it. */
export function ProtectedBadge({ s }: { s: DeliveryService }) {
  const p = protections(s);
  if (!p.length) return null;
  return (
    <span title={`Protected by ${p.map((x) => x.text).join(", ")}`}>
      <StatusBadge tone="accent">Protected</StatusBadge>
    </span>
  );
}

type Tool = "" | "check" | "link" | "log";

export function EdgeCard({ s, session, zones }: { s: DeliveryService; session: Session; zones: readonly { service_id: string; hostname: string }[] }) {
  // An alert about dropped log lines links here with tool=log: the access log opens at once (for those who may read it).
  const [tool, setTool] = useState<Tool>(() => (new URLSearchParams(globalThis.location?.search ?? "").get("tool") === "log" && can(session, "service_log.read") ? "log" : ""));
  const e = useMemo(() => fromEdge(s, s.cache?.negative), [s]);
  const proxy = s.origin.kind === "proxy";
  const edit = !!can(session, "service.edit");
  const logs = !!can(session, "service_log.read");
  const prot = protections(s);
  const neg = s.cache?.negative;
  return (
    <>
      <Card
        title="Delivery & access"
        level={3}
        meta={prot.length ? <ProtectedBadge s={s} /> : undefined}
        actions={
          <>
            <button type="button" className="small-btn" onClick={() => setTool("check")}>
              Check a request
            </button>
            {edit && s.signed_urls ? (
              <button type="button" className="small-btn" onClick={() => setTool("link")}>
                Create link
              </button>
            ) : null}
            {logs ? (
              <button type="button" className="small-btn" onClick={() => setTool("log")}>
                Access log
              </button>
            ) : null}
          </>
        }
      >
        <Facts
          rows={[
            { label: "Delivery", value: deliverySummary(e, proxy, s.listeners.includes("https")) },
            { label: "Access", value: accessSummary(e) },
            { label: "Path rules", value: rulesSummary(e) },
            { label: "Logs", value: logsSummary(e) },
            neg && {
              label: "Kept in memory",
              value: [neg.not_found_ttl_seconds ? `“not found” for ${secondsText(neg.not_found_ttl_seconds)}` : "", neg.redirect_ttl_seconds ? `redirects for ${secondsText(neg.redirect_ttl_seconds)}` : ""]
                .filter(Boolean)
                .join(" · "),
            },
          ]}
        />
      </Card>
      <CheckDialog open={tool === "check"} s={s} onClose={() => setTool("")} />
      {edit && s.signed_urls ? <LinkDialog open={tool === "link"} s={s} hosts={linkHosts(s.domains, zones, s.id)} onClose={() => setTool("")} /> : null}
      {logs ? <LogDialog open={tool === "log"} s={s} onClose={() => setTool("")} /> : null}
    </>
  );
}

// ---- Create link (section 9.5) ----

const LINK_TIMES = [
  { value: "900", label: "15 minutes" },
  { value: "3600", label: "1 hour" },
  { value: "86400", label: "1 day" },
  { value: "604800", label: "7 days" },
  { value: "2592000", label: "30 days" },
];

function LinkDialog({ open, s, hosts, onClose }: { open: boolean; s: DeliveryService; hosts: string[]; onClose: () => void }) {
  const max = s.signed_urls?.max_lifetime_seconds || 604800;
  const times = LINK_TIMES.filter((t) => Number(t.value) <= max);
  const [host, setHost] = useState(hosts[0] ?? "");
  const [scope, setScope] = useState<SignedLinkRequest["scope"]>("path");
  const [path, setPath] = useState(s.path_prefix);
  const [query, setQuery] = useState("");
  const [ttl, setTtl] = useState(times.some((t) => t.value === "3600") ? "3600" : (times[0]?.value ?? String(max)));
  const [ip, setIp] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [link, setLink] = useState<SignedLink | null>(null);
  const close = () => {
    if (busy) return;
    // A link gives access: it does not stay on screen after the dialog.
    setLink(null);
    setError(null);
    onClose();
  };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setLink(null);
    try {
      setLink(
        await edgeApi.signedLink(s.id, {
          host,
          scope,
          path: path.trim(),
          expires_in_seconds: Number(ttl),
          ...(scope === "path" && query.trim() ? { query: query.trim().replace(/^\?/, "") } : {}),
          ...(ip.trim() ? { client_ip: ip.trim() } : {}),
        }),
      );
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const fe = (k: string) => fieldError(error, k);
  return (
    <Dialog
      open={open}
      title={`Create link · ${s.name}`}
      onClose={close}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={close} disabled={busy}>
            Close
          </button>
          <button type="submit" form="eg-link-form" className="primary" disabled={busy || !host || !path.trim()}>
            {busy ? "Creating…" : link ? "Create another" : "Create link"}
          </button>
        </>
      }
    >
      <form id="eg-link-form" className="stack" onSubmit={submit}>
        <div className="form-grid">
          <Field label="Host" hint="A domain or zone address of this service." error={fe("host")}>
            {(p) => (
              <select {...p} value={host} onChange={(e) => setHost(e.target.value)}>
                {hosts.map((h) => (
                  <option key={h} value={h}>
                    {h}
                  </option>
                ))}
              </select>
            )}
          </Field>
          <Field label="The link opens" error={fe("scope")}>
            {(p) => (
              <select {...p} value={scope} onChange={(e) => setScope(e.target.value as SignedLinkRequest["scope"])}>
                <option value="path">One file</option>
                <option value="prefix">Everything below a folder</option>
              </select>
            )}
          </Field>
          <Field
            label={scope === "path" ? "Path of the file" : "Folder"}
            hint={scope === "path" ? `Starts with ${s.path_prefix}. A name with an encoded slash (%2F) cannot be signed.` : `Starts with ${s.path_prefix} and ends with /.`}
            error={fe("path")}
          >
            {(p) => <input {...p} value={path} spellCheck={false} data-autofocus onChange={(e) => setPath(e.target.value)} />}
          </Field>
          <Field label="Works for" hint={`This service allows at most ${secondsText(max)}.`} error={fe("expires_in_seconds")}>
            {(p) => (
              <select {...p} value={ttl} onChange={(e) => setTtl(e.target.value)}>
                {(times.length ? times : [{ value: String(max), label: secondsText(max) }]).map((t) => (
                  <option key={t.value} value={t.value}>
                    {t.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
        </div>
        <details className="dl-more-options">
          <summary>Query string and visitor address</summary>
          <div className="form-grid">
            {scope === "path" ? (
              <Field label="Query string" hint="Signed with the link: changing it later breaks the link." error={fe("query")}>
                {(p) => <input {...p} value={query} spellCheck={false} placeholder="v=2" onChange={(e) => setQuery(e.target.value)} />}
              </Field>
            ) : null}
            <Field label="Only for this visitor address" hint="Optional. The link fails when the visitor's address changes, or differs between IPv4 and IPv6." error={fe("client_ip")}>
              {(p) => <input {...p} value={ip} spellCheck={false} onChange={(e) => setIp(e.target.value)} />}
            </Field>
          </div>
        </details>
        <InlineError error={error && !["host", "scope", "path", "expires_in_seconds", "query", "client_ip"].includes(error.field ?? "") ? error : null} />
        {link ? (
          <div className="stack" role="status">
            <div className="cmd-row">
              <code className="cmd-text eg-key" tabIndex={0} aria-label="Signed link">
                {link.url}
              </code>
              <CopyButton text={link.url} label="signed link" />
            </div>
            <p className="eg-fixed">
              Anyone who has this link can open {scope === "path" ? "the file" : "the folder"} until {when(link.expires_at)}. It is not stored anywhere: copy it now. Creating it was written to the
              audit log, without the link.
            </p>
          </div>
        ) : null}
      </form>
    </Dialog>
  );
}

// ---- Check a request (section 11.4) ----

// "Not checked" is never shown as passed: an edge runs that step and may refuse the request there.
const resultText = { pass: "Passed", stop: "Stopped here", not_used: "Not used", not_checked: "Not checked" } as const;

function StepList({ steps, label }: { steps: readonly EdgeCheckStep[]; label: string }) {
  return (
    <ol className="eg-steps" aria-label={label}>
      {steps.map((st, i) => (
        <li key={i}>
          <StatusBadge tone={resultTone[st.result] ?? "muted"}>{resultText[st.result] ?? st.result}</StatusBadge>
          <span>
            <strong>{stepName(st.step)}</strong>
            {/* Plain words first; the code stays, small, for those who look it up. */}
            {st.message || st.reason ? <span className="muted"> · {st.message ?? reasonText(st.reason ?? "")}</span> : null}
            {st.reason ? <span className="mono small muted"> ({st.reason})</span> : null}
          </span>
        </li>
      ))}
    </ol>
  );
}
const resultTone = { pass: "good", stop: "bad", not_used: "muted", not_checked: "warn" } as const;
const cacheText = { share: "a file of the share folder, not cached", uncached: "not cached (no cache policy)", bypass: "kept out of the cache by a path rule", cache: "cached" } as const;
const CHECK_LIMITS = "The check runs this service's rules on the controller. It contacts no server and changes nothing. It does not cover rate limits, and it does not know whether the file exists.";

function CheckDialog({ open, s, onClose }: { open: boolean; s: DeliveryService; onClose: () => void }) {
  const https = s.listeners.includes("https");
  const [url, setUrl] = useState(`${https ? "https" : "http"}://${s.domains[0] ?? ""}${s.path_prefix}`);
  const [method, setMethod] = useState<EdgeCheckRequest["method"]>("GET");
  const [ip, setIp] = useState("");
  const [origin, setOrigin] = useState("");
  const [encoding, setEncoding] = useState("gzip, br");
  const [drafts, setDrafts] = useState<ServiceDraft[]>([]);
  const [draft, setDraft] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [res, setRes] = useState<EdgeCheck | null>(null);
  // A new answer comes into view: the status and any stop or unchecked step are right below its top.
  const resultRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (res) resultRef.current?.scrollIntoView({ block: "start" });
  }, [res]);
  useEffect(() => {
    if (!open) return;
    const ctl = new AbortController();
    delivery.drafts(s.id, ctl.signal).then(
      (d) => !ctl.signal.aborted && setDrafts(d.filter((x) => x.service_id === s.id)),
      () => undefined,
    );
    return () => ctl.abort();
  }, [open, s.id]);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      setRes(
        await edgeApi.check(s.id, {
          url: url.trim(),
          method,
          ...(draft ? { draft_id: draft } : {}),
          ...(ip.trim() ? { client_ip: ip.trim() } : {}),
          ...(origin.trim() ? { origin: origin.trim() } : {}),
          ...(encoding ? { accept_encoding: encoding } : {}),
        }),
      );
    } catch (err) {
      setRes(null);
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const fe = (k: string) => fieldError(error, k);
  return (
    <Dialog
      open={open}
      title={`Check a request · ${s.name}`}
      onClose={onClose}
      size="lg"
      footer={
        <>
          <button type="button" onClick={onClose}>
            Close
          </button>
          <button type="submit" form="eg-check-form" className="primary" disabled={busy || !url.trim()}>
            {busy ? "Checking…" : "Check"}
          </button>
        </>
      }
    >
      <form id="eg-check-form" className="stack wide" onSubmit={submit}>
        <div className="form-grid">
          <Field label="Address to check" hint="A full address of this service. Paste a signed link to check its signature." error={fe("url")}>
            {(p) => <input {...p} value={url} spellCheck={false} data-autofocus onChange={(e) => setUrl(e.target.value)} />}
          </Field>
          <Field label="Method" error={fe("method")}>
            {(p) => (
              <select {...p} value={method} onChange={(e) => setMethod(e.target.value as EdgeCheckRequest["method"])}>
                <option value="GET">GET</option>
                <option value="HEAD">HEAD</option>
                <option value="OPTIONS">OPTIONS (CORS preflight)</option>
              </select>
            )}
          </Field>
          <Field label="Visitor address" hint="Optional, for address and country rules." error={fe("client_ip")}>
            {(p) => <input {...p} value={ip} spellCheck={false} placeholder="203.0.113.7" onChange={(e) => setIp(e.target.value)} />}
          </Field>
          <Field label="Asking website (Origin)" hint="Optional, for CORS." error={fe("origin")}>
            {(p) => <input {...p} value={origin} spellCheck={false} placeholder="https://app.example.com" onChange={(e) => setOrigin(e.target.value)} />}
          </Field>
          <Field label="Browser accepts" error={fe("accept_encoding")}>
            {(p) => (
              <select {...p} value={encoding} onChange={(e) => setEncoding(e.target.value)}>
                <option value="gzip, br">gzip and Brotli</option>
                <option value="gzip">gzip</option>
                <option value="">No compression</option>
              </select>
            )}
          </Field>
          {drafts.length ? (
            <Field label="Settings" hint="Check a draft before it is rolled out." error={fe("draft_id")}>
              {(p) => (
                <select {...p} value={draft} onChange={(e) => setDraft(e.target.value)}>
                  <option value="">Published (revision {s.revision})</option>
                  {drafts.map((d) => (
                    <option key={d.id} value={d.id}>
                      Draft, updated {when(d.updated_at)}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          ) : null}
        </div>
        <InlineError error={error && !["url", "method", "client_ip", "origin", "accept_encoding", "draft_id"].includes(error.field ?? "") ? error : null} />
      </form>
      <div ref={resultRef} className="stack wide eg-result" aria-live="polite">
        {res ? (
          <>
            <p className="eg-status">
              {res.status === 0 ? (
                <strong className="tone-warn">This service does not answer that address.</strong>
              ) : (
                <>
                  A server would answer <strong className={res.status < 400 ? "tone-good" : "tone-bad"}>{res.status}</strong>
                  {res.status === 200 ? " if the file exists" : ""}
                </>
              )}
              {res.location ? (
                <>
                  {" "}
                  · to <span className="mono eg-wrap">{res.location}</span>
                </>
              ) : null}
              {res.rule ? (
                <>
                  {" "}
                  · path rule <span className="mono">{res.rule.name}</span>
                </>
              ) : null}
              {res.cache ? ` · ${cacheText[res.cache.mode] ?? res.cache.mode}${res.cache.ttl_seconds ? ` for ${secondsText(res.cache.ttl_seconds)}${res.cache.ttl_from ? ` (set by the ${res.cache.ttl_from})` : ""}` : ""}` : ""}
            </p>
            {!res.complete ? (
              <p className="eg-fixed" role="note">
                <strong>Not everything could be checked.</strong> {checkGaps(res.steps)} A server runs {res.steps.filter((x) => x.result === "not_checked").length === 1 ? "that step" : "those steps"} and may
                still refuse the request there.
              </p>
            ) : null}
            <StepList steps={orderSteps(res.steps).shown} label="Steps" />
            {orderSteps(res.steps).unused.length ? (
              <details className="dl-more-options">
                <summary>Show steps that are not used ({orderSteps(res.steps).unused.length})</summary>
                <StepList steps={orderSteps(res.steps).unused} label="Steps that are not used" />
              </details>
            ) : null}
            {res.headers?.length ? (
              <div className="table-wrap">
                <table className="table">
                  <caption className="muted small">Headers of the answer</caption>
                  <tbody>
                    {res.headers.map((h, i) => (
                      <tr key={i}>
                        <th scope="row" className="mono small">
                          {h.name}
                        </th>
                        <td className="mono small eg-wrap">{h.value}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            ) : null}
            {res.notes?.length ? (
              <ul className="eg-files" aria-label="Notes">
                {res.notes.map((x, i) => (
                  <li key={i}>{x}</li>
                ))}
              </ul>
            ) : null}
          </>
        ) : null}
        <p className="eg-fixed">{CHECK_LIMITS}</p>
      </div>
    </Dialog>
  );
}

// ---- Access log (section 12.4) ----

const logNodeText = { ok: "Reachable", offline: "Offline: cannot be read", unsupported: "Needs an upgrade: no access logs", error: "Could not be read" } as const;
const logNodeTone = { ok: "good", offline: "warn", unsupported: "warn", error: "bad" } as const;
const TAILS = ["50", "200", "1000"];

function LogDialog({ open, s, onClose }: { open: boolean; s: DeliveryService; onClose: () => void }) {
  const [list, setList] = useState<AccessLogList | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [node, setNode] = useState("");
  const [n, setN] = useState("50");
  const [busy, setBusy] = useState(false);
  const [lines, setLines] = useState<AccessLogLine[] | null>(null);
  // Asked for when the dialog opens and when the user refreshes; never on a timer: every read is written to the audit log.
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    if (!open) return;
    const ctl = new AbortController();
    setList(null);
    setLines(null);
    setError(null);
    edgeApi.accessLog(s.id, ctl.signal).then(
      (l) => {
        if (ctl.signal.aborted) return;
        setList(l);
        setNode((cur) => (l.nodes.some((x) => x.node_id === cur && x.state === "ok") ? cur : (l.nodes.find((x) => x.state === "ok")?.node_id ?? "")));
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [open, s.id, nonce]);
  const tail = async () => {
    setBusy(true);
    setError(null);
    try {
      setLines(await edgeApi.accessLogTail(s.id, node, Number(n)));
    } catch (e) {
      setLines(null);
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const sel = list?.nodes.find((x) => x.node_id === node);
  const files = sel?.log?.files ?? [];
  return (
    <Dialog
      open={open}
      title={`Access log · ${s.name}`}
      onClose={onClose}
      size="lg"
      footer={
        <button type="button" onClick={onClose}>
          Close
        </button>
      }
    >
      <div className="stack wide">
        <p className="muted small">
          Logs stay on each server and are read from there when you ask. They hold personal data; every read is written to the audit log, so nothing here refreshes by itself. There is
          no search across servers.
          {list && !list.enabled ? " Logging is off for this service: only files written before it was turned off are listed." : ""}
        </p>
        {!list && !error ? <Loading label="Asking the servers for their log files" /> : null}
        {list && list.nodes.length === 0 ? <p className="muted">No server of this service has a log.</p> : null}
        {list && list.nodes.length ? (
          <>
            <div className="table-wrap eg-nodes">
              <table className="table">
                <caption className="visually-hidden">Log files per server</caption>
                <thead>
                  <tr>
                    <th scope="col">Server</th>
                    <th scope="col">State</th>
                    <th scope="col">Oldest line</th>
                    <th scope="col">Files</th>
                  </tr>
                </thead>
                <tbody>
                  {list.nodes.map((x) => (
                    <tr key={x.node_id}>
                      <th scope="row">
                        <a href={nodePath(x.node_id)} onClick={linkHandler(nodePath(x.node_id))}>
                          {x.name}
                        </a>
                      </th>
                      <td>
                        <StatusBadge tone={logNodeTone[x.state] ?? "warn"}>{logNodeText[x.state] ?? x.state}</StatusBadge>
                        {x.log?.paused ? <span className="tone-warn small"> · not writing: {x.log.paused}</span> : null}
                        {x.log?.dropped ? <span className="tone-warn small"> · {x.log.dropped.toLocaleString()} lines dropped</span> : null}
                        {x.message ? <span className={`small ${x.state === "error" ? "tone-bad" : "muted"}`}> · {x.message}</span> : null}
                      </td>
                      <td>{x.log?.oldest_at ? when(x.log.oldest_at) : "—"}</td>
                      <td>{x.log?.total ? `${x.log.total} · ${sizeText(x.log.total_bytes)}` : "None"}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            <div className="form-grid eg-tail">
              <Field label="Server">
                {(p) => (
                  <select {...p} value={node} onChange={(e) => (setNode(e.target.value), setLines(null))}>
                    {list.nodes.map((x) => (
                      <option key={x.node_id} value={x.node_id} disabled={x.state !== "ok"}>
                        {x.name}
                        {x.state === "ok" ? "" : ` (${(logNodeText[x.state] ?? x.state).toLowerCase()})`}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
              <Field label="Latest lines">
                {(p) => (
                  <select {...p} value={n} onChange={(e) => setN(e.target.value)}>
                    {TAILS.map((t) => (
                      <option key={t} value={t}>
                        {t}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
              <div className="form-actions">
                <button type="button" className="primary" disabled={busy || sel?.state !== "ok"} onClick={() => void tail()}>
                  {busy ? "Reading…" : lines ? "Read again" : "Show latest lines"}
                </button>
                <button type="button" disabled={busy} onClick={() => setNonce((v) => v + 1)}>
                  Refresh the list
                </button>
              </div>
            </div>
          </>
        ) : null}
        <InlineError error={error} />
        <div aria-live="polite" className="stack wide">
          {lines && lines.length === 0 ? <p className="muted">This server has written no line yet.</p> : null}
          {lines?.length ? (
            <div className="table-wrap eg-log">
              <table className="table">
                <caption className="muted small">
                  Latest {lines.length} lines of {sel?.name ?? "the server"}, newest last
                </caption>
                <thead>
                  <tr>
                    <th scope="col">Time (UTC)</th>
                    <th scope="col">Status</th>
                    <th scope="col">Request</th>
                    <th scope="col">Bytes</th>
                    <th scope="col">Cache</th>
                    <th scope="col">Visitor</th>
                    <th scope="col">Note</th>
                  </tr>
                </thead>
                <tbody>
                  {lines.map((l, i) => (
                    <tr key={i}>
                      <td className="mono small">{logTime(String(l.time ?? ""))}</td>
                      <td className={Number(l.status) >= 400 ? "tone-bad" : undefined}>{l.status ?? "—"}</td>
                      <td className="mono small eg-wrap">
                        {l.method ?? ""} {l.path ?? ""}
                      </td>
                      <td>{l.bytes?.toLocaleString() ?? "—"}</td>
                      <td>{l.cache ?? "—"}</td>
                      <td className="mono small">
                        {l.client_ip ?? "—"}
                        {l.country ? ` · ${l.country}` : ""}
                      </td>
                      <td className="small eg-wrap">
                        {l.refused ? (
                          <>
                            Refused: {reasonText(l.refused)} <span className="mono muted">({l.refused})</span>
                          </>
                        ) : null}
                        {l.refused && l.rule ? " · " : ""}
                        {l.rule ? `rule ${l.rule}` : ""}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : null}
        </div>
        {sel && files.length ? (
          <details className="dl-more-options">
            <summary>Download whole files of {sel.name}</summary>
            <ul className="eg-files">
              {files.map((f) => (
                <li key={f.name}>
                  <a href={edgeApi.accessLogFileUrl(s.id, sel.node_id, f.name)} download={f.name}>
                    {f.name}
                  </a>{" "}
                  <span className="muted small">
                    {sizeText(f.size)}
                    {f.started_at ? ` · from ${when(f.started_at)}` : ""}
                  </span>
                </li>
              ))}
            </ul>
          </details>
        ) : null}
      </div>
    </Dialog>
  );
}
