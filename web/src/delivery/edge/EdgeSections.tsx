// Edge settings in the service editor (contract v47 section 15): Delivery,
// Access, Path rules and Logs. Each section stays closed until it is used and
// says in one line what is on. Preview problems of the saved draft and
// refusals of the server show next to the field they are about.

import { useEffect, useId, useState, type ReactNode } from "react";
import type { ApiError } from "../../api/client";
import { fieldMatches } from "../../api/client";
import type { StoredCredential } from "../../cloud/credentialsApi";
import { Combobox } from "../../components/Combobox";
import { Field } from "../../setup";
import type { ValidationProblem } from "../api";
import { GeoAttribution } from "../GeoStatus";
import { MultiPick } from "../MultiPick";
import type { ServiceFormState } from "../serviceModel";
import { SITE_REASONS } from "../site/model";
import { edgeApi } from "./api";
import { countryOptions } from "./countries";
import { KeyDialog } from "./KeyDialog";
import {
  accessSummary,
  CACHE_MODES,
  COMMON_HEADERS,
  COMPRESSION_MODES,
  deliverySummary,
  fieldAt,
  HSTS_AGES,
  LINK_LIFETIMES,
  LOG_ADDRESS,
  LOG_RETENTION,
  LOG_SIZES,
  logsSummary,
  MATCH_KINDS,
  newHeaderRow,
  newRule,
  newTextRow,
  ORIGIN_SECURITY,
  RATE_WINDOWS,
  REDIRECT_STATUS,
  RULE_ACTIONS,
  rulesSummary,
  secondsText,
  bytesText,
  sectionOfField,
  UNKNOWN_COUNTRY,
  withCurrent,
  type EdgeFormState,
  type EdgeSection,
  type HeaderRow,
  type Option,
  type RuleRow,
  type TextRow,
} from "./model";
import "./edge.css";

/** The wording contract v47 requires next to the settings (sections 7.3, 7.2, 10.2 to 10.4). */
export const WORDING = {
  rateLimit: "Counted on each server separately. A client that reaches three servers can make three times as many requests. This limits load; it is not DDoS protection.",
  cors: "CORS tells browsers what scripts of other websites may read. It is not access control: anyone can still request the files directly.",
  hsts: "Browsers remember this for the whole time and refuse plain HTTP for the domain until it runs out. Start with 1 day. Turning the setting off here does not undo it: choose “Off: browsers forget it” and publish that.",
  hstsSubdomains: "Every subdomain must then work over HTTPS, also the ones this service does not serve.",
  country: "IP-to-country data has errors, and VPNs avoid it. It is not a legal or licensing guarantee.",
  // The size differs per database (about 130 MB for the full one): the saved draft's preview gives the real figure.
  countryCost: "Each server of this service downloads the country database from the controller, usually once a month; the preview of the saved draft says how much that is.",
  clientAddress: "Servers see the address that connects to them. If a load balancer or proxy stands in front of a server, all visitors share its address: do not use address rules, country rules or the rate limit then.",
} as const;

export interface EdgeProps {
  f: ServiceFormState;
  up: (patch: Partial<ServiceFormState>) => void;
  error: ApiError | null;
  /** The saved draft's preview problems; undefined: no preview (a new service). */
  problems?: readonly ValidationProblem[] | undefined;
}

type SetEdge = (patch: Partial<EdgeFormState>) => void;

function errAt(e: ApiError | null, ...fields: string[]): string | undefined {
  if (!e) return undefined;
  const got = e.field?.replace(/^spec\./, "");
  return fields.some((f) => fieldMatches(got, f)) ? e.message : undefined;
}
/** The error when it is at or anywhere below one of the paths. */
/** A preview error of the saved draft for exactly this field (e.g. a redirect loop): shown on the field, like a refusal. */
function probAt(problems: readonly ValidationProblem[] | undefined, field: string): string | undefined {
  return (problems ?? []).find((p) => p.severity === "error" && p.field?.replace(/^spec\./, "") === field)?.message;
}
function errBelow(e: ApiError | null, ...paths: string[]): string | undefined {
  return e && fieldAt(e.field, ...paths) ? e.message : undefined;
}

/** Preview problems of the saved draft for these JSON paths. */
export function ProblemNotes({ problems, at }: { problems: readonly ValidationProblem[] | undefined; at: string[] }) {
  const list = (problems ?? []).filter((p) => fieldAt(p.field, ...at));
  if (!list.length) return null;
  return (
    <ul className="eg-notes" aria-label="From the saved draft">
      {list.map((p, i) => (
        <li key={i} className={p.severity === "error" ? "eg-note-bad" : "eg-note-warn"}>
          <span className={`badge badge-${p.severity === "error" ? "bad" : "warn"}`}>{p.severity === "error" ? "Problem" : "Warning"}</span> {p.message}
        </li>
      ))}
    </ul>
  );
}

function Select<V extends string>({ p, value, options, onChange, disabled }: { p: object; value: V; options: readonly Option<V>[]; onChange: (v: V) => void; disabled?: boolean }) {
  return (
    <select {...p} value={value} disabled={disabled} onChange={(e) => onChange(e.target.value as V)}>
      {options.map((o) => (
        <option key={o.value} value={o.value}>
          {o.label}
        </option>
      ))}
    </select>
  );
}

function Section({
  title,
  summary,
  open,
  onToggle,
  marks,
  children,
}: {
  title: string;
  summary: string;
  open: boolean;
  onToggle: (open: boolean) => void;
  marks: { errors: number; warnings: number };
  children: ReactNode;
}) {
  return (
    <details className="eg-section" open={open} onToggle={(e) => onToggle(e.currentTarget.open)}>
      <summary>
        <span className="eg-title">{title}</span>
        <span className="eg-sum">{summary}</span>
        {marks.errors ? <span className="badge badge-bad">{marks.errors === 1 ? "1 problem" : `${marks.errors} problems`}</span> : null}
        {marks.warnings ? <span className="badge badge-warn">{marks.warnings === 1 ? "1 warning" : `${marks.warnings} warnings`}</span> : null}
      </summary>
      <div className="eg-body">{children}</div>
    </details>
  );
}

const SECTION_PATHS: Record<EdgeSection, string[]> = {
  delivery: ["compression", "headers", "cors"],
  access: ["signed_urls", "access", "rate_limit"],
  rules: ["rules"],
  logs: ["access_log"],
};

/** Delivery, Access, Path rules and Logs, each closed until used. */
export function EdgeSections({ f, up, error, problems }: EdgeProps) {
  const e = f.edge;
  const set: SetEdge = (patch) => up({ edge: { ...f.edge, ...patch } });
  const proxy = f.originKind === "proxy";
  const https = f.listeners.includes("https");
  const [open, setOpen] = useState<Record<EdgeSection, boolean>>({ delivery: false, access: false, rules: false, logs: false });
  // A refusal opens its section in the same render, so its field can take focus.
  const [seen, setSeen] = useState<ApiError | null>(null);
  if (error !== seen) {
    setSeen(error);
    const sec = sectionOfField(error?.field);
    if (sec && !open[sec]) setOpen({ ...open, [sec]: true });
  }
  const sec = (id: EdgeSection, title: string, summary: string, body: ReactNode) => {
    const mine = (problems ?? []).filter((p) => fieldAt(p.field, ...SECTION_PATHS[id]));
    const bad = mine.filter((p) => p.severity === "error").length + (sectionOfField(error?.field) === id ? 1 : 0);
    return (
      <Section title={title} summary={summary} open={open[id]} onToggle={(o) => setOpen((s) => (s[id] === o ? s : { ...s, [id]: o }))} marks={{ errors: bad, warnings: mine.length - mine.filter((p) => p.severity === "error").length }}>
        {body}
      </Section>
    );
  };
  return (
    <div className="eg-sections">
      {sec(
        "delivery",
        "Delivery",
        deliverySummary(e, proxy, https),
        <Delivery e={e} set={set} error={error} problems={problems} proxy={proxy} https={https} site={f.site.mode === "site"} />,
      )}
      {sec("access", "Access", accessSummary(e), <Access e={e} set={set} error={error} problems={problems} />)}
      {sec("rules", "Path rules", rulesSummary(e), <Rules e={e} set={set} error={error} problems={problems} prefix={f.prefix.trim() || "/"} proxy={proxy} cacheOn={f.cacheOn} />)}
      {sec("logs", "Logs", logsSummary(e), <Logs e={e} set={set} error={error} problems={problems} />)}
    </div>
  );
}

interface PartProps {
  e: EdgeFormState;
  set: SetEdge;
  error: ApiError | null;
  problems: readonly ValidationProblem[] | undefined;
}

// ---- rows ----

function TextRows({
  label,
  rows,
  onChange,
  placeholder,
  errorAt,
  max,
  add,
}: {
  label: string;
  rows: TextRow[];
  onChange: (rows: TextRow[]) => void;
  placeholder: string;
  errorAt: (i: number) => string | undefined;
  max: number;
  add: string;
}) {
  const id = useId();
  return (
    <div className="eg-rows" role="group" aria-label={label}>
      {rows.map((r, i) => {
        const err = errorAt(i);
        return (
          <div key={r.key} className="eg-row">
            <input
              value={r.value}
              spellCheck={false}
              placeholder={placeholder}
              aria-label={`${label} ${i + 1}`}
              {...(err ? { "aria-invalid": true, "aria-describedby": `${id}-${i}` } : {})}
              onChange={(ev) => onChange(rows.map((x) => (x.key === r.key ? { ...x, value: ev.target.value } : x)))}
            />
            <button type="button" className="small-btn" aria-label={`Remove ${r.value || `${label} ${i + 1}`}`} onClick={() => onChange(rows.filter((x) => x.key !== r.key))}>
              Remove
            </button>
            {err ? (
              <p id={`${id}-${i}`} className="field-error">
                {err}
              </p>
            ) : null}
          </div>
        );
      })}
      <div>
        <button type="button" className="small-btn" disabled={rows.length >= max} onClick={() => onChange([...rows, newTextRow()])}>
          {add}
        </button>
      </div>
    </div>
  );
}

/** Header rows: set a header to a value, or remove it. errorPath is the JSON path of the edits ("headers", "rules[2].headers"). */
function HeaderRows({ rows, onChange, error, errorPath, label }: { rows: HeaderRow[]; onChange: (rows: HeaderRow[]) => void; error: ApiError | null; errorPath: string; label: string }) {
  const id = useId();
  const patch = (key: number, p: Partial<HeaderRow>) => onChange(rows.map((r) => (r.key === key ? { ...r, ...p } : r)));
  // The wire keeps two lists: a row's index is its place among the rows of its own action.
  const indexOf = (r: HeaderRow) => rows.filter((x) => x.action === r.action && x.name.trim()).indexOf(r);
  return (
    <div className="eg-rows" role="group" aria-label={label}>
      <datalist id={`${id}-names`}>
        {COMMON_HEADERS.map((h) => (
          <option key={h} value={h} />
        ))}
      </datalist>
      {rows.map((r, i) => {
        const err = errBelow(error, `${errorPath}.${r.action}[${indexOf(r)}]`);
        const n = r.name || `header ${i + 1}`;
        return (
          <div key={r.key} className="eg-row eg-row-header">
            <select value={r.action} aria-label={`What to do with ${n}`} onChange={(ev) => patch(r.key, { action: ev.target.value as HeaderRow["action"] })}>
              <option value="set">Set</option>
              <option value="remove">Remove</option>
            </select>
            <input
              value={r.name}
              list={`${id}-names`}
              spellCheck={false}
              placeholder="Header name"
              aria-label={`Name of header ${i + 1}`}
              {...(err ? { "aria-invalid": true, "aria-describedby": `${id}-${i}` } : {})}
              onChange={(ev) => patch(r.key, { name: ev.target.value })}
            />
            {r.action === "set" ? (
              <input value={r.value} spellCheck={false} placeholder="Value" aria-label={`Value of ${n}`} onChange={(ev) => patch(r.key, { value: ev.target.value })} />
            ) : (
              <span className="muted small eg-row-fill">Not sent to visitors</span>
            )}
            <button type="button" className="small-btn" aria-label={`Remove the row for ${n}`} onClick={() => onChange(rows.filter((x) => x.key !== r.key))}>
              Remove
            </button>
            {err ? (
              <p id={`${id}-${i}`} className="field-error">
                {err}
              </p>
            ) : null}
          </div>
        );
      })}
      <div>
        <button type="button" className="small-btn" disabled={rows.length >= 64} onClick={() => onChange([...rows, newHeaderRow()])}>
          Add a header
        </button>
      </div>
    </div>
  );
}

// ---- Delivery ----

function Delivery({ e, set, error, problems, proxy, https, site }: PartProps & { proxy: boolean; https: boolean; site: boolean }) {
  const hstsAges = withCurrent(HSTS_AGES, e.hstsMaxAge, secondsText);
  return (
    <>
      <div className="form-grid">
        <Field label="Compression" hint="Sends text such as HTML, CSS, JavaScript and JSON smaller to browsers that accept it. Images and video are left alone." error={errBelow(error, "compression")}>
          {(p) => <Select p={p} value={e.compression} options={COMPRESSION_MODES} onChange={(v) => set({ compression: v })} />}
        </Field>
        <Field
          label="Security headers from the origin"
          // Site mode relays them whatever the setting says (contract v51 section 3.3): shown as passed on, the stored setting is kept.
          hint={
            site
              ? SITE_REASONS.originSecurity
              : proxy
                ? "Content-Security-Policy, X-Frame-Options, Referrer-Policy and similar headers your origin sends. Pages already cached get them when they are fetched again; purge the cache to apply a change now."
                : "Only for proxy origins: a share folder sends none."
          }
          error={errAt(error, "headers.origin_security")}
        >
          {(p) => (
            <Select p={p} value={site ? "pass" : proxy ? e.originSecurity : "drop"} options={ORIGIN_SECURITY} disabled={!proxy || site} onChange={(v) => set({ originSecurity: v })} />
          )}
        </Field>
      </div>
      <Notes problems={problems} at={["compression"]} />

      <fieldset className="field eg-group">
        <legend>HTTPS only (HSTS)</legend>
        <label className="check">
          <input type="checkbox" checked={e.hstsOn} disabled={!https} onChange={(ev) => set({ hstsOn: ev.target.checked })} />
          Tell browsers to use HTTPS only for this domain{https ? "" : " · needs the HTTPS listener"}
        </label>
        {e.hstsOn ? (
          <>
            <div className="form-grid">
              <Field label="Browsers remember it for" error={errBelow(error, "headers.hsts")}>
                {(p) => <Select p={p} value={e.hstsMaxAge} options={hstsAges} onChange={(v) => set({ hstsMaxAge: v })} />}
              </Field>
            </div>
            <label className="check">
              <input type="checkbox" checked={e.hstsSub} onChange={(ev) => set({ hstsSub: ev.target.checked })} />
              Also for every subdomain
            </label>
            <p className="eg-fixed">
              {WORDING.hsts}
              {e.hstsSub ? ` ${WORDING.hstsSubdomains}` : ""}
            </p>
          </>
        ) : null}
      </fieldset>

      <fieldset className="field eg-group">
        <legend>Response headers</legend>
        <p className="muted small">Set or remove headers on files and redirects. Content-Type, cookies, HSTS and CORS headers cannot be changed here.</p>
        <HeaderRows rows={e.headers} onChange={(headers) => set({ headers })} error={error} errorPath="headers" label="Response headers" />
        {errAt(error, "headers", "headers.set", "headers.remove") ? <p className="field-error">{errAt(error, "headers", "headers.set", "headers.remove")}</p> : null}
      </fieldset>
      <Notes problems={problems} at={["headers"]} />

      <fieldset className="field eg-group">
        <legend>Other websites (CORS)</legend>
        <div className="form-grid">
          <Field label="Scripts of other websites may read this service" error={errAt(error, "cors")}>
            {(p) => (
              <Select
                p={p}
                value={e.corsMode}
                options={[
                  { value: "off", label: "Off: as the origin answers" },
                  { value: "any", label: "Any website" },
                  { value: "list", label: "Listed websites" },
                ]}
                onChange={(v) => set({ corsMode: v, ...(v === "list" && !e.corsOrigins.length ? { corsOrigins: [newTextRow()] } : {}) })}
              />
            )}
          </Field>
        </div>
        {e.corsMode === "list" ? (
          <>
            <TextRows
              label="Website"
              rows={e.corsOrigins}
              onChange={(corsOrigins) => set({ corsOrigins })}
              placeholder="https://app.example.com"
              errorAt={(i) => errBelow(error, `cors.origins[${i}]`)}
              max={32}
              add="Add a website"
            />
            {errAt(error, "cors.origins") && !/\]$/.test(error?.field ?? "") ? <p className="field-error">{errAt(error, "cors.origins")}</p> : null}
            <p className="muted small">
              Lowercase, with scheme, without a path. Through a zone address a list works only for pages on the zone's own host. Pages of any other website are blocked there:
              use “Any website”, or point the domain at the servers.
            </p>
          </>
        ) : null}
        {e.corsMode !== "off" ? (
          <>
            <details className="dl-more-options">
              <summary>Headers scripts may send and read</summary>
              <div className="form-grid">
                <Field label="Request headers scripts may send" hint="Comma-separated, e.g. Range." error={errAt(error, "cors.allow_headers")}>
                  {(p) => <input {...p} value={e.corsAllow} spellCheck={false} onChange={(ev) => set({ corsAllow: ev.target.value })} />}
                </Field>
                <Field label="Response headers scripts may read" hint="Comma-separated, e.g. Content-Range." error={errAt(error, "cors.expose_headers")}>
                  {(p) => <input {...p} value={e.corsExpose} spellCheck={false} onChange={(ev) => set({ corsExpose: ev.target.value })} />}
                </Field>
              </div>
            </details>
            <p className="eg-fixed">{WORDING.cors}</p>
          </>
        ) : null}
      </fieldset>
      <Notes problems={problems} at={["cors"]} />
    </>
  );
}

// ---- Access ----

function Access({ e, set, error, problems }: PartProps) {
  const [keys, setKeys] = useState<StoredCredential[] | null>(null);
  const [keysFailed, setKeysFailed] = useState(false);
  const [creating, setCreating] = useState(false);
  const want = e.signedOn;
  useEffect(() => {
    if (!want) return;
    let live = true;
    edgeApi.signingKeys().then(
      (k) => live && (setKeys(k), setKeysFailed(false)),
      () => live && (setKeys([]), setKeysFailed(true)),
    );
    return () => {
      live = false;
    };
  }, [want]);
  const keyOptions = (other: string, none: string) => {
    const opts = [{ value: "", label: none }, ...(keys ?? []).filter((k) => k.id !== other).map((k) => ({ value: k.id, label: k.name, hint: k.id }))];
    // A stored key ID that is not listed (no permission to see it) stays selected.
    for (const id of e.keyIds) if (id && id !== other && !opts.some((o) => o.value === id)) opts.push({ value: id, label: id, hint: "not in your list of keys" });
    return opts;
  };
  const lifetimes = withCurrent(LINK_LIFETIMES, e.signedLifetime, secondsText);
  const countries = countryOptions();
  return (
    <>
      <fieldset className="field eg-group">
        <legend>Signed links</legend>
        <label className="check">
          <input type="checkbox" checked={e.signedOn} onChange={(ev) => set({ signedOn: ev.target.checked })} />
          Serve only links signed with a key
        </label>
        <p className="muted small">
          Every request needs a signature that runs out. Your application makes the links with the key, or you make one with “Create link” on the service page. This covers the whole
          service: to protect one folder, publish it as its own service with a longer path.
        </p>
        {e.signedOn ? (
          <>
            <div className="form-grid">
              <Field label="Signing key" hint="Makes and checks the links." error={errAt(error, "signed_urls", "signed_urls.key_ids") ?? errBelow(error, "signed_urls.key_ids[0]")}>
                {(p) => (
                  <Combobox
                    id={p.id}
                    value={e.keyIds[0]}
                    options={keyOptions(e.keyIds[1], "No key chosen")}
                    onChange={(v) => set({ keyIds: [v, e.keyIds[1]] })}
                    placeholder="Search keys…"
                    {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
                    {...(p["aria-invalid"] ? { invalid: true } : {})}
                  />
                )}
              </Field>
              <Field label="Second key" hint="Only while you change keys: links signed with either key work." error={errBelow(error, "signed_urls.key_ids[1]")}>
                {(p) => (
                  <Combobox
                    id={p.id}
                    value={e.keyIds[1]}
                    options={keyOptions(e.keyIds[0], "None")}
                    onChange={(v) => set({ keyIds: [e.keyIds[0], v] })}
                    placeholder="Search keys…"
                    {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
                    {...(p["aria-invalid"] ? { invalid: true } : {})}
                  />
                )}
              </Field>
              <Field label="Longest life of a link" hint="Links that would live longer are refused, whatever signed them." error={errAt(error, "signed_urls.max_lifetime_seconds")}>
                {(p) => <Select p={p} value={e.signedLifetime} options={lifetimes} onChange={(v) => set({ signedLifetime: v })} />}
              </Field>
            </div>
            <div className="actions">
              <button type="button" onClick={() => setCreating(true)}>
                Create a key
              </button>
              {keysFailed ? <span className="muted small">The list of keys could not be loaded.</span> : keys && keys.length === 0 ? <span className="muted small">No signing key is stored yet.</span> : null}
            </div>
            <p className="muted small">
              Keys are kept in server memory only. A server that restarts while the controller cannot be reached does not serve this service until the controller is back.
            </p>
          </>
        ) : null}
        <Notes problems={problems} at={["signed_urls"]} />
      </fieldset>

      <fieldset className="field eg-group">
        <legend>Addresses</legend>
        <div className="eg-two">
          <div>
            <p className="eg-label">Blocked addresses</p>
            <TextRows label="Blocked address" rows={e.denyIps} onChange={(denyIps) => set({ denyIps })} placeholder="203.0.113.0/24" errorAt={(i) => errBelow(error, `access.deny_ips[${i}]`)} max={256} add="Block an address" />
          </div>
          <div>
            <p className="eg-label">Allowed addresses</p>
            <TextRows label="Allowed address" rows={e.allowIps} onChange={(allowIps) => set({ allowIps })} placeholder="198.51.100.7" errorAt={(i) => errBelow(error, `access.allow_ips[${i}]`)} max={256} add="Allow an address" />
          </div>
        </div>
        {errAt(error, "access") ? <p className="field-error">{errAt(error, "access")}</p> : null}
        <p className="muted small">
          One address or a range such as 203.0.113.0/24; the server checks each. A blocked address is always refused. With allowed addresses and no country rule, only they are let in;
          with a country rule they are exceptions to it.
        </p>
        <Notes problems={problems} at={["access.deny_ips", "access.allow_ips"]} />
      </fieldset>

      <fieldset className="field eg-group">
        <legend>Country rules</legend>
        <div className="form-grid">
          <Field label="Visitors by country" error={errAt(error, "access.allow_countries", "access.deny_countries")}>
            {(p) => (
              <Select
                p={p}
                value={e.countryMode}
                options={[
                  { value: "off", label: "Off: every country" },
                  { value: "allow", label: "Only these countries" },
                  { value: "deny", label: "All except these countries" },
                ]}
                onChange={(v) => set({ countryMode: v })}
              />
            )}
          </Field>
          {e.countryMode !== "off" ? (
            <>
              <Field label="Countries" hint="Search by name or two-letter code.">
                {(p) => <MultiPick id={p.id} label="countries" values={e.countries} options={countries} onChange={(v) => set({ countries: v })} placeholder="Search countries…" max={256} />}
              </Field>
              <Field
                label="Visitors whose country is not known"
                hint={`Default: ${e.countryMode === "allow" ? "refused" : "let in"}.`}
                error={errAt(error, "access.unknown_country")}
              >
                {(p) => <Select p={p} value={e.unknownCountry} options={UNKNOWN_COUNTRY} onChange={(v) => set({ unknownCountry: v })} />}
              </Field>
            </>
          ) : null}
        </div>
        {e.countryMode !== "off" ? (
          <>
            <p className="eg-fixed">
              {WORDING.country} {WORDING.countryCost}
            </p>
            <p className="muted small">
              Country data: <GeoAttribution /> · CC BY 4.0
            </p>
          </>
        ) : null}
        <Notes problems={problems} at={["access.allow_countries", "access.deny_countries", "access.unknown_country"]} />
      </fieldset>

      <fieldset className="field eg-group">
        <legend>Rate limit</legend>
        <label className="check">
          <input type="checkbox" checked={e.rateOn} onChange={(ev) => set({ rateOn: ev.target.checked, ...(ev.target.checked && !e.rateRequests ? { rateRequests: "600" } : {}) })} />
          Limit how many requests one visitor may make
        </label>
        {e.rateOn ? (
          <>
            <div className="form-grid">
              <Field label="Requests" hint="1 to 1000000, per visitor address." error={errAt(error, "rate_limit", "rate_limit.requests")}>
                {(p) => <input {...p} inputMode="numeric" value={e.rateRequests} onChange={(ev) => set({ rateRequests: ev.target.value })} />}
              </Field>
              <Field label="Per" error={errAt(error, "rate_limit.window_seconds")}>
                {(p) => <Select p={p} value={e.rateWindow} options={withCurrent(RATE_WINDOWS, e.rateWindow, (v) => `${v} seconds`)} onChange={(v) => set({ rateWindow: v })} />}
              </Field>
            </div>
            <p className="eg-fixed">{WORDING.rateLimit}</p>
          </>
        ) : null}
        <Notes problems={problems} at={["rate_limit"]} />
      </fieldset>

      {e.denyIps.length || e.allowIps.length || e.countryMode !== "off" || e.rateOn ? <p className="eg-fixed">{WORDING.clientAddress}</p> : null}
      <KeyDialog
        open={creating}
        onClose={() => setCreating(false)}
        onCreated={(k) => {
          setKeys((l) => [...(l ?? []), k]);
          // The new key takes the first free place.
          set({ keyIds: e.keyIds[0] ? [e.keyIds[0], k.id] : [k.id, e.keyIds[1]] });
        }}
      />
    </>
  );
}

// ---- Path rules ----

function Rules({ e, set, error, problems, prefix, proxy, cacheOn }: PartProps & { prefix: string; proxy: boolean; cacheOn: boolean }) {
  const patch = (key: number, p: Partial<RuleRow>) => set({ rules: e.rules.map((r) => (r.key === key ? { ...r, ...p } : r)) });
  const move = (i: number, d: number) => {
    const a = [...e.rules];
    const [r] = a.splice(i, 1);
    a.splice(i + d, 0, r!);
    set({ rules: a });
  };
  return (
    <>
      <p className="muted small">
        Tried from top to bottom; the first rule that matches a path is used and no other. Rules redirect, or change caching and headers. They are not a protection: use Access for
        that.
      </p>
      {errAt(error, "rules") && !/\]/.test(error?.field ?? "") ? <p className="field-error">{errAt(error, "rules")}</p> : null}
      <ol className="service-list">
        {e.rules.map((r, i) => {
          const pre = `rules[${i}]`;
          const n = r.name || `rule ${i + 1}`;
          const hasCache = r.action === "cache" || r.action === "cache_headers";
          const hasHeaders = r.action === "headers" || r.action === "cache_headers";
          return (
            <li key={r.key} className="service-row">
              <div className="service-main">
                <strong>
                  {i + 1}. {n}
                </strong>
                <div className="actions">
                  <button type="button" disabled={i === 0} onClick={() => move(i, -1)} aria-label={`Move ${n} up`}>
                    Up
                  </button>
                  <button type="button" disabled={i === e.rules.length - 1} onClick={() => move(i, 1)} aria-label={`Move ${n} down`}>
                    Down
                  </button>
                  <button type="button" className="danger" onClick={() => set({ rules: e.rules.filter((x) => x.key !== r.key) })} aria-label={`Remove ${n}`}>
                    Remove
                  </button>
                </div>
              </div>
              <div className="form-grid">
                <Field label="Name" hint="Shown in logs and checks." error={errAt(error, pre, `${pre}.name`)}>
                  {(p) => <input {...p} value={r.name} maxLength={64} spellCheck={false} onChange={(ev) => patch(r.key, { name: ev.target.value })} />}
                </Field>
                <Field label="When the path" error={errAt(error, `${pre}.match`, `${pre}.match.kind`)}>
                  {(p) => <Select p={p} value={r.matchKind} options={MATCH_KINDS} onChange={(v) => patch(r.key, { matchKind: v })} />}
                </Field>
                <Field
                  label="Path"
                  hint={r.matchKind === "suffix" ? "An ending such as .js. Upper and lower case count." : `Starts with the service's path ${prefix}. Upper and lower case count.`}
                  error={errAt(error, `${pre}.match.path`)}
                >
                  {(p) => <input {...p} value={r.path} spellCheck={false} onChange={(ev) => patch(r.key, { path: ev.target.value })} />}
                </Field>
                <Field label="Then" error={errAt(error, `${pre}.redirect`, `${pre}.cache`, `${pre}.headers`)}>
                  {(p) => <Select p={p} value={r.action} options={RULE_ACTIONS} onChange={(v) => patch(r.key, { action: v })} />}
                </Field>
                {r.action === "redirect" ? (
                  <>
                    <Field label="Send visitors to" hint="A path such as /docs/v2/, or a full https:// address." error={errAt(error, `${pre}.redirect.to`) ?? probAt(problems, `${pre}.redirect.to`)}>
                      {(p) => <input {...p} value={r.to} spellCheck={false} onChange={(ev) => patch(r.key, { to: ev.target.value })} />}
                    </Field>
                    <Field label="Kind of redirect" hint="Browsers keep a redirect for 5 minutes, so a wrong one can be corrected." error={errAt(error, `${pre}.redirect.status`)}>
                      {(p) => <Select p={p} value={r.status} options={withCurrent(REDIRECT_STATUS, r.status, (v) => v)} onChange={(v) => patch(r.key, { status: v })} />}
                    </Field>
                    <fieldset className="field">
                      <legend>Keep</legend>
                      <label className="check">
                        <input type="checkbox" checked={r.keepRest && r.matchKind === "prefix"} disabled={r.matchKind !== "prefix"} onChange={(ev) => patch(r.key, { keepRest: ev.target.checked })} />
                        The rest of the path{r.matchKind === "prefix" ? "" : " · only with “starts with”"}
                      </label>
                      <label className="check">
                        <input type="checkbox" checked={r.keepQuery} onChange={(ev) => patch(r.key, { keepQuery: ev.target.checked })} />
                        The query string
                      </label>
                    </fieldset>
                  </>
                ) : null}
                {hasCache ? (
                  <>
                    <Field label="Caching" hint={proxy && cacheOn ? "The origin's no-store and private still win." : "Needs a proxy origin with the edge cache on."} error={errAt(error, `${pre}.cache.mode`)}>
                      {(p) => <Select p={p} value={r.cacheMode} options={CACHE_MODES} onChange={(v) => patch(r.key, { cacheMode: v })} />}
                    </Field>
                    {r.cacheMode === "ttl" ? (
                      <Field label="Keep for (s)" hint="Seconds. Applies to objects stored from now on; purge to apply it to cached ones." error={errAt(error, `${pre}.cache.ttl_seconds`)}>
                        {(p) => <input {...p} inputMode="numeric" value={r.ttl} onChange={(ev) => patch(r.key, { ttl: ev.target.value })} />}
                      </Field>
                    ) : null}
                  </>
                ) : null}
              </div>
              {hasHeaders ? <HeaderRows rows={r.headers} onChange={(headers) => patch(r.key, { headers })} error={error} errorPath={`${pre}.headers`} label={`Headers of ${n}`} /> : null}
              <Notes problems={(problems ?? []).filter((x) => !(x.severity === "error" && x.field?.replace(/^spec\./, "") === `${pre}.redirect.to`))} at={[pre]} />
            </li>
          );
        })}
      </ol>
      <div>
        <button type="button" disabled={e.rules.length >= 50} onClick={() => set({ rules: [...e.rules, newRule(prefix, e.rules.length + 1)] })}>
          Add a rule
        </button>
      </div>
      <Notes problems={(problems ?? []).filter((p) => p.field?.replace(/^spec\./, "") === "rules")} at={["rules"]} />
    </>
  );
}

// ---- Logs ----

function Logs({ e, set, error, problems }: PartProps) {
  return (
    <>
      {/* In a .field like every other checkbox of the editor, so it has the same size. */}
      <div className="field">
      <label className="check">
        <input type="checkbox" checked={e.logOn} onChange={(ev) => set({ logOn: ev.target.checked })} />
        Write an access log on each server
      </label>
      </div>
      <p className="muted small">
        One line per request: time, path, status, size and cache result. Never the query string, cookies, signatures or the full referring address. Logs stay on the servers and hold
        personal data; reading them needs the permission to read access logs.
      </p>
      {errAt(error, "access_log", "access_log.enabled") ? <p className="field-error">{errAt(error, "access_log", "access_log.enabled")}</p> : null}
      {e.logOn ? (
        <>
          <div className="form-grid">
            <Field label="Visitor addresses" error={errAt(error, "access_log.client_ip")}>
              {(p) => <Select p={p} value={e.logClientIp} options={LOG_ADDRESS} onChange={(v) => set({ logClientIp: v })} />}
            </Field>
            <Field label="Keep for" error={errAt(error, "access_log.retention_days")}>
              {(p) => <Select p={p} value={e.logRetention} options={withCurrent(LOG_RETENTION, e.logRetention, (v) => `${v} days`)} onChange={(v) => set({ logRetention: v })} />}
            </Field>
            <Field label="Largest size per server" hint="The oldest files go first." error={errAt(error, "access_log.max_total_bytes")}>
              {(p) => <Select p={p} value={e.logMaxBytes} options={withCurrent(LOG_SIZES, e.logMaxBytes, bytesText)} onChange={(v) => set({ logMaxBytes: v })} />}
            </Field>
          </div>
          <p className="muted small">A line is about 350 bytes: at 100 requests a second that is about 3 GB a day, so 256 MiB holds hours, not days. Logging never slows a request; when a server cannot keep up it drops lines and counts them.</p>
        </>
      ) : null}
      <Notes problems={problems} at={["access_log"]} />
    </>
  );
}

/** "Not found" answers and redirects kept in memory: two fields of the Edge cache section. */
export function NegativeCacheFields({ f, up, error, problems }: EdgeProps) {
  const e = f.edge;
  const set: SetEdge = (patch) => up({ edge: { ...f.edge, ...patch } });
  return (
    <>
      <Field
        label="Keep “not found” answers (s)"
        hint="The origin's 404 and 410, in memory. Empty: not kept. At most 3600."
        error={errAt(error, "cache.negative", "cache.negative.not_found_ttl_seconds")}
      >
        {(p) => <input {...p} inputMode="numeric" value={e.notFoundTtl} placeholder="0" onChange={(ev) => set({ notFoundTtl: ev.target.value })} />}
      </Field>
      <Field label="Keep permanent redirects (s)" hint="The origin's 301 and 308, in memory. Empty: not kept. At most 86400." error={errAt(error, "cache.negative.redirect_ttl_seconds")}>
        {(p) => <input {...p} inputMode="numeric" value={e.redirectTtl} placeholder="0" onChange={(ev) => set({ redirectTtl: ev.target.value })} />}
      </Field>
      {(problems ?? []).some((p) => fieldAt(p.field, "cache.negative")) ? (
        <div className="eg-wide">
          <Notes problems={problems} at={["cache.negative"]} />
        </div>
      ) : null}
    </>
  );
}
const Notes = ProblemNotes;