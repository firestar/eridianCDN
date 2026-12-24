// Cloud settings (card CS6): the controller-wide high-cost threshold and
// catalog/price cache TTLs, and per-account allow-lists. Stored on the
// controller (GET/PUT /api/v1/cloud-settings, PUT
// /api/v1/cloud-accounts/{id}/settings), also managed through MCP
// (eridian_cloud_settings, eridian_cloud_account_settings); no file-only
// configuration.

import { useEffect, useMemo, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { Combobox, type ComboOption } from "../components/Combobox";
import { ErrorState, Loading } from "../components/States";
import { VirtualCombobox } from "../components/VirtualCombobox";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { ReviewDialog } from "../ui";
import { cloud, type CloudAccount, type CloudRegionInfo, type CloudSettings, type CloudSize } from "./api";
import { useCatalogList } from "./CatalogPickers";
import {
  addEntries,
  badPatterns,
  firstAvailable,
  parsePatterns,
  regionOptions,
  settingsForm,
  settingsFromForm,
  settingsProblems,
  sizeAllowOptions,
  CURRENCIES,
  ratesText,
  type CloudSettingsForm,
} from "./catalogModel";
import { legacyListsNote, money } from "./model";

const ttlText = (s: number) => (s % 3600 === 0 ? `${s / 3600} h` : s % 60 === 0 ? `${s / 60} min` : `${s} s`);

/** Controller-wide cloud settings card. */
export function CloudSettingsCard({ edit }: { edit: boolean }) {
  const [cur, setCur] = useState<CloudSettings | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [form, setForm] = useState<CloudSettingsForm | null>(null);
  const [review, setReview] = useState(false);
  const [busy, setBusy] = useState(false);
  const [saveError, setSaveError] = useState<ApiError | null>(null);
  const [saved, setSaved] = useState(false);
  const load = () =>
    cloud.settings().then(
      (s) => {
        setCur(s);
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  useEffect(() => {
    void load();
  }, []);
  const problems = form ? settingsProblems(form) : {};
  const next = cur && form && Object.keys(problems).length === 0 ? settingsFromForm(cur, form) : null;
  const save = async () => {
    if (!next) return;
    setBusy(true);
    setSaveError(null);
    try {
      setCur(await cloud.saveSettings(next));
      setReview(false);
      setForm(null);
      setSaved(true);
    } catch (e) {
      setSaveError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const fe = (k: keyof CloudSettingsForm) =>
    problems[k] ?? fieldError(saveError, { thresholdUSD: "high_cost_threshold_usd_micros", catalogMinutes: "catalog_ttl_seconds", priceHours: "price_ttl_seconds", rates: "currency_rates" }[k]);
  const rateError = problems.rates ?? (saveError?.field?.startsWith("currency_rates") ? saveError.message : undefined);
  const ratesChanged = !!(cur && next && ratesText(cur.currency_rates) !== ratesText(next.currency_rates ?? cur.currency_rates));
  const rows = form?.rates ?? [];
  return (
    <section className="ui-card cloud-settings" aria-labelledby="cloud-settings-h">
      <h3 id="cloud-settings-h">Cloud settings</h3>
      <p className="muted small">
        Apply to every cloud account on this controller. Also available to MCP clients (<code>eridian_cloud_settings</code>).
      </p>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!cur && !error ? <Loading label="Loading cloud settings" /> : null}
      {cur && !form ? (
        <>
          <dl className="kv compact">
            <div>
              <dt>High-cost confirmation above</dt>
              <dd>
                {money(cur.high_cost_threshold_usd_micros)} per month
                {cur.high_cost_threshold_usd_micros === 0 ? " (every provision)" : ""}
              </dd>
            </div>
            <div>
              <dt>Catalog cache</dt>
              <dd>{ttlText(cur.catalog_ttl_seconds)}</dd>
            </div>
            <div>
              <dt>Price cache</dt>
              <dd>{ttlText(cur.price_ttl_seconds)}</dd>
            </div>
            <div>
              <dt>USD rates</dt>
              <dd>{ratesText(cur.currency_rates)}</dd>
            </div>
            <div>
              <dt>Saved</dt>
              <dd>{cur.revision ? `revision ${cur.revision}` : "built-in defaults"}</dd>
            </div>
          </dl>
          {saved ? (
            <p className="notice" role="status">
              Cloud settings saved.
            </p>
          ) : null}
          {edit ? (
            <div className="actions">
              <button
                type="button"
                onClick={() => {
                  setSaved(false);
                  setForm(settingsForm(cur));
                }}
              >
                Edit cloud settings
              </button>
            </div>
          ) : null}
        </>
      ) : null}
      {cur && form ? (
        <form
          className="stack"
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            if (next) setReview(true);
          }}
        >
          <div className="sv-grid">
            <Field label="High-cost threshold (USD per month)" error={fe("thresholdUSD")} hint="Provisions estimated above it need an extra explicit confirmation. 0 = always.">
              {(p) => (
                <input {...p} type="number" inputMode="decimal" min={0} step="any" value={form.thresholdUSD} onChange={(e) => setForm({ ...form, thresholdUSD: e.target.value })} />
              )}
            </Field>
            <Field label="Catalog cache (minutes)" error={fe("catalogMinutes")} hint="Regions, sizes, images and networks per region. 1–1440.">
              {(p) => (
                <input {...p} type="number" inputMode="numeric" min={1} max={1440} value={form.catalogMinutes} onChange={(e) => setForm({ ...form, catalogMinutes: e.target.value })} />
              )}
            </Field>
            <Field label="Price cache (hours)" error={fe("priceHours")} hint="List prices per region; stale prices stay shown while they reload. 0.17–168.">
              {(p) => (
                <input {...p} type="number" inputMode="decimal" min={0.17} max={168} step="any" value={form.priceHours} onChange={(e) => setForm({ ...form, priceHours: e.target.value })} />
              )}
            </Field>
          </div>
          <fieldset className="cloud-rates stack" aria-describedby="cloud-rates-hint">
            <legend>USD rates of billing currencies</legend>
            <p id="cloud-rates-hint" className="muted small">
              Providers that bill in another currency (Hetzner Cloud and OVHcloud in EUR) show their own prices; estimates, limits and the high-cost check use USD at
              these rates. Without a rate such a provider cannot provision. No outside rate service is used.
            </p>
            {rows.length === 0 ? <p className="muted small">No rates set.</p> : null}
            {rows.map((r, i) => (
              <div className="rate-row" key={i} style={{ display: "flex", flexWrap: "wrap", gap: "0.5rem", alignItems: "center" }}>
                <label>
                  <select
                    aria-label={`Currency of rate ${i + 1}`}
                    value={r.currency}
                    onChange={(e) => setForm({ ...form, rates: rows.map((x, j) => (j === i ? { ...x, currency: e.target.value } : x)) })}
                  >
                    {[...new Set([...CURRENCIES, r.currency])].map((c) => (
                      <option key={c} value={c}>
                        {c}
                      </option>
                    ))}
                  </select>
                </label>
                <label>
                  <input
                    aria-label={`USD per 1 ${r.currency}`}
                    type="text"
                    inputMode="decimal"
                    placeholder="1.08"
                    value={r.rate}
                    aria-invalid={rateError ? true : undefined}
                    onChange={(e) => setForm({ ...form, rates: rows.map((x, j) => (j === i ? { ...x, rate: e.target.value } : x)) })}
                  />
                </label>
                <span className="muted small">USD per 1 {r.currency}</span>
                <button type="button" aria-label={`Remove the ${r.currency} rate`} onClick={() => setForm({ ...form, rates: rows.filter((_, j) => j !== i) })}>
                  Remove
                </button>
              </div>
            ))}
            {rateError ? (
              <p className="field-error" role="alert">
                {rateError}
              </p>
            ) : null}
            <button
              type="button"
              onClick={() => {
                const free = CURRENCIES.find((c) => !rows.some((r) => r.currency === c)) ?? "EUR";
                setForm({ ...form, rates: [...rows, { currency: free, rate: "" }] });
              }}
            >
              Add a rate
            </button>
          </fieldset>
          <div className="actions">
            <button type="submit" className="primary" disabled={!next}>
              Review changes
            </button>
            <button type="button" onClick={() => setForm(null)}>
              Cancel
            </button>
          </div>
          {!review ? <InlineError error={saveError} /> : null}
        </form>
      ) : null}
      {review && cur && next ? (
        <ReviewDialog
          open
          title="Save cloud settings"
          confirmLabel="Save settings"
          busy={busy}
          error={saveError?.message}
          onConfirm={() => void save()}
          onClose={() => setReview(false)}
          changes={[
            { label: "High-cost threshold", before: `${money(cur.high_cost_threshold_usd_micros)}/month`, after: `${money(next.high_cost_threshold_usd_micros)}/month` },
            { label: "Catalog cache", before: ttlText(cur.catalog_ttl_seconds), after: ttlText(next.catalog_ttl_seconds) },
            { label: "Price cache", before: ttlText(cur.price_ttl_seconds), after: ttlText(next.price_ttl_seconds) },
            { label: "USD rates", before: ratesText(cur.currency_rates), after: ratesText(next.currency_rates) },
          ]}
          impact={
            ratesChanged
              ? "Changed rates apply to estimates at once; estimates already reviewed in those currencies must be reviewed again."
              : next.high_cost_threshold_usd_micros > cur.high_cost_threshold_usd_micros
                ? "Raising the threshold lets larger provisions through with a single cost confirmation."
                : "Applies to the next catalog request and estimate."
          }
        />
      ) : null}
    </section>
  );
}

/** Editable list of allow-list entries with remove buttons. */
function EntryList({ label, entries, onRemove }: { label: string; entries: string[]; onRemove: (e: string) => void }) {
  if (entries.length === 0) return <p className="muted small">No limit: every {label} is allowed.</p>;
  return (
    <ul className="chips" aria-label={`Allowed ${label}s`}>
      {entries.map((e) => (
        <li key={e} className="chip">
          <code>{e}</code>{" "}
          <button type="button" className="link" aria-label={`Remove ${e}`} onClick={() => onRemove(e)}>
            ×
          </button>
        </li>
      ))}
    </ul>
  );
}

/** Per-account allow-lists (Cloud account → Settings). */
export function AccountSettingsPanel({ a, onCancel, onSaved }: { a: CloudAccount; onCancel: () => void; onSaved: (a: CloudAccount) => void }) {
  const [regions, setRegions] = useState<string[]>(a.settings?.allowed_regions ?? []);
  const [sizes, setSizes] = useState<string[]>(a.settings?.allowed_sizes ?? []);
  const [known, setKnown] = useState<CloudRegionInfo[] | null>(null);
  const [regionPick, setRegionPick] = useState("");
  const [regionText, setRegionText] = useState("");
  const [sizeText, setSizeText] = useState("");
  // Size picker: one region's catalog, searched on the controller, loaded when opened.
  const [sizeRegion, setSizeRegion] = useState("");
  const [sizeQ, setSizeQ] = useState("");
  const [sizesOpened, setSizesOpened] = useState(false);
  const sizeQuery = useMemo(() => ({ list: "sizes" as const, ...(sizeQ.trim() ? { q: sizeQ.trim() } : {}) }), [sizeQ]);
  const sizeList = useCatalogList<CloudSize>(a.id, sizeRegion, sizeQuery, sizesOpened && !!sizeRegion);
  const sizeOpts = useMemo(() => sizeAllowOptions(sizeList.items, sizes), [sizeList.items, sizes]);
  const sizeRegionOpts: ComboOption[] = useMemo(() => regionOptions(known ?? []), [known]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [typed, setTyped] = useState("");
  useEffect(() => {
    const ctl = new AbortController();
    cloud.regions(a.id, ctl.signal).then(
      (r) => {
        if (ctl.signal.aborted) return;
        setKnown(r.regions);
        setSizeRegion((cur) => cur || firstAvailable(r.regions));
      },
      () => !ctl.signal.aborted && setKnown([]),
    );
    return () => ctl.abort();
  }, [a.id]);
  const regionOpts: ComboOption[] = useMemo(
    () => regionOptions((known ?? []).map((r) => ({ ...r, available: true }))).filter((o) => !regions.includes(o.value)),
    [known, regions],
  );
  const add = (list: string[], setList: (l: string[]) => void, text: string, clear: () => void) => {
    const items = parsePatterns(text);
    const bad = badPatterns(items);
    if (bad.length) {
      setTyped(`Not a valid name or pattern: ${bad.join(", ")} (letters, digits, '.', '_', ':', '-', '*')`);
      return;
    }
    setTyped("");
    setList(addEntries(list, items));
    clear();
  };
  const save = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      onSaved(await cloud.saveAccountSettings(a, { allowed_regions: regions, allowed_sizes: sizes }));
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <form className="ui-card stack cloud-account-settings" aria-labelledby={`acct-set-${a.id}`} onSubmit={(e) => void save(e)}>
      <h4 id={`acct-set-${a.id}`}>Settings · {a.name}</h4>
      <p className="muted small">
        Optional allow-lists. Regions outside them show as unavailable; sizes outside them are not offered or provisioned. Patterns use <code>*</code>{" "}
        (e.g. <code>eu-*</code>, <code>t3.*</code>, <code>Standard_D*_v5</code>). Also available to MCP clients (<code>eridian_cloud_account_settings</code>).
      </p>
      <LegacyAllowListsNote a={a} />
      <fieldset className="sv-set">
        <legend>Allowed regions</legend>
        <EntryList label="region" entries={regions} onRemove={(x) => setRegions(regions.filter((r) => r !== x))} />
        <div className="sv-grid">
          <Field label="Add a region" hint={known ? `${known.length} regions this account sees` : "Loading regions…"}>
            {(p) => (
              <Combobox
                id={p.id}
                value={regionPick}
                options={regionOpts}
                onChange={(v) => {
                  setRegionPick("");
                  if (v && !regions.includes(v)) setRegions([...regions, v]);
                }}
                placeholder="Search regions"
                disabled={!known}
              />
            )}
          </Field>
          <Field label="Or add a pattern" hint="e.g. eu-* or us-east-*">
            {(p) => (
              <div className="form-row">
                <input {...p} value={regionText} autoComplete="off" spellCheck={false} onChange={(e) => setRegionText(e.target.value)} />
                <button type="button" disabled={!regionText.trim()} onClick={() => add(regions, setRegions, regionText, () => setRegionText(""))}>
                  Add
                </button>
              </div>
            )}
          </Field>
        </div>
      </fieldset>
      <fieldset className="sv-set">
        <legend>Allowed sizes</legend>
        <EntryList label="size" entries={sizes} onRemove={(x) => setSizes(sizes.filter((r) => r !== x))} />
        <div className="sv-grid">
          <Field label="Catalog region" hint="Sizes differ per region; pick where to browse.">
            {(p) => (
              <Combobox
                id={p.id}
                value={sizeRegion}
                options={sizeRegionOpts}
                onChange={(v) => setSizeRegion(v)}
                placeholder="Search regions"
                disabled={!known || !sizeRegionOpts.length}
                describedBy={p["aria-describedby"]}
              />
            )}
          </Field>
          <Field
            label="Add a size from the catalog"
            hint={
              a.settings?.allowed_sizes?.length
                ? "The catalog only lists sizes the saved list allows; add other types or patterns below."
                : "Every instance type of the region, sorted by monthly price."
            }
          >
            {(p) => (
              <VirtualCombobox
                id={p.id}
                value=""
                options={sizeOpts}
                total={sizeList.total}
                hasMore={sizeList.hasMore}
                loading={sizeList.loading}
                onQuery={setSizeQ}
                onLoadMore={sizeList.loadMore}
                onOpen={() => setSizesOpened(true)}
                onChange={(v) => {
                  setTyped("");
                  setSizes((cur) => addEntries(cur, [v]));
                }}
                placeholder={sizeRegion ? "Search sizes (type, family, GPU)" : "No region to browse"}
                label="Catalog sizes, sorted by monthly price"
                disabled={!sizeRegion}
                describedBy={p["aria-describedby"]}
              />
            )}
          </Field>
        </div>
        {sizeList.error ? (
          <p className="field-error" role="alert">
            {sizeList.error.message}
          </p>
        ) : null}
        <Field label="Or add instance types or patterns" hint="Separate several with commas or spaces, e.g. t3.*, m7g.large">
          {(p) => (
            <div className="form-row">
              <input {...p} value={sizeText} autoComplete="off" spellCheck={false} onChange={(e) => setSizeText(e.target.value)} />
              <button type="button" disabled={!sizeText.trim()} onClick={() => add(sizes, setSizes, sizeText, () => setSizeText(""))}>
                Add
              </button>
            </div>
          )}
        </Field>
      </fieldset>
      {typed ? (
        <p className="field-error" role="alert">
          {typed}
        </p>
      ) : null}
      {error ? <InlineError error={error} /> : null}
      <div className="actions">
        <button type="submit" className="primary" disabled={busy} aria-busy={busy || undefined}>
          {busy ? "Saving…" : "Save settings"}
        </button>
        <button type="button" onClick={onCancel}>
          Cancel
        </button>
      </div>
    </form>
  );
}

/** Allow-lists found in an older credential (ST2 gap) and what became of them; the credential's lists are no longer read. */
export function LegacyAllowListsNote({ a }: { a: CloudAccount }) {
  const n = legacyListsNote(a);
  if (!n) return null;
  return (
    <div className="notice small" role="note" aria-label="Allow-lists found in the credential">
      <p>{n.found}</p>
      <p>{n.rule}</p>
    </div>
  );
}