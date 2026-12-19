// Customers (card 21 over card 19's API): ownership of domains and share
// links, monthly quotas, suspension impact and restoring delivery.
// Customer-scoped members see only their customers (the API filters; the
// console never asks for others).

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type { Customer, CustomerRequest, QuotaAction, Service, Session, Share } from "../api/types";
import { can, customerScoped } from "../access";
import { Empty, ErrorState, Loading } from "../components/States";
import { useApi } from "../hooks";
import { PageHeading } from "../pages";
import { linkHandler, navigate } from "../router";
import { ConfirmButton } from "../servers/common";
import { Field, InlineError, fieldError, toApiError } from "../setup";
import {
  ACCOUNTS,
  customerImpact,
  customerPath,
  formatBytes,
  formatCount,
  overAdvisory,
  overLimit,
  ownedBy,
  parseDomains,
  periodLabel,
  quotaShare,
  quotaText,
  recentPeriods,
  serviceLabel,
  stateInfo,
  suspensionImpact,
} from "./model";
import { ActivityList, Badge, MultiPicker, Notice } from "./ui";

/** Customers, services and (when readable) shares for names and pickers. */
function useCustomerData(session: Session) {
  const readShares = can(session, "cluster.read");
  const [load, reload] = useApi(async (signal) => {
    const [customers, services, shares] = await Promise.all([
      api.customers(signal),
      can(session, "service.read") ? api.services(signal).catch(() => null) : Promise.resolve(null),
      readShares ? api.shares(signal).catch(() => [] as Share[]) : Promise.resolve([] as Share[]),
    ]);
    customers.sort((a, b) => a.name.localeCompare(b.name));
    return { customers, services, shares };
  });
  return [load, reload] as const;
}

const shareNamer = (shares: Share[]) => (id: string) => shares.find((s) => s.id === id)?.name ?? id;

function UsageCell({ c }: { c: Customer }) {
  const u = c.usage;
  if (!u) return <span className="muted">—</span>;
  const rq = quotaShare(u.requests, c.quota.requests);
  const bq = quotaShare(u.bytes, c.quota.bytes);
  const pct = (x: number | null) => (x === null ? "" : ` (${Math.round(x * 100)}%)`);
  return (
    <span>
      {formatCount(u.requests)} req{pct(rq)}
      <br />
      {formatBytes(u.bytes)}
      {pct(bq)}
    </span>
  );
}

export function CustomersView({ session }: { session: Session }) {
  const [load, reload] = useCustomerData(session);
  const [filter, setFilter] = useState("");
  const [creating, setCreating] = useState(false);
  const manage = can(session, "customer.manage") && !customerScoped(session);
  if (load.state === "loading") return <Loading label="Loading customers" />;
  if (load.state === "error") return <ErrorState error={load.error} onRetry={reload} />;
  const { customers, services, shares } = load.data;
  const f = filter.trim().toLowerCase();
  const shown = f
    ? customers.filter((c) => [c.name, c.email, c.id, ...c.domains].some((x) => x.toLowerCase().includes(f)))
    : customers;
  return (
    <div className="stack wide">
      <div className="row-between">
        <div>
          <h2 id="area-customers" tabIndex={-1}>
            Customers
          </h2>
          <p className="muted">
            {customerScoped(session)
              ? "Customers your access covers. Other customers are not shown."
              : "Customers own services and domain claims and may publish linked shares. Replication is never affected by customer changes."}
          </p>
        </div>
        {manage && !creating ? (
          <button type="button" className="primary" onClick={() => setCreating(true)}>
            Create customer
          </button>
        ) : null}
      </div>
      {creating ? (
        <section className="panel stack" aria-labelledby="new-customer-h">
          <h3 id="new-customer-h">New customer</h3>
          <CustomerForm
            cur={null}
            owned={[]}
            shares={shares}
            ownership
            onCancel={() => setCreating(false)}
            onSaved={(c) => {
              setCreating(false);
              navigate(customerPath(c.id));
            }}
          />
        </section>
      ) : null}
      {customers.length > 6 ? (
        <Field label="Find customer" hint="Name, email, ID or claimed domain">
          {(p) => <input {...p} type="search" value={filter} onChange={(e) => setFilter(e.target.value)} />}
        </Field>
      ) : null}
      {!customers.length ? (
        <Empty title={customerScoped(session) ? "No customers in your scope" : "No customers yet"}>
          {manage ? "Create a customer to claim domains and own services." : null}
        </Empty>
      ) : null}
      {shown.length ? (
        <div className="table-wrap">
          <table className="table">
            <caption className="visually-hidden">Customers</caption>
            <thead>
              <tr>
                <th scope="col">Customer</th>
                <th scope="col">State</th>
                <th scope="col">Domains</th>
                <th scope="col" className="num">
                  Services
                </th>
                <th scope="col">Usage this month</th>
              </tr>
            </thead>
            <tbody>
              {shown.map((c) => {
                const st = stateInfo(c);
                return (
                  <tr key={c.id}>
                    <td>
                      <a href={customerPath(c.id)} onClick={linkHandler(customerPath(c.id))}>
                        <strong>{c.name}</strong>
                      </a>
                      <div className="muted small">{c.email}</div>
                    </td>
                    <td>
                      <div className="badges">
                        <Badge tone={st.tone}>{st.label}</Badge>
                        {overAdvisory(c) ? <Badge tone="warn">Over quota · advisory</Badge> : null}
                      </div>
                    </td>
                    <td className="small">{c.domains.join(", ") || <span className="muted">None</span>}</td>
                    <td className="num">{services ? ownedBy(services, c.id).length : "—"}</td>
                    <td className="small">
                      <UsageCell c={c} />
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : customers.length ? (
        <p className="muted">No customer matches “{filter}”.</p>
      ) : null}
    </div>
  );
}

// ---- create / edit with impact review ----

const GB = 1e9;

function CustomerForm({
  cur,
  owned,
  shares,
  ownership,
  onSaved,
  onCancel,
}: {
  cur: Customer | null;
  owned: Service[];
  shares: Share[];
  /** May change domains, share links and quota (customer.manage, infrastructure scope). */
  ownership: boolean;
  onSaved: (c: Customer) => void;
  onCancel: () => void;
}) {
  const [name, setName] = useState(cur?.name ?? "");
  const [email, setEmail] = useState(cur?.email ?? "");
  const [domains, setDomains] = useState((cur?.domains ?? []).join("\n"));
  const [shareIds, setShareIds] = useState<string[]>(cur?.share_ids ?? []);
  const [requests, setRequests] = useState(String(cur?.quota.requests ?? 0));
  const [gb, setGb] = useState(String((cur?.quota.bytes ?? 0) / GB));
  const [action, setAction] = useState<QuotaAction>(cur?.quota.action === "suspend" ? "suspend" : "advisory");
  const [review, setReview] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const shareName = shareNamer(shares);

  const reqN = Number(requests);
  const gbN = Number(gb);
  const valid = name.trim() && email.trim() && Number.isSafeInteger(reqN) && reqN >= 0 && Number.isFinite(gbN) && gbN >= 0;
  const next: CustomerRequest = {
    name: name.trim(),
    email: email.trim(),
    domains: parseDomains(domains),
    share_ids: shareIds,
    quota: { requests: valid ? reqN : 0, bytes: valid ? Math.round(gbN * GB) : 0, action },
  };
  const impact = customerImpact(cur, next, owned, shareName);
  // Share options: every share; IDs the caller cannot name stay listed by ID.
  const shareOptions = [
    ...shares.map((s) => ({ value: s.id, label: s.name, hint: s.id })),
    ...shareIds.filter((id) => !shares.some((s) => s.id === id)).map((id) => ({ value: id, label: id })),
  ];

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!review) {
      setReview(true);
      return;
    }
    setBusy(true);
    setError(null);
    try {
      onSaved(cur ? await api.updateCustomer(cur.id, cur.revision, next) : await api.createCustomer(next));
    } catch (err) {
      setError(toApiError(err));
      setReview(false);
    } finally {
      setBusy(false);
    }
  };

  return (
    <form className="stack" onSubmit={submit} aria-label={cur ? `Edit ${cur.name}` : "Create customer"}>
      <fieldset className="stack plain" disabled={review || busy}>
        <div className="grid tight">
          <Field label="Customer name" error={fieldError(error, "name")}>
            {(p) => <input {...p} value={name} maxLength={128} required onChange={(e) => setName(e.target.value)} />}
          </Field>
          <Field label="Contact email" error={fieldError(error, "email")}>
            {(p) => <input {...p} type="email" value={email} maxLength={254} required onChange={(e) => setEmail(e.target.value)} />}
          </Field>
        </div>
        <Field
          label="Claimed domains"
          hint={ownership ? "One per line. A claim covers the domain and all its subdomains." : "Only infrastructure members with customer management change claims."}
          error={fieldError(error, "domains")}
        >
          {(p) => <textarea {...p} rows={3} value={domains} disabled={!ownership} spellCheck={false} onChange={(e) => setDomains(e.target.value)} />}
        </Field>
        <MultiPicker
          label="Shares this customer may publish"
          name="share"
          values={shareIds}
          options={shareOptions}
          onChange={setShareIds}
          disabled={!ownership}
          empty="No share links. Owned services cannot publish shares."
        />
        <div className="grid tight">
          <Field label="Monthly request quota" hint="0 = unlimited" error={fieldError(error, "quota.requests")}>
            {(p) => <input {...p} type="number" min={0} step={1} inputMode="numeric" value={requests} disabled={!ownership} onChange={(e) => setRequests(e.target.value)} />}
          </Field>
          <Field label="Monthly transfer quota (GB)" hint="0 = unlimited" error={fieldError(error, "quota.bytes")}>
            {(p) => <input {...p} type="number" min={0} step="any" inputMode="decimal" value={gb} disabled={!ownership} onChange={(e) => setGb(e.target.value)} />}
          </Field>
          <Field label="When a quota is exceeded">
            {(p) => (
              <select {...p} value={action} disabled={!ownership} onChange={(e) => setAction(e.target.value as QuotaAction)}>
                <option value="advisory">Record only (advisory)</option>
                <option value="suspend">Suspend delivery</option>
              </select>
            )}
          </Field>
        </div>
      </fieldset>
      {review ? (
        <section className="notice stack" aria-labelledby="impact-h" tabIndex={-1} ref={(el) => el?.focus()}>
          <h4 id="impact-h">Review impact</h4>
          <ul>
            {impact.lines.map((l) => (
              <li key={l}>{l}</li>
            ))}
          </ul>
          {impact.blockers.length ? (
            <ul className="bad-text">
              {impact.blockers.map((l) => (
                <li key={l}>{l}</li>
              ))}
            </ul>
          ) : null}
          <p className="muted small">Servers, share membership and replication are unchanged.</p>
        </section>
      ) : null}
      <InlineError error={error} />
      <div className="actions">
        {review ? (
          <>
            <button type="submit" className="primary" disabled={busy || !impact.changed || impact.blockers.length > 0}>
              {busy ? "Saving…" : cur ? "Save changes" : "Create customer"}
            </button>
            <button type="button" onClick={() => setReview(false)} disabled={busy}>
              Back to edit
            </button>
          </>
        ) : (
          <>
            <button type="submit" className="primary" disabled={!valid}>
              Review impact
            </button>
            <button type="button" onClick={onCancel}>
              Cancel
            </button>
          </>
        )}
      </div>
    </form>
  );
}

// ---- detail ----

export function CustomerDetail({ id, session, headingRef }: { id: string; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const [load, reload] = useApi(async (signal) => {
    const [customer, services, shares] = await Promise.all([
      api.customer(id, signal),
      can(session, "service.read") ? api.services(signal).catch(() => null) : Promise.resolve(null),
      can(session, "cluster.read") ? api.shares(signal).catch(() => [] as Share[]) : Promise.resolve([] as Share[]),
    ]);
    return { customer, services, shares };
  }, [id]);
  const [editing, setEditing] = useState(false);
  const [notice, setNotice] = useState("");
  const back = (
    <p className="crumbs">
      <a href={`${ACCOUNTS}#customers`} onClick={linkHandler(`${ACCOUNTS}#customers`)}>
        ← Customers
      </a>
    </p>
  );
  if (load.state === "loading")
    return (
      <>
        {back}
        <PageHeading ref={headingRef} title="Customer" />
        <Loading label="Loading customer" />
      </>
    );
  if (load.state === "error")
    return (
      <>
        {back}
        <PageHeading ref={headingRef} title={load.error.code === "not_found" ? "Customer not found" : "Customer"} />
        {load.error.code === "not_found" ? (
          <Empty title="No such customer in your access">It may have been deleted, or it belongs to a customer your scope does not include.</Empty>
        ) : (
          <ErrorState error={load.error} onRetry={reload} />
        )}
      </>
    );
  const { customer: c, services, shares } = load.data;
  const owned = services ? ownedBy(services, c.id) : [];
  const st = stateInfo(c);
  const edit = can(session, "customer.edit");
  const ownership = can(session, "customer.manage") && !customerScoped(session);
  const shareName = shareNamer(shares);
  const done = (msg: string) => {
    setNotice(msg);
    reload();
  };
  return (
    <>
      {back}
      <PageHeading ref={headingRef} title={c.name} summary={`${c.email} · ${c.id}`} />
      <div className="badges big">
        <Badge tone={st.tone}>{st.label}</Badge>
        {overAdvisory(c) ? <Badge tone="warn">Over quota · advisory</Badge> : null}
      </div>
      {notice ? <Notice text={notice} /> : null}
      <div className="grid">
        <section className="panel stack" aria-labelledby="own-h">
          <div className="row-between">
            <h2 id="own-h">Ownership and quota</h2>
            {edit && !editing ? (
              <button type="button" onClick={() => setEditing(true)}>
                Edit
              </button>
            ) : null}
          </div>
          {editing ? (
            <CustomerForm
              cur={c}
              owned={owned}
              shares={shares}
              ownership={ownership}
              onCancel={() => setEditing(false)}
              onSaved={() => {
                setEditing(false);
                done("Customer saved.");
              }}
            />
          ) : (
            <dl className="kv">
              <div>
                <dt>Domains</dt>
                <dd>{c.domains.length ? c.domains.join(", ") : "No claims"}</dd>
              </div>
              <div>
                <dt>Share links</dt>
                <dd>{c.share_ids.length ? c.share_ids.map(shareName).join(", ") : "None"}</dd>
              </div>
              <div>
                <dt>Quota</dt>
                <dd>{quotaText(c.quota)}</dd>
              </div>
            </dl>
          )}
          {!ownership && edit ? <p className="muted small">Domains, share links and quota are changed by infrastructure members with customer management.</p> : null}
        </section>
        <OwnedServices owned={owned} known={services !== null} />
        <UsagePanel c={c} services={services ?? []} />
        <SuspensionPanel c={c} owned={owned} edit={edit} ownership={ownership} onDone={done} onEdit={() => setEditing(true)} />
        {can(session, "audit.read") ? (
          <section className="panel stack" aria-labelledby="chist-h">
            <h2 id="chist-h">Change history</h2>
            <ActivityList label="customer history" fetch={(before, signal) => api.events({ subject_kind: "customer", subject_id: c.id }, before, signal)} />
          </section>
        ) : null}
        {ownership ? <DeletePanel c={c} owned={owned} /> : null}
      </div>
    </>
  );
}

function OwnedServices({ owned, known }: { owned: Service[]; known: boolean }) {
  return (
    <section className="panel stack" aria-labelledby="svc-h">
      <h2 id="svc-h">Owned services</h2>
      {!known ? <p className="muted">Services are not readable with your access.</p> : null}
      {known && !owned.length ? <p className="muted">No services are owned by this customer.</p> : null}
      {owned.length ? (
        <ul className="link-list">
          {owned.map((s) => (
            <li key={s.id}>
              <strong>{s.name}</strong> <span className="muted small">{s.domains.join(", ")}</span>
              <div className="muted small mono">{s.id}</div>
            </li>
          ))}
        </ul>
      ) : null}
    </section>
  );
}

function UsagePanel({ c, services }: { c: Customer; services: Service[] }) {
  const periods = useMemo(() => recentPeriods(new Date()), []);
  const [period, setPeriod] = useState(c.usage?.period ?? periods[0]!);
  const [usage] = useApi((signal) => api.customerUsage(c.id, period, signal), [c.id, period, c.revision]);
  const nameOf = (id: string) => services.find((s) => s.id === id)?.name ?? id;
  return (
    <section className="panel stack" aria-labelledby="usage-h">
      <h2 id="usage-h">Usage</h2>
      <Field label="Month (UTC)">
        {(p) => (
          <select {...p} value={period} onChange={(e) => setPeriod(e.target.value)}>
            {periods.map((x) => (
              <option key={x} value={x}>
                {periodLabel(x)}
              </option>
            ))}
          </select>
        )}
      </Field>
      {usage.state === "loading" ? <Loading label="Loading usage" /> : null}
      {usage.state === "error" ? <ErrorState error={usage.error} /> : null}
      {usage.state === "ready" ? (
        <>
          <dl className="kv">
            <div>
              <dt>Requests</dt>
              <dd>
                {formatCount(usage.data.requests)}
                {c.quota.requests ? ` of ${formatCount(c.quota.requests)}` : ""}
                <Meter used={usage.data.requests} limit={c.quota.requests} label="Requests used" />
              </dd>
            </div>
            <div>
              <dt>Transfer</dt>
              <dd>
                {formatBytes(usage.data.bytes)}
                {c.quota.bytes ? ` of ${formatBytes(c.quota.bytes)}` : ""}
                <Meter used={usage.data.bytes} limit={c.quota.bytes} label="Transfer used" />
              </dd>
            </div>
            {usage.data.exceeded_at ? (
              <div>
                <dt>Quota exceeded</dt>
                <dd className="bad-text">{new Date(usage.data.exceeded_at).toLocaleString()}</dd>
              </div>
            ) : null}
          </dl>
          {usage.data.services?.length ? (
            <div className="table-wrap">
              <table className="table compact">
                <caption className="visually-hidden">Usage by service</caption>
                <thead>
                  <tr>
                    <th scope="col">Service</th>
                    <th scope="col" className="num">
                      Requests
                    </th>
                    <th scope="col" className="num">
                      Transfer
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {usage.data.services.map((s) => (
                    <tr key={s.service_id}>
                      <td>{nameOf(s.service_id)}</td>
                      <td className="num">{formatCount(s.requests)}</td>
                      <td className="num">{formatBytes(s.bytes)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : (
            <p className="muted small">No delivery recorded in {periodLabel(period)}.</p>
          )}
        </>
      ) : null}
    </section>
  );
}

function Meter({ used, limit, label }: { used: number; limit: number; label: string }) {
  if (!limit) return null;
  const pct = Math.round((used / limit) * 100);
  return (
    <meter className="quota-meter" min={0} max={limit} low={limit * 0.8} high={limit * 0.95} optimum={0} value={Math.min(used, limit)} aria-label={`${label}: ${pct}%`}>
      {pct}%
    </meter>
  );
}

function SuspensionPanel({
  c,
  owned,
  edit,
  ownership,
  onDone,
  onEdit,
}: {
  c: Customer;
  owned: Service[];
  edit: boolean;
  ownership: boolean;
  onDone: (msg: string) => void;
  onEdit: () => void;
}) {
  const [reason, setReason] = useState("");
  const [asking, setAsking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const suspend = !c.suspended;
  const impact = suspensionImpact(c, owned, suspend);
  const run = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.setSuspension(c.id, c.revision, suspend, suspend ? reason.trim() : undefined);
      setAsking(false);
      setReason("");
      onDone(suspend ? "Delivery suspended." : "Delivery resumed.");
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const restoreQuota = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.updateCustomer(c.id, c.revision, { name: c.name, email: c.email, domains: c.domains, share_ids: c.share_ids, quota: { ...c.quota, action: "advisory" } });
      onDone("Quota action set to advisory; delivery resumes.");
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="panel stack" aria-labelledby="susp-h">
      <h2 id="susp-h">Delivery</h2>
      {c.suspended ? (
        <p>
          <strong className="bad-text">Suspended by an operator.</strong>
          {c.suspend_reason ? <> Reason: {c.suspend_reason}</> : null}
        </p>
      ) : c.state === "over_quota" ? (
        <p>
          <strong className="bad-text">Suspended automatically: a quota with action “suspend” is exceeded.</strong>
        </p>
      ) : (
        <p>Owned services are delivered normally{overLimit(c) ? " (over quota, advisory)" : ""}.</p>
      )}
      {c.state === "over_quota" && !c.suspended ? (
        ownership ? (
          <div className="stack">
            <p className="muted">Restore delivery by switching the quota to advisory or raising it. Usage history stays.</p>
            <div className="actions">
              <ConfirmButton
                label="Switch to advisory"
                className=""
                message={`Owned services (${owned.length}) resume serving; overage is recorded only.`}
                confirmLabel="Resume delivery"
                disabled={busy}
                onConfirm={restoreQuota}
              />
              <button type="button" onClick={onEdit} disabled={busy}>
                Raise quota…
              </button>
            </div>
          </div>
        ) : (
          <p className="muted">An infrastructure member with customer management can raise the quota or make it advisory.</p>
        )
      ) : null}
      {edit ? (
        asking ? (
          <div className="stack" role="group" aria-labelledby="susp-review-h">
            <h3 id="susp-review-h">{suspend ? "Suspend delivery?" : "Resume delivery?"}</h3>
            <ul>
              {impact.map((l) => (
                <li key={l}>{l}</li>
              ))}
            </ul>
            {suspend ? (
              <Field label="Reason (shown to operators)" hint="Optional, for example billing hold">
                {(p) => <input {...p} value={reason} maxLength={256} onChange={(e) => setReason(e.target.value)} />}
              </Field>
            ) : null}
            <div className="actions">
              <button type="button" className={suspend ? "danger" : "primary"} disabled={busy} onClick={run}>
                {busy ? "Working…" : suspend ? "Suspend delivery" : "Resume delivery"}
              </button>
              <button type="button" onClick={() => setAsking(false)} disabled={busy}>
                Cancel
              </button>
            </div>
          </div>
        ) : (
          <div className="actions">
            <button type="button" className={suspend ? "danger" : "primary"} onClick={() => setAsking(true)}>
              {suspend ? "Suspend delivery…" : "Resume delivery…"}
            </button>
          </div>
        )
      ) : null}
      <InlineError error={error} />
    </section>
  );
}

function DeletePanel({ c, owned }: { c: Customer; owned: Service[] }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const del = useCallback(async () => {
    setBusy(true);
    setError(null);
    try {
      await api.deleteCustomer(c.id, c.revision);
      navigate(`${ACCOUNTS}#customers`);
    } catch (e) {
      setError(toApiError(e));
      setBusy(false);
    }
  }, [c.id, c.revision]);
  useEffect(() => setError(null), [c.revision]);
  return (
    <section className="panel stack" aria-labelledby="del-h">
      <h2 id="del-h">Delete customer</h2>
      {owned.length ? (
        <p className="muted">
          Refused while it owns services ({owned.map(serviceLabel).join("; ")}). Move or delete them first.
        </p>
      ) : (
        <p className="muted">Releases its domain claims and share links. Usage history is kept for the audit trail.</p>
      )}
      <div className="actions danger-zone">
        <ConfirmButton
          label="Delete customer"
          message={`Delete ${c.name}? This cannot be undone.`}
          disabled={busy || owned.length > 0}
          onConfirm={del}
        />
      </div>
      <InlineError error={error} />
    </section>
  );
}
