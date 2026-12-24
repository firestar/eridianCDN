// Settings > Provisioning > Currency rates (contract v49 section 5.3): the
// USD value of one unit of each currency a provider bills in. Stored in the
// controller's cloud settings (currency_rates, GET/PUT
// /api/v1/cloud-settings; also MCP eridian_cloud_settings). Estimates, limits
// and the high-cost check use USD at these rates; a provider whose currency
// has no rate shows its own prices and cannot provision. No outside rate
// service is used: the operator sets each rate.

import { useEffect, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { ErrorState, Loading } from "../components/States";
import { useLocation } from "../router";
import { Field, InlineError, toApiError } from "../setup";
import { ReviewDialog } from "../ui";
import { cloud, type CloudProviderInfo, type CloudSettings } from "./api";
import { CURRENCIES, ratesText, settingsForm, settingsFromForm, settingsProblems, type CloudSettingsForm } from "./catalogModel";
import { learnProviders, providerMeta, providerOrder } from "./providers";
import "./cloud.css";

type Row = { currency: string; rate: string };

/** Billing currencies other than USD of the offered providers, with the providers using each. */
export function currenciesInUse(items: CloudProviderInfo[]): { currency: string; providers: string[] }[] {
  const by = new Map<string, string[]>();
  for (const p of [...items].sort((a, b) => providerOrder(a.provider) - providerOrder(b.provider))) {
    if (!p.available) continue;
    const c = p.capabilities?.currency || providerMeta(p.provider).currency;
    if (!c || c === "USD") continue;
    by.set(c, [...(by.get(c) ?? []), providerMeta(p.provider).label]);
  }
  return [...by.entries()].map(([currency, providers]) => ({ currency, providers }));
}

/** Per-row error from the local check or the controller (field currency_rates.<CUR>). */
function rowError(rows: Row[], i: number, local: string | undefined, server: ApiError | null): string | undefined {
  const r = rows[i]!;
  if (server?.field === `currency_rates.${r.currency}`) return server.message;
  if (!local) return undefined;
  // settingsProblems names the currency it is about; show it on that row only.
  if (local.startsWith(`${r.currency}:`) || local.startsWith(`${r.currency} is listed twice`)) return local;
  if (local.startsWith("Pick a currency") && (!/^[A-Z]{3}$/.test(r.currency) || r.currency === "USD")) return local;
  return undefined;
}

export function CurrencyRatesCard({ edit }: { edit: boolean }) {
  const loc = useLocation();
  const asked = new URLSearchParams(loc.search).get("currency") ?? "";
  const [cur, setCur] = useState<CloudSettings | null>(null);
  const [providers, setProviders] = useState<CloudProviderInfo[]>([]);
  const [error, setError] = useState<ApiError | null>(null);
  const [rows, setRows] = useState<Row[] | null>(null);
  const [review, setReview] = useState(false);
  const [busy, setBusy] = useState(false);
  const [saveError, setSaveError] = useState<ApiError | null>(null);
  const [saved, setSaved] = useState("");

  const load = () =>
    Promise.all([cloud.settings(), cloud.providersPage().catch(() => ({ items: [] as CloudProviderInfo[] }))]).then(
      ([s, p]) => {
        learnProviders(p.items);
        setCur(s);
        setProviders(p.items);
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  useEffect(() => {
    void load();
  }, []);

  const inUse = currenciesInUse(providers);
  const stored = cur?.currency_rates ?? {};
  const missing = inUse.filter((u) => !stored[u.currency]).map((u) => u.currency);

  const startEdit = (add?: string) => {
    if (!cur) return;
    setSaved("");
    setSaveError(null);
    const base: Row[] = settingsForm(cur).rates ?? [];
    const extra = add && !base.some((r) => r.currency === add) ? [{ currency: add, rate: "" }] : [];
    setRows([...base, ...extra]);
  };
  // A link from a blocked estimate (?currency=EUR) opens the editor with that row.
  useEffect(() => {
    if (cur && edit && asked && rows === null && !stored[asked] && /^[A-Z]{3}$/.test(asked)) startEdit(asked);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cur, asked, edit]);

  const form: CloudSettingsForm | null = cur && rows ? { ...settingsForm(cur), rates: rows } : null;
  const problem = form ? settingsProblems(form).rates : undefined;
  const next = cur && form && !problem ? settingsFromForm(cur, form) : null;

  const save = async () => {
    if (!next) return;
    setBusy(true);
    setSaveError(null);
    try {
      const s = await cloud.saveSettings(next);
      setCur(s);
      setReview(false);
      setRows(null);
      setSaved(`USD rates saved: ${ratesText(s.currency_rates)}.`);
    } catch (e) {
      setSaveError(toApiError(e));
      setReview(false);
    } finally {
      setBusy(false);
    }
  };
  const setRow = (i: number, patch: Partial<Row>) => setRows((rs) => (rs ?? []).map((r, j) => (j === i ? { ...r, ...patch } : r)));

  return (
    <section className="ui-card panel stack" aria-labelledby="currency-rates-h">
      <h2 id="currency-rates-h">USD rates of billing currencies</h2>
      <p className="muted small">
        Providers that bill in another currency show their own prices first. Estimates, account limits, the high-cost threshold and the cost confirmation use USD at
        these rates; a provider whose currency has no rate cannot provision. No outside rate service is used. Changing a rate makes estimates already reviewed in that
        currency stale: they are reviewed again. Also available to MCP clients (<code>eridian_cloud_settings</code>, <code>currency_rates</code>).
      </p>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!cur && !error ? <Loading label="Loading currency rates" /> : null}
      {cur && missing.length ? (
        <div className="rate-missing" role="alert">
          <h4>No rate for {missing.join(", ")}</h4>
          <p className="small">
            {inUse
              .filter((u) => missing.includes(u.currency))
              .map((u) => `${u.providers.join(" and ")} bill${u.providers.length === 1 ? "s" : ""} in ${u.currency}`)
              .join("; ")}
            : provisioning there is blocked until the rate is set.
          </p>
        </div>
      ) : null}
      {cur && !rows ? (
        <>
          {Object.keys(stored).length ? (
            <table className="table compact">
              <caption className="visually-hidden">Current USD rates</caption>
              <thead>
                <tr>
                  <th scope="col">Currency</th>
                  <th scope="col">USD per unit</th>
                  <th scope="col">Used by</th>
                </tr>
              </thead>
              <tbody>
                {Object.entries(stored)
                  .sort(([a], [b]) => a.localeCompare(b))
                  .map(([c, v]) => (
                    <tr key={c}>
                      <td>{c}</td>
                      <td>
                        1 {c} = {v} USD
                      </td>
                      <td>{inUse.find((u) => u.currency === c)?.providers.join(", ") || <span className="muted">no offered provider</span>}</td>
                    </tr>
                  ))}
              </tbody>
            </table>
          ) : (
            <p className="muted">No rates set.</p>
          )}
          {saved ? (
            <p className="notice" role="status">
              {saved}
            </p>
          ) : null}
          {edit ? (
            <div className="actions">
              <button type="button" className={missing.length ? "primary" : undefined} onClick={() => startEdit(missing[0])}>
                {missing.length ? `Set the ${missing[0]} rate` : "Edit rates"}
              </button>
            </div>
          ) : (
            <p className="muted small">Your access can read the rates but not change them.</p>
          )}
        </>
      ) : null}
      {cur && rows ? (
        <form
          className="stack"
          noValidate
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            if (next) setReview(true);
          }}
        >
          <div className="rate-rows">
            {rows.length === 0 ? <p className="muted small">No rates: saving clears every rate.</p> : null}
            {rows.map((r, i) => {
              const err = rowError(rows, i, problem, saveError);
              return (
                <fieldset key={i} className="rate-row" aria-label={`Rate ${i + 1}`}>
                  <Field label="Currency">
                    {(p) => (
                      <select {...p} value={r.currency} onChange={(e) => setRow(i, { currency: e.target.value })}>
                        {[...new Set([...CURRENCIES, r.currency])].map((c) => (
                          <option key={c} value={c}>
                            {c}
                            {inUse.some((u) => u.currency === c) ? " (used by an offered provider)" : ""}
                          </option>
                        ))}
                      </select>
                    )}
                  </Field>
                  <Field label={`USD per 1 ${r.currency}`} error={err} hint="Decimal, up to 6 digits after the point">
                    {(p) => (
                      <input {...p} type="text" inputMode="decimal" autoComplete="off" placeholder="1.08" value={r.rate} onChange={(e) => setRow(i, { rate: e.target.value })} />
                    )}
                  </Field>
                  <button type="button" aria-label={`Remove the ${r.currency} rate`} onClick={() => setRows(rows.filter((_, j) => j !== i))}>
                    Remove
                  </button>
                </fieldset>
              );
            })}
          </div>
          {problem && !rows.some((_, i) => rowError(rows, i, problem, null)) ? (
            <p className="field-error" role="alert">
              {problem}
            </p>
          ) : null}
          <div className="actions">
            <button
              type="button"
              onClick={() => {
                const free = [...inUse.map((u) => u.currency), ...CURRENCIES].find((c) => !rows.some((r) => r.currency === c)) ?? "EUR";
                setRows([...rows, { currency: free, rate: "" }]);
              }}
              disabled={rows.length >= 32}
            >
              Add a rate
            </button>
            <button type="submit" className="primary" disabled={!next}>
              Review changes
            </button>
            <button type="button" onClick={() => setRows(null)}>
              Cancel
            </button>
          </div>
          {saveError && !saveError.field?.startsWith("currency_rates.") ? <InlineError error={saveError} /> : null}
        </form>
      ) : null}
      {review && cur && next ? (
        <ReviewDialog
          open
          title="Save USD rates"
          confirmLabel="Save rates"
          busy={busy}
          error={saveError?.message}
          onConfirm={() => void save()}
          onClose={() => setReview(false)}
          changes={[{ label: "USD rates", before: ratesText(cur.currency_rates), after: ratesText(next.currency_rates) }]}
          impact="Applies to the next catalog request and estimate at once. Reviewed estimates in a changed currency must be reviewed again before creating."
        />
      ) : null}
    </section>
  );
}
