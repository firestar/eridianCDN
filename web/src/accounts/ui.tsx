// Shared controls for Accounts and My account (card 21).

import { useCallback, useEffect, useState, type ReactNode } from "react";
import type { ApiError } from "../api/client";
import type { EffectivePermissions, MeridianEvent, Page } from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { when } from "../servers/common";
import { toApiError } from "../setup";
import { describeEvent, permissionDiff, permissionLabel, type Tone } from "./model";

export function Badge({ tone, children }: { tone: Tone; children: ReactNode }) {
  return <span className={`badge badge-${tone}`}>{children}</span>;
}

/**
 * Several values from a large option set (customers, shares): chips with
 * remove buttons plus a searchable combobox to add one more.
 */
export function MultiPicker({
  label,
  values,
  options,
  onChange,
  disabled,
  empty = "None selected.",
  name,
}: {
  label: string;
  values: string[];
  options: ComboOption[];
  onChange: (values: string[]) => void;
  disabled?: boolean;
  empty?: string;
  /** Item noun for button names, e.g. "customer". */
  name: string;
}) {
  const [add, setAdd] = useState("");
  const labelOf = (v: string) => options.find((o) => o.value === v)?.label ?? v;
  const left = options.filter((o) => !values.includes(o.value));
  const id = `pick-${name.replace(/\W+/g, "-")}`;
  return (
    <div className="field">
      <span className="label-like" id={`${id}-label`}>
        {label}
      </span>
      {values.length ? (
        <ul className="chips chips-edit" aria-labelledby={`${id}-label`}>
          {values.map((v) => (
            <li key={v}>
              <span>{labelOf(v)}</span>
              {disabled ? null : (
                <button type="button" className="chip-x" aria-label={`Remove ${name} ${labelOf(v)}`} onClick={() => onChange(values.filter((x) => x !== v))}>
                  ×
                </button>
              )}
            </li>
          ))}
        </ul>
      ) : (
        <p className="muted small">{empty}</p>
      )}
      {disabled || !left.length ? null : (
        <div className="form-row">
          <div className="field">
            <label htmlFor={`${id}-add`}>Add {name}</label>
            <Combobox
              id={`${id}-add`}
              value={add}
              options={left}
              placeholder={`Search ${name}s`}
              onChange={(v) => {
                setAdd("");
                if (v && !values.includes(v)) onChange([...values, v]);
              }}
            />
          </div>
        </div>
      )}
    </div>
  );
}

/** Effective permissions as granted/denied lists with plain wording. */
export function PermissionList({ eff, scopeLabel }: { eff: EffectivePermissions; scopeLabel: string }) {
  return (
    <div className="perm-grid">
      <div>
        <p className="label-like">Can</p>
        {eff.granted.length ? (
          <ul className="perm-list">
            {eff.granted.map((g) => (
              <li key={g.permission} className="ok-text">
                <span aria-hidden="true">✓ </span>
                {permissionLabel(g.permission)}
                <span className="muted small"> · {g.scope === "customers" ? scopeLabel : "everywhere"}</span>
              </li>
            ))}
          </ul>
        ) : (
          <p className="bad-text">Nothing — {eff.status === "disabled" ? "the account is disabled" : "no grants"}.</p>
        )}
      </div>
      {eff.denied.length ? (
        <div>
          <p className="label-like">Cannot</p>
          <ul className="perm-list muted">
            {eff.denied.map((p) => (
              <li key={p}>
                <span aria-hidden="true">– </span>
                {permissionLabel(p)}
              </li>
            ))}
          </ul>
        </div>
      ) : null}
    </div>
  );
}

/** Gained/lost permissions between the current access and a previewed one. */
export function PermissionDelta({ cur, next }: { cur: EffectivePermissions | null; next: EffectivePermissions }) {
  const { gained, lost } = permissionDiff(cur, next);
  if (!gained.length && !lost.length) return <p className="muted">Effective permissions stay the same.</p>;
  return (
    <ul className="perm-list">
      {gained.map((p) => (
        <li key={`+${p}`} className="ok-text">
          Gains: {permissionLabel(p)}
        </li>
      ))}
      {lost.map((p) => (
        <li key={`-${p}`} className="bad-text">
          Loses: {permissionLabel(p)}
        </li>
      ))}
    </ul>
  );
}

/**
 * Newest-first access history with "Show older" paging. fetch gets the
 * before cursor (undefined for the first page).
 */
export function ActivityList({ fetch, label }: { fetch: (before: string | undefined, signal?: AbortSignal) => Promise<Page<MeridianEvent>>; label: string }) {
  const [items, setItems] = useState<MeridianEvent[]>([]);
  const [cursor, setCursor] = useState<string | undefined>(undefined);
  const [state, setState] = useState<"loading" | "ready" | "more">("loading");
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    setState("loading");
    fetch(undefined, ctl.signal).then(
      (p) => {
        if (ctl.signal.aborted) return;
        setItems(p.items);
        setCursor(p.next_cursor || undefined);
        setError(null);
        setState("ready");
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        setError(toApiError(e));
        setState("ready");
      },
    );
    return () => ctl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nonce]);
  const more = useCallback(async () => {
    setState("more");
    try {
      const p = await fetch(cursor);
      setItems((x) => [...x, ...p.items]);
      setCursor(p.next_cursor || undefined);
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setState("ready");
    }
  }, [cursor, fetch]);
  if (state === "loading") return <Loading label={`Loading ${label}`} />;
  return (
    <div className="stack">
      {error ? <ErrorState error={error} onRetry={() => setNonce((n) => n + 1)} /> : null}
      {!error && !items.length ? <Empty title="No recorded activity" /> : null}
      {items.length ? (
        <ol className="activity" aria-label={label}>
          {items.map((ev) => {
            const d = describeEvent(ev);
            const bad = ev.type === "access.denied" || ev.type.endsWith("_failed") || ev.type === "team.invitation_rejected";
            return (
              <li key={ev.id}>
                <span className={bad ? "bad-text" : undefined}>
                  <strong>{d.title}</strong>
                </span>
                {d.detail ? <span className="muted small"> · {d.detail}</span> : null}
                <time className="muted small" dateTime={ev.time}>
                  {when(ev.time)}
                </time>
              </li>
            );
          })}
        </ol>
      ) : null}
      {cursor ? (
        <button type="button" onClick={more} disabled={state === "more"}>
          {state === "more" ? "Loading…" : "Show older"}
        </button>
      ) : null}
    </div>
  );
}

/** Polite status line for completed actions. */
export function Notice({ text }: { text: string }) {
  return (
    <p className="ok-line" role="status" aria-live="polite">
      {text}
    </p>
  );
}
