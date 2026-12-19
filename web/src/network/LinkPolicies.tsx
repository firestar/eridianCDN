// Link policies (card 42c): the editor dialog, the per-link panel in the
// link detail and the "Link policies" tab. A policy covers both directions
// of the link between two servers; "forward" is data from the first to the
// second. Agents enforce it when pulling from the peer.

import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { Field, InlineError, toApiError } from "../setup";
import { ago } from "../servers/common";
import { linkHandler } from "../router";
import { net, type LinkPolicy } from "./api";
import { apiField, DEFAULT_SLOW_MS, emptyLinkForm, formOf, isDefault, pairKey, rateText, specOf, summary, type LinkForm, type LinkFormErrors } from "./linkModel";
import type { NodeNames } from "./NetworkPage";

export interface LinkPolicies {
  list: LinkPolicy[];
  byPair: Map<string, LinkPolicy>;
  error: ApiError | null;
  loaded: boolean;
  reload: () => void;
}

/** Every link policy (at most 4096 exist), keyed by unordered pair. */
export function useLinkPolicies(): LinkPolicies {
  const [list, setList] = useState<LinkPolicy[]>([]);
  const [error, setError] = useState<ApiError | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  useEffect(() => {
    const ctl = new AbortController();
    (async () => {
      const out: LinkPolicy[] = [];
      let after: string | undefined;
      do {
        const p = await net.linkPolicies({}, after, 1000, ctl.signal);
        out.push(...p.items);
        after = p.next_cursor || undefined;
      } while (after && out.length < 5000);
      return out;
    })().then(
      (l) => {
        if (ctl.signal.aborted) return;
        setList(l);
        setError(null);
        setLoaded(true);
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        setError(toApiError(e));
        setLoaded(true);
      },
    );
    return () => ctl.abort();
  }, [nonce]);
  const byPair = useMemo(() => new Map(list.map((p) => [pairKey(p.from_node_id, p.to_node_id), p])), [list]);
  return { list, byPair, error, loaded, reload };
}

/** Compact badge for a link's policy in tables. */
export function PolicyBadge({ p, from }: { p?: LinkPolicy | undefined; from?: string }) {
  if (!p) return <span className="muted small">Default</span>;
  if (!p.enabled) return <span className="badge badge-bad">Disabled</span>;
  return (
    <span className="badge badge-muted" title={summary(p, from)}>
      {isDefault(p) ? "Policy" : "Custom"}
    </span>
  );
}

// ---- editor dialog ----

export function LinkPolicyDialog({
  names,
  policy,
  from = "",
  to = "",
  onClose,
  onSaved,
}: {
  names: NodeNames;
  /** Existing policy to edit; absent: add one. */
  policy?: LinkPolicy | null;
  from?: string;
  to?: string;
  onClose: () => void;
  onSaved: (p: LinkPolicy | null) => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  const [form, setForm] = useState<LinkForm>(() => (policy ? formOf(policy) : emptyLinkForm(from, to)));
  const [errors, setErrors] = useState<LinkFormErrors>({});
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [confirmRemove, setConfirmRemove] = useState(false);
  // Opened from a link (or editing): the pair is fixed, no pickers.
  const fixedPair = !!policy || (!!from && !!to);
  useEffect(() => {
    const d = ref.current;
    if (d && !d.open) d.showModal();
  }, []);
  const set = (patch: Partial<LinkForm>) => {
    setForm((f) => ({ ...f, ...patch }));
    // A field's error clears once it is edited.
    setErrors((errs) => {
      const next = { ...errs };
      for (const k of Object.keys(patch) as (keyof LinkForm)[]) delete next[k];
      return next;
    });
  };
  const a = names.name(form.from || undefined);
  const b = names.name(form.to || undefined);

  const fail = (e: unknown) => {
    const err = toApiError(e);
    if (err.code === "already_exists") {
      setErrors({ to: "These two servers already have a link policy. Edit it from the Link policies tab or the link's detail." });
      setError(null);
      setBusy(false);
      return;
    }
    const field = err.field ? apiField[err.field] : undefined;
    if (field) setErrors({ [field]: err.message });
    setError(field ? null : err);
    setBusy(false);
  };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const { spec, errors: errs } = specOf(form);
    setErrors(errs);
    if (!spec || busy) return;
    setBusy(true);
    setError(null);
    try {
      onSaved(policy ? await net.updateLinkPolicy(policy.id, policy.revision, spec) : await net.createLinkPolicy(spec));
    } catch (err) {
      fail(err);
    }
  };
  const remove = async () => {
    if (!policy || busy) return;
    if (!confirmRemove) {
      setConfirmRemove(true);
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await net.deleteLinkPolicy(policy.id, policy.revision);
      onSaved(null);
    } catch (err) {
      fail(err);
    }
  };
  const nodeOptions = names.options;

  return (
    <dialog ref={ref} className="dialog" aria-labelledby={titleId} onClose={onClose} onCancel={(e) => busy && e.preventDefault()}>
      <form onSubmit={submit} className="stack" noValidate>
        <h2 id={titleId}>{policy ? `Edit link · ${a} ↔ ${b}` : fixedPair ? `Add link policy · ${a} ↔ ${b}` : "Add link policy"}</h2>
        <p className="muted small">
          Applies to both directions. Each server enforces it when it pulls from the other: disabled links carry no replication, caps
          limit the bytes received, and attempts bound retries per chunk before another source is tried.
        </p>
        {fixedPair ? null : (
          <div className="grid two">
            <Field label="First server" error={errors.from}>
              {(p) => <Combobox id={p.id} value={form.from} options={nodeOptions} onChange={(v) => set({ from: v })} placeholder="Search servers" invalid={!!errors.from} />}
            </Field>
            <Field label="Second server" error={errors.to}>
              {(p) => <Combobox id={p.id} value={form.to} options={nodeOptions} onChange={(v) => set({ to: v })} placeholder="Search servers" invalid={!!errors.to} />}
            </Field>
          </div>
        )}
        <Field label="Desired link" hint="Disabled stops replication over this link in both directions; other sources are used instead.">
          {(p) => (
            <select {...p} value={form.enabled ? "on" : "off"} onChange={(e) => set({ enabled: e.target.value === "on" })}>
              <option value="on">Enabled</option>
              <option value="off">Disabled</option>
            </select>
          )}
        </Field>
        <div className="grid two">
          <Field label={`Forward cap (MiB/s) · ${a} → ${b}`} hint="Empty: no cap. Share bandwidth limits still apply." error={errors.forward}>
            {(p) => <input {...p} inputMode="decimal" value={form.forward} onChange={(e) => set({ forward: e.target.value })} placeholder="No cap" />}
          </Field>
          <Field label={`Reverse cap (MiB/s) · ${b} → ${a}`} hint="Empty: no cap." error={errors.reverse}>
            {(p) => <input {...p} inputMode="decimal" value={form.reverse} onChange={(e) => set({ reverse: e.target.value })} placeholder="No cap" />}
          </Field>
          <Field label="Slow above (ms)" hint={`Mean latency at or above this marks the link degraded. Empty: fleet default (${DEFAULT_SLOW_MS} ms).`} error={errors.slowMs}>
            {(p) => <input {...p} inputMode="numeric" value={form.slowMs} onChange={(e) => set({ slowMs: e.target.value })} placeholder={String(DEFAULT_SLOW_MS)} />}
          </Field>
          <Field label="Max attempts per chunk" hint="1–20. Empty: 3." error={errors.attempts}>
            {(p) => <input {...p} inputMode="numeric" value={form.attempts} onChange={(e) => set({ attempts: e.target.value })} placeholder="3" />}
          </Field>
        </div>
        <Field label="Note (optional, audited)" error={errors.note}>
          {(p) => <input {...p} value={form.note} maxLength={256} onChange={(e) => set({ note: e.target.value })} />}
        </Field>
        <InlineError error={error} />
        {confirmRemove ? (
          <p className="notice notice-bad" role="alert">
            Remove the policy for {a} ↔ {b}? Both directions return to defaults (enabled, no link cap). Select Remove link again to confirm.
          </p>
        ) : null}
        <div className="actions">
          <button type="submit" className="primary" disabled={busy}>
            {busy ? "Saving…" : policy ? "Save link" : "Add link"}
          </button>
          {policy ? (
            <button type="button" className="danger" disabled={busy} onClick={remove}>
              Remove link
            </button>
          ) : null}
          <button type="button" disabled={busy} onClick={() => ref.current?.close()}>
            Cancel
          </button>
        </div>
      </form>
    </dialog>
  );
}

// ---- panel in a node link's detail ----

export function LinkPolicyPanel({
  from,
  to,
  names,
  policies,
  canEdit,
}: {
  from: string;
  to: string;
  names: NodeNames;
  policies: LinkPolicies;
  canEdit: boolean;
}) {
  const [open, setOpen] = useState(false);
  const p = policies.byPair.get(pairKey(from, to));
  const a = names.name(from);
  const b = names.name(to);
  const fwd = p ? (p.from_node_id === from ? p.forward_bytes_per_second : p.reverse_bytes_per_second) : 0;
  const rev = p ? (p.from_node_id === from ? p.reverse_bytes_per_second : p.forward_bytes_per_second) : 0;
  return (
    <section className="stack" aria-labelledby="link-policy-h">
      <div className="row-between">
        <h3 id="link-policy-h">Link policy</h3>
        {canEdit ? (
          <button type="button" onClick={() => setOpen(true)} disabled={!policies.loaded}>
            {p ? "Edit link" : "Add link policy"}
          </button>
        ) : null}
      </div>
      {policies.error ? <ErrorState error={policies.error} onRetry={policies.reload} /> : null}
      {p ? (
        <dl className="kv compact">
          <div>
            <dt>Desired link</dt>
            <dd>{p.enabled ? "Enabled" : <span className="badge badge-bad">Disabled</span>}</dd>
          </div>
          <div>
            <dt>
              {a} → {b}
            </dt>
            <dd>{rateText(fwd)}</dd>
          </div>
          <div>
            <dt>
              {b} → {a}
            </dt>
            <dd>{rateText(rev)}</dd>
          </div>
          <div>
            <dt>Slow above</dt>
            <dd>{p.slow_ms ? `${p.slow_ms} ms` : `${DEFAULT_SLOW_MS} ms (fleet default)`}</dd>
          </div>
          <div>
            <dt>Max attempts</dt>
            <dd>{p.max_attempts || "3 (default)"}</dd>
          </div>
          {p.note ? (
            <div>
              <dt>Note</dt>
              <dd>{p.note}</dd>
            </div>
          ) : null}
          <div>
            <dt>Updated</dt>
            <dd>
              {ago(p.updated_at)} · r{p.revision}
            </dd>
          </div>
        </dl>
      ) : (
        <p className="muted small">No policy: enabled in both directions, no link cap, fleet slow threshold, 3 attempts per chunk.</p>
      )}
      {open ? (
        <LinkPolicyDialog
          names={names}
          policy={p ?? null}
          from={from}
          to={to}
          onClose={() => setOpen(false)}
          onSaved={() => {
            setOpen(false);
            policies.reload();
          }}
        />
      ) : null}
    </section>
  );
}

// ---- "Link policies" tab ----

export function PoliciesView({
  names,
  policies,
  canEdit,
  node,
  onNode,
  linkHref,
}: {
  names: NodeNames;
  policies: LinkPolicies;
  canEdit: boolean;
  node: string;
  onNode: (id: string) => void;
  linkHref: (from: string, to: string) => string;
}) {
  const [edit, setEdit] = useState<LinkPolicy | "new" | null>(null);
  const rows = policies.list.filter((p) => !node || p.from_node_id === node || p.to_node_id === node);
  return (
    <div className="stack wide">
      <section className="panel stack wide" aria-labelledby="area-policies">
        <div className="row-between">
          <h2 id="area-policies" tabIndex={-1}>
            Link policies
          </h2>
          {canEdit ? (
            <button type="button" className="primary" onClick={() => setEdit("new")} disabled={!policies.loaded}>
              Add link policy
            </button>
          ) : null}
        </div>
        <p className="muted small">
          Links without a policy replicate with defaults. Policies are delivered to both servers of the link, which enforce them; a
          server that is offline applies its policies when it reconnects.
        </p>
        <div className="filters" role="group" aria-label="Policy filters">
          <div className="field">
            <label htmlFor="lp-node">Server (either end)</label>
            <Combobox id="lp-node" value={node} options={[{ value: "", label: "All servers" }, ...names.options]} onChange={onNode} />
          </div>
        </div>
        {policies.error ? <ErrorState error={policies.error} onRetry={policies.reload} /> : null}
        {!policies.loaded ? <Loading label="Loading link policies" /> : null}
        {policies.loaded && !rows.length && !policies.error ? (
          <Empty title="No link policies">{node ? "No policy names this server." : "Add one to cap, disable or tune a link."}</Empty>
        ) : null}
        {rows.length ? (
          <div className="table-wrap">
            <table className="table compact">
              <thead>
                <tr>
                  <th scope="col">Link</th>
                  <th scope="col">State</th>
                  <th scope="col">Forward → </th>
                  <th scope="col">← Reverse</th>
                  <th scope="col" className="num">
                    Slow above
                  </th>
                  <th scope="col" className="num">
                    Attempts
                  </th>
                  <th scope="col">Updated</th>
                  {canEdit ? <th scope="col">Actions</th> : null}
                </tr>
              </thead>
              <tbody>
                {rows.map((p) => (
                  <tr key={p.id}>
                    <td>
                      <a href={linkHref(p.from_node_id, p.to_node_id)} onClick={linkHandler(linkHref(p.from_node_id, p.to_node_id))}>
                        {names.name(p.from_node_id)} ↔ {names.name(p.to_node_id)}
                      </a>
                      {p.note ? <div className="muted small">{p.note}</div> : null}
                    </td>
                    <td>{p.enabled ? <span className="badge badge-good">Enabled</span> : <span className="badge badge-bad">Disabled</span>}</td>
                    <td>{rateText(p.forward_bytes_per_second)}</td>
                    <td>{rateText(p.reverse_bytes_per_second)}</td>
                    <td className="num">{p.slow_ms ? `${p.slow_ms} ms` : "Default"}</td>
                    <td className="num">{p.max_attempts || "Default"}</td>
                    <td>{ago(p.updated_at)}</td>
                    {canEdit ? (
                      <td>
                        <button type="button" onClick={() => setEdit(p)} aria-label={`Edit link ${names.name(p.from_node_id)} ↔ ${names.name(p.to_node_id)}`}>
                          Edit
                        </button>
                      </td>
                    ) : null}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
      </section>
      {edit ? (
        <LinkPolicyDialog
          names={names}
          policy={edit === "new" ? null : edit}
          from={edit === "new" ? node : ""}
          onClose={() => setEdit(null)}
          onSaved={() => {
            setEdit(null);
            policies.reload();
          }}
        />
      ) : null}
    </div>
  );
}
