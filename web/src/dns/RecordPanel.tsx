// Right pane: the selected record set as a form fitted to its type, its
// lock reason when it cannot be edited, and "Answers right now": what each
// nameserver answers, asked live by the controller.

import { useEffect, useId, useMemo, useRef, useState } from "react";
import { Combobox, type ComboOption } from "../components/Combobox";
import { delivery } from "../delivery/api";
import { linkHandler } from "../router";
import { StatusBadge } from "../ui";
import { dnsApi } from "./api";
import type { DnsContext } from "./DnsPage";
import {
  answerView,
  describe,
  emptyRow,
  fmtTTL,
  formErrors,
  formFromSet,
  fullName,
  isEditable,
  lockReason,
  ownerHref,
  relativeName,
  sameForm,
  setFromForm,
  stage,
  stageDelete,
  stagedState,
  TTL_PRESETS,
  unstage,
  type RecordForm,
  type ValueRow,
} from "./model";
import { Note, OwnerBadge, ProxyBadge, toTone, Values } from "./parts";
import { useWorkspace } from "./state";
import { CAA_TAGS, RECORD_TYPES, type DnsAnswerCheck, type DnsDomain, type DnsRecordSet, type RecordType } from "./types";

export function RecordPanel({
  ctx,
  domain,
  selectedKey,
  byKey,
  sets,
  proxiable,
  select,
  onBack,
}: {
  ctx: DnsContext;
  domain: DnsDomain;
  selectedKey: string;
  byKey: Map<string, DnsRecordSet>;
  sets: DnsRecordSet[];
  proxiable: boolean;
  select: (key: string) => void;
  onBack?: (() => void) | undefined;
}) {
  const [ws, setWs] = useWorkspace(domain.id);
  const isNew = selectedKey === "+new";
  const shown = isNew ? undefined : sets.find((s) => `${s.name}/${s.type}` === selectedKey);
  const base = isNew ? undefined : byKey.get(selectedKey);
  const st = stagedState(ws.staged[selectedKey]);

  if (!selectedKey) {
    return (
      <aside id="dns-panel" className="dns-panel ui-card" aria-label="Record">
        <div className="dns-pad">
          <p className="muted">Choose a record to see it, change it, and check what your nameservers answer.</p>
          {ctx.canEdit ? (
            <button type="button" className="primary" onClick={() => select("+new")}>
              Add record
            </button>
          ) : null}
        </div>
      </aside>
    );
  }
  if (!isNew && !shown) {
    return (
      <aside id="dns-panel" className="dns-panel ui-card" aria-label="Record">
        <div className="dns-pad">
          {onBack ? <BackButton onBack={onBack} /> : null}
          <p className="muted">This record is not in the list any more (deleted or renamed).</p>
        </div>
      </aside>
    );
  }
  const title = isNew ? "New record" : fullName(shown!.name, domain.name);
  return (
    <aside id="dns-panel" className={`dns-panel${ctx.phone ? " dns-panel-full" : ""}`} aria-label={`Record ${title}`}>
      <section className="ui-card dns-pad">
        {onBack ? <BackButton onBack={onBack} /> : null}
        <h3 className="dns-panel-title">
          {title} {shown ? <span className="dns-type">{shown.type}</span> : null}
        </h3>
        {shown ? <p className="muted dns-panel-what">{describe(shown)}</p> : null}
        {(ws.problems?.[selectedKey] ?? []).map((m, i) => (
          <p key={i} className="form-error" role="alert">
            The controller refused this change: {m}
          </p>
        ))}
        {shown && !isEditable(shown) ? (
          <Locked set={shown} hosted={domain.backend === "eridian"} ttlDefault={domain.default_ttl || 3600} />
        ) : st === "deleted" ? (
          <>
            <Note tone="warn">This record will be deleted when you apply.</Note>
            <Values values={base?.values ?? []} />
            <div className="actions dns-foot">
              <button type="button" onClick={() => setWs((w) => ({ ...w, staged: unstage(w.staged, selectedKey) }))}>
                Keep record
              </button>
            </div>
          </>
        ) : !ctx.canEdit ? (
          <ReadOnly set={shown!} hosted={domain.backend === "eridian"} ttlDefault={domain.default_ttl || 3600} />
        ) : (
          <EditForm
            key={selectedKey}
            ctx={ctx}
            domain={domain}
            formKey={selectedKey}
            current={shown}
            base={base}
            proxiable={proxiable}
            byKey={byKey}
            onStaged={(key) => select(key)}
            onDelete={() => {
              setWs((w) => {
                const forms = { ...w.forms };
                delete forms[selectedKey];
                return { ...w, forms, staged: shown ? stageDelete(w.staged, base ?? shown) : w.staged };
              });
              // A record that was only added here is gone now: back to the list.
              if (!base) select("");
            }}
          />
        )}
      </section>
      {!isNew && shown ? <Answers domain={domain} set={shown} staged={!!st} saved={`${base?.ttl ?? ""}|${(base ?? shown).values.join(",")}`} /> : null}
    </aside>
  );
}

function BackButton({ onBack }: { onBack: () => void }) {
  return (
    <button type="button" className="link dns-back" onClick={onBack}>
      <span aria-hidden="true">← </span>All records
    </button>
  );
}

function Locked({ set, hosted, ttlDefault }: { set: DnsRecordSet; hosted: boolean; ttlDefault: number }) {
  const href = ownerHref(set);
  return (
    <>
      <Note>
        {lockReason(set)}{" "}
        {href ? (
          <a href={href} onClick={linkHandler(href)}>
            {set.owner === "nameserver" ? "Open Nameservers" : `Open the ${set.owner === "zone" ? "zone" : "certificates"}`}
          </a>
        ) : null}
      </Note>
      <dl className="dns-facts">
        <dt>Kept by</dt>
        <dd>
          <OwnerBadge set={set} link />
        </dd>
        <dt>Values</dt>
        <dd>
          <Values values={set.values} />
        </dd>
        <dt>Remember for</dt>
        <dd>{fmtTTL(set.ttl, hosted, ttlDefault)}</dd>
      </dl>
    </>
  );
}

function ReadOnly({ set, hosted, ttlDefault }: { set: DnsRecordSet; hosted: boolean; ttlDefault: number }) {
  return (
    <dl className="dns-facts">
      <dt>Values</dt>
      <dd>
        <Values values={set.values} /> <ProxyBadge set={set} />
      </dd>
      <dt>Remember for</dt>
      <dd>{fmtTTL(set.ttl, hosted, ttlDefault)}</dd>
      <dt>Editing</dt>
      <dd className="muted">Your role can read DNS but not change it.</dd>
    </dl>
  );
}

const TARGET_TYPES = new Set(["CNAME", "ALIAS", "NS", "MX", "SRV"]);

/** The record form. Text typed here is kept per record until it is added or discarded. */
function EditForm({
  ctx,
  domain,
  formKey,
  current,
  base,
  proxiable,
  byKey,
  onStaged,
  onDelete,
}: {
  ctx: DnsContext;
  domain: DnsDomain;
  formKey: string;
  current: DnsRecordSet | undefined;
  base: DnsRecordSet | undefined;
  proxiable: boolean;
  byKey: Map<string, DnsRecordSet>;
  onStaged: (key: string) => void;
  onDelete: () => void;
}) {
  const [ws, setWs] = useWorkspace(domain.id);
  const hosted = domain.backend === "eridian";
  const initial = useMemo(() => formFromSet(current), [current]);
  const form = ws.forms[formKey] ?? initial;
  const [tried, setTried] = useState(false);
  const errors = formErrors(form, domain.name, { hosted });
  const id = useId();
  const targets = useTargets(ctx);

  const set = (fn: (f: RecordForm) => RecordForm) =>
    setWs((w) => {
      const next = fn(w.forms[formKey] ?? initial);
      const forms = { ...w.forms };
      if (sameForm(next, initial)) delete forms[formKey];
      else forms[formKey] = next;
      return { ...w, forms };
    });
  const setRow = (i: number, patch: Partial<ValueRow>) => set((f) => ({ ...f, rows: f.rows.map((r, j) => (j === i ? { ...r, ...patch } : r)) }));
  const err = (k: string) => (tried || ws.forms[formKey] ? errors[k] : undefined);
  const name = relativeName(form.name, domain.name);
  const proxyOk = proxiable && (form.type === "A" || form.type === "AAAA" || form.type === "CNAME");
  const dirty = !!ws.forms[formKey];

  const add = () => {
    setTried(true);
    if (Object.keys(errors).length) {
      document.getElementById(fid(Object.keys(errors)[0]!))?.focus();
      return;
    }
    const after = setFromForm(form, domain.name, proxiable);
    setWs((w) => {
      const forms = { ...w.forms };
      delete forms[formKey];
      // A new set renamed before applying: drop its old key.
      let staged = w.staged;
      if (!base && current && formKey !== "+new" && formKey !== `${after.name}/${after.type}`) staged = unstage(staged, formKey);
      // The controller's last word on this record is stale once it changes.
      const problems = { ...(w.problems ?? {}) };
      delete problems[formKey];
      delete problems[`${after.name}/${after.type}`];
      return { ...w, forms, problems, staged: stage(staged, byKey, base, after) };
    });
    onStaged(`${after.name}/${after.type}`);
  };
  const multi = form.type !== "CNAME" && form.type !== "ALIAS";
  const fid = (k: string) => `${id}-${k.replace(/\./g, "-")}`;
  const ttlPresets = [0, ...TTL_PRESETS];

  return (
    <form
      className="dns-form"
      noValidate
      onSubmit={(e) => {
        e.preventDefault();
        add();
      }}
    >
      <div className="dns-two">
        <div className="field">
          <label htmlFor={fid("type")}>Type</label>
          <select id={fid("type")} value={form.type} onChange={(e) => set((f) => ({ ...f, type: e.target.value as RecordType, rows: f.rows.length ? f.rows : [emptyRow()] }))} aria-invalid={!!err("type")} aria-describedby={err("type") ? `${fid("type")}-e` : undefined}>
            {RECORD_TYPES.map((t) => (
              <option key={t} value={t} disabled={t === "ALIAS" && !hosted}>
                {t}
                {t === "ALIAS" ? " (domain itself only)" : ""}
              </option>
            ))}
          </select>
          {err("type") ? (
            <p className="field-error" id={`${fid("type")}-e`}>
              {err("type")}
            </p>
          ) : null}
        </div>
        <div className="field">
          <label htmlFor={fid("ttl")}>Remember for</label>
          <select id={fid("ttl")} value={form.ttl} onChange={(e) => set((f) => ({ ...f, ttl: e.target.value }))}>
            {ttlPresets.map((t) => (
              <option key={t} value={String(t)}>
                {fmtTTL(t, hosted, domain.default_ttl || 3600)}
              </option>
            ))}
            <option value="custom">Other…</option>
          </select>
          {form.ttl === "custom" ? (
            <input
              id={fid("ttlCustom")}
              inputMode="numeric"
              aria-label="Seconds"
              value={form.ttlCustom}
              onChange={(e) => set((f) => ({ ...f, ttlCustom: e.target.value }))}
              aria-invalid={!!err("ttl")}
              placeholder="Seconds"
            />
          ) : null}
          {err("ttl") ? <p className="field-error">{err("ttl")}</p> : null}
        </div>
      </div>
      <div className="field">
        <label htmlFor={fid("name")}>Name</label>
        <input
          id={fid("name")}
          value={form.name}
          onChange={(e) => set((f) => ({ ...f, name: e.target.value }))}
          spellCheck={false}
          autoComplete="off"
          placeholder={form.type === "SRV" ? "_sip._tcp" : "www"}
          aria-invalid={!!err("name")}
          aria-describedby={`${fid("name")}-h`}
        />
        <p className="field-hint" id={`${fid("name")}-h`}>
          {err("name") ? <span className="field-error">{err("name")} </span> : null}@ means {domain.name} itself.{" "}
          {form.name.trim() ? <span className="mono">= {fullName(name, domain.name)}</span> : null}
        </p>
      </div>
      <fieldset className="dns-values-edit">
        <legend>{valueLegend(form.type)}</legend>
        {err("rows") ? <p className="field-error">{err("rows")}</p> : null}
        {form.rows.map((r, i) => (
          <div key={i} className={`dns-value-row dns-value-${String(form.type).toLowerCase()}`}>
            {form.type === "MX" || form.type === "SRV" ? (
              <label className="dns-small-field">
                <span>Priority</span>
                <input id={fid(`rows.${i}.priority`)} inputMode="numeric" value={r.priority} onChange={(e) => setRow(i, { priority: e.target.value })} aria-invalid={!!err(`rows.${i}.priority`)} />
              </label>
            ) : null}
            {form.type === "SRV" ? (
              <>
                <label className="dns-small-field">
                  <span>Weight</span>
                  <input id={fid(`rows.${i}.weight`)} inputMode="numeric" value={r.weight} onChange={(e) => setRow(i, { weight: e.target.value })} aria-invalid={!!err(`rows.${i}.weight`)} />
                </label>
                <label className="dns-small-field">
                  <span>Port</span>
                  <input id={fid(`rows.${i}.port`)} inputMode="numeric" value={r.port} onChange={(e) => setRow(i, { port: e.target.value })} aria-invalid={!!err(`rows.${i}.port`)} />
                </label>
              </>
            ) : null}
            {form.type === "CAA" ? (
              <>
                <label className="dns-small-field">
                  <span>Flags</span>
                  <select value={r.flags} onChange={(e) => setRow(i, { flags: e.target.value })}>
                    <option value="0">0 (normal)</option>
                    <option value="128">128 (critical)</option>
                  </select>
                </label>
                <label className="dns-small-field">
                  <span>Tag</span>
                  <select id={fid(`rows.${i}.tag`)} value={r.tag} onChange={(e) => setRow(i, { tag: e.target.value })}>
                    {CAA_TAGS.map((t) => (
                      <option key={t}>{t}</option>
                    ))}
                  </select>
                </label>
              </>
            ) : null}
            <label className="dns-grow-field">
              <span>{rowLabel(form.type)}</span>
              {form.type === "TXT" ? (
                <textarea id={fid(`rows.${i}`)} rows={2} value={r.text} onChange={(e) => setRow(i, { text: e.target.value })} spellCheck={false} aria-invalid={!!err(`rows.${i}`)} />
              ) : (
                <input
                  id={fid(`rows.${i}`)}
                  value={r.text}
                  onChange={(e) => setRow(i, { text: e.target.value })}
                  spellCheck={false}
                  autoComplete="off"
                  placeholder={placeholder(form.type)}
                  aria-invalid={!!err(`rows.${i}`)}
                />
              )}
            </label>
            {multi && form.rows.length > 1 ? (
              <button type="button" className="ghost dns-row-x" aria-label={`Remove value ${i + 1}`} onClick={() => set((f) => ({ ...f, rows: f.rows.filter((_, j) => j !== i) }))}>
                ×
              </button>
            ) : null}
            {[`rows.${i}`, `rows.${i}.priority`, `rows.${i}.weight`, `rows.${i}.port`, `rows.${i}.tag`].map((k) =>
              err(k) ? (
                <p key={k} className="field-error dns-row-error" role="alert">
                  {err(k)}
                </p>
              ) : null,
            )}
            {(form.type === "A" || form.type === "AAAA" || TARGET_TYPES.has(String(form.type))) && targets.length ? (
              <TargetPick type={form.type} options={targets} onPick={(v) => setRow(i, { text: v })} />
            ) : null}
          </div>
        ))}
        {multi ? (
          <button type="button" className="link" onClick={() => set((f) => ({ ...f, rows: [...f.rows, emptyRow()] }))}>
            Add another value
          </button>
        ) : null}
      </fieldset>
      {proxyOk ? (
        <div className="field">
          <label className="check">
            <input type="checkbox" checked={form.proxied} onChange={(e) => set((f) => ({ ...f, proxied: e.target.checked }))} /> Proxied through Cloudflare
          </label>
          <p className="field-hint">Visitors reach Cloudflare first and Cloudflare reaches this address; the address stays hidden.</p>
        </div>
      ) : null}
      {form.type === "ALIAS" ? <p className="field-hint">ALIAS answers with the current addresses of another name. Every assigned nameserver must support it.</p> : null}
      {form.type === "NS" ? <p className="field-hint">NS below the domain hands that name to other nameservers (a delegation).</p> : null}
      <div className="actions dns-foot">
        {current && formKey !== "+new" ? (
          <button type="button" className="danger" onClick={onDelete}>
            Delete
          </button>
        ) : null}
        {dirty ? (
          <button type="button" onClick={() => set(() => initial)}>
            Undo typing
          </button>
        ) : null}
        <button type="submit" className="primary">
          {formKey === "+new" ? "Add to changes" : "Keep this change"}
        </button>
      </div>
      <p className="field-hint">Nothing is live until you review and apply.</p>
    </form>
  );
}

function valueLegend(t: RecordType): string {
  switch (t) {
    case "A":
      return "Server addresses (IPv4)";
    case "AAAA":
      return "Server addresses (IPv6)";
    case "CNAME":
    case "ALIAS":
      return "Same as this name";
    case "MX":
      return "Mail servers";
    case "NS":
      return "Nameservers";
    case "SRV":
      return "Service locations";
    case "CAA":
      return "Allowed certificate authorities";
    default:
      return "Text";
  }
}

function rowLabel(t: RecordType): string {
  switch (t) {
    case "A":
    case "AAAA":
      return "Address";
    case "MX":
      return "Mail server";
    case "SRV":
      return "Target";
    case "CAA":
      return "Value";
    case "TXT":
      return "Text";
    default:
      return "Target name";
  }
}

function placeholder(t: RecordType): string {
  return ({ A: "192.0.2.10", AAAA: "2001:db8::10", CNAME: "cdn.example.com", ALIAS: "cdn.example.com", NS: "ns1.example.net", MX: "mail.example.com", SRV: "sip.example.com", CAA: "letsencrypt.org" } as Record<string, string>)[t] ?? "";
}

interface Target extends ComboOption {
  kind: "addr4" | "addr6" | "name";
}

/** Eridian servers (public addresses and names) and zones (host names) as picks. */
function useTargets(ctx: DnsContext): Target[] {
  const [zones, setZones] = useState<Target[]>([]);
  useEffect(() => {
    const ctl = new AbortController();
    delivery.zones(ctl.signal).then(
      (zs) => {
        const out: Target[] = [];
        for (const z of zs) {
          out.push({ value: z.hostname, label: z.hostname, hint: "zone lookup host", kind: "name" });
          if (z.edge_domain) out.push({ value: z.edge_domain, label: z.edge_domain, hint: "zone edge domain", kind: "name" });
        }
        !ctl.signal.aborted && setZones(out);
      },
      () => undefined,
    );
    return () => ctl.abort();
  }, []);
  return useMemo(() => {
    const out: Target[] = [...zones];
    for (const s of ctx.nameservers) {
      for (const a of s.addresses ?? []) out.push({ value: a, label: a, hint: `server ${s.node_name}`, kind: a.includes(":") ? "addr6" : "addr4" });
      if (s.public_name) out.push({ value: s.public_name, label: s.public_name, hint: `nameserver ${s.node_name}`, kind: "name" });
    }
    const seen = new Set<string>();
    return out.filter((t) => (seen.has(t.kind + t.value) ? false : (seen.add(t.kind + t.value), true)));
  }, [zones, ctx.nameservers]);
}

function TargetPick({ type, options, onPick }: { type: RecordType; options: Target[]; onPick: (v: string) => void }) {
  const kind = type === "A" ? "addr4" : type === "AAAA" ? "addr6" : "name";
  const opts = options.filter((o) => o.kind === kind);
  if (!opts.length) return null;
  return (
    <div className="dns-target-pick">
      <Combobox value="" options={opts} onChange={onPick} placeholder={kind === "name" ? "Or pick an Eridian zone or server…" : "Or pick an Eridian server…"} />
    </div>
  );
}

/** What each nameserver answers now for the set (never a made-up result). */
function Answers({ domain, set, staged, saved }: { domain: DnsDomain; set: DnsRecordSet; staged: boolean; saved: string }) {
  const [state, setState] = useState<{ kind: "checking" } | { kind: "done"; c: DnsAnswerCheck } | { kind: "error"; msg: string }>({ kind: "checking" });
  const [nonce, setNonce] = useState(0);
  // Right after an apply the nameservers may still answer the old version:
  // a different or missing answer is asked again a few times.
  const tries = useRef(0);
  useEffect(() => {
    tries.current = 0;
  }, [domain.id, set.name, set.type, saved]);
  useEffect(() => {
    if (set.type === "SOA") return;
    const ctl = new AbortController();
    let again: ReturnType<typeof setTimeout> | undefined;
    setState({ kind: "checking" });
    const t = setTimeout(() => {
      dnsApi.answers(domain.id, set.name, set.type, ctl.signal).then(
        (c) => {
          if (ctl.signal.aborted) return;
          setState({ kind: "done", c });
          if (c.servers.some((s) => s.state === "different" || s.state === "missing") && tries.current < 4) {
            tries.current++;
            again = setTimeout(() => setNonce((n) => n + 1), 3000);
          }
        },
        (e: unknown) => !ctl.signal.aborted && setState({ kind: "error", msg: e instanceof Error ? e.message : String(e) }),
      );
    }, 250);
    return () => {
      clearTimeout(t);
      if (again) clearTimeout(again);
      ctl.abort();
    };
  }, [domain.id, set.name, set.type, saved, nonce]);
  if (set.type === "SOA") return null;
  const who = domain.backend === "eridian" ? "your nameservers" : "the provider's nameservers";
  return (
    <section className="ui-card dns-pad dns-answers" aria-label="Answers right now" aria-busy={state.kind === "checking"}>
      <div className="dns-answers-head">
        <h3>Answers right now</h3>
        <button type="button" className="ghost" onClick={() => setNonce((n) => n + 1)} disabled={state.kind === "checking"}>
          Check again
        </button>
      </div>
      <p className="muted small">
        What {who} answer when asked for {fullName(set.name, domain.name)} {set.type}.
        {staged ? " Your unsaved change is not live yet, so they still answer the saved value." : ""}
      </p>
      {state.kind === "checking" ? (
        <p className="dns-ans">
          <span>All nameservers</span>
          <StatusBadge tone="accent">Checking…</StatusBadge>
        </p>
      ) : state.kind === "error" ? (
        <Note tone="bad">The check could not run: {state.msg}</Note>
      ) : state.c.message ? (
        <Note tone="warn">{state.c.message}</Note>
      ) : (
        <ul className="dns-ans-list">
          {state.c.servers.map((s, i) => {
            const v = answerView(s.state, s.values, s.error);
            return (
              <li key={i} className="dns-ans">
                <span>
                  <b>{s.node_name || s.name}</b>
                  <span className="muted small mono"> {s.address ? s.address : s.name}</span>
                </span>
                <span className="dns-ans-state">
                  <StatusBadge tone={toTone(v.tone)}>{v.text}</StatusBadge>
                  {s.millis ? <span className="muted small"> {s.millis} ms</span> : null}
                </span>
              </li>
            );
          })}
        </ul>
      )}
      {state.kind === "done" ? <p className="muted small">Checked {new Date(state.c.checked_at).toLocaleTimeString()} from the controller.</p> : null}
    </section>
  );
}
