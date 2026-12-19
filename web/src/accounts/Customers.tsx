// Customers (card 21 over card 19's API): ownership of domains and share
// links, monthly quotas, suspension impact and restoring delivery.
// Customer-scoped members see only their customers (the API filters; the
// console never asks for others).

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type { Customer, CustomerQuota, CustomerRequest, QuotaAction, Service, Session, Share } from "../api/types";
import { can, customerScoped } from "../access";
import { Empty, ErrorState, Loading } from "../components/States";
import { serviceHref } from "../delivery/serviceModel";
import { useApi } from "../hooks";
import { linkHandler, navigate } from "../router";
import { ConfirmButton } from "../servers/common";
import { Field, InlineError, fieldError, toApiError } from "../setup";
import { sharePath } from "../shares/model";
import { Card, Dialog, Meter, PageHeader, ReviewDialog, StatusBadge, useToast } from "../ui";
import "./accounts.css";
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
  quotaText,
  recentPeriods,
  serviceLabel,
  stateInfo,
  suspensionImpact,
  usageTone,
} from "./model";
import { ActivityList, MultiPicker, Notice } from "./ui";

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

/** Requests and transfer against the monthly quota; a plain figure when unlimited. */
function UsageMeters({ requests, bytes, quota }: { requests: number; bytes: number; quota: CustomerQuota }) {
  return (
    <div className="acct-usage">
      {quota.requests > 0 ? (
        <Meter
          label="Requests"
          value={requests}
          max={quota.requests}
          tone={usageTone(requests, quota.requests)}
          display={`${formatCount(requests)} / ${formatCount(quota.requests)}`}
        />
      ) : (
        <p className="acct-usage-line">
          <span>Requests</span>
          <strong>{formatCount(requests)}</strong>
          <small className="muted">no quota</small>
        </p>
      )}
      {quota.bytes > 0 ? (
        <Meter label="Transfer" value={bytes} max={quota.bytes} tone={usageTone(bytes, quota.bytes)} display={`${formatBytes(bytes)} / ${formatBytes(quota.bytes)}`} />
      ) : (
        <p className="acct-usage-line">
          <span>Transfer</span>
          <strong>{formatBytes(bytes)}</strong>
          <small className="muted">no quota</small>
        </p>
      )}
    </div>
  );
}

function StateBadges({ c }: { c: Customer }) {
  const st = stateInfo(c);
  return (
    <div className="badges">
      <StatusBadge tone={st.tone}>{st.label}</StatusBadge>
      {overAdvisory(c) ? <StatusBadge tone="warn">Over quota · advisory</StatusBadge> : null}
    </div>
  );
}

export function CustomersView({ session }: { session: Session }) {
  const [load, reload] = useCustomerData(session);
  const toast = useToast();
  const [filter, setFilter] = useState("");
  const [editing, setEditing] = useState<Customer | "new" | null>(null);
  const [toggling, setToggling] = useState<Customer | null>(null);
  const scoped = customerScoped(session);
  const manage = can(session, "customer.manage") && !scoped;
  const edit = can(session, "customer.edit");
  if (load.state === "loading") return <Loading label="Loading customers" />;
  if (load.state === "error") return <ErrorState error={load.error} onRetry={reload} />;
  const { customers, services, shares } = load.data;
  const f = filter.trim().toLowerCase();
  const shown = f
    ? customers.filter((c) => [c.name, c.email, c.id, ...c.domains].some((x) => x.toLowerCase().includes(f)))
    : customers;
  const cur = editing && editing !== "new" ? editing : null;
  return (
    <div className="stack wide">
      <div className="row-between">
        <div>
          <h2 id="area-customers" tabIndex={-1}>
            Customers
          </h2>
          <p className="muted">
            {scoped
              ? "Customers your access covers. Other customers are not shown."
              : "Customers own services and domain claims and may publish linked shares. Replication is never affected by customer changes."}
          </p>
        </div>
        {manage ? (
          <button type="button" className="primary" onClick={() => setEditing("new")}>
            Create customer
          </button>
        ) : null}
      </div>
      {customers.length > 6 ? (
        <Field label="Find customer" hint="Name, email, ID or claimed domain">
          {(p) => <input {...p} type="search" value={filter} onChange={(e) => setFilter(e.target.value)} />}
        </Field>
      ) : null}
      {!customers.length ? (
        <Empty title={scoped ? "No customers in your scope" : "No customers yet"}>
          {manage ? "Create a customer to claim domains and own services." : null}
        </Empty>
      ) : null}
      {shown.length ? (
        <div className="acct-cards">
          {shown.map((c) => (
            <CustomerCard
              key={c.id}
              c={c}
              services={services}
              shares={shares}
              shareLinks={can(session, "cluster.read")}
              edit={edit}
              onEdit={() => setEditing(c)}
              onToggle={() => setToggling(c)}
            />
          ))}
        </div>
      ) : customers.length ? (
        <p className="muted">No customer matches “{filter}”.</p>
      ) : null}
      {editing ? (
        <Dialog open size="lg" title={cur ? `Edit ${cur.name}` : "Create customer"} onClose={() => setEditing(null)}>
          <div className="acct-dialog">
            <CustomerForm
              cur={cur}
              owned={cur && services ? ownedBy(services, cur.id) : []}
              shares={shares}
              ownership={manage}
              onCancel={() => setEditing(null)}
              onSaved={(saved) => {
                setEditing(null);
                toast({ tone: "good", title: cur ? "Customer saved" : "Customer created", detail: saved.name });
                reload();
              }}
            />
          </div>
        </Dialog>
      ) : null}
      {toggling ? (
        <SuspendDialog
          c={toggling}
          owned={services ? ownedBy(services, toggling.id) : []}
          onClose={() => setToggling(null)}
          onDone={(msg) => {
            toast({ tone: "good", title: msg, detail: toggling.name });
            setToggling(null);
            reload();
          }}
        />
      ) : null}
    </div>
  );
}

function CustomerCard({
  c,
  services,
  shares,
  shareLinks,
  edit,
  onEdit,
  onToggle,
}: {
  c: Customer;
  /** null: services are not readable with this access. */
  services: Service[] | null;
  shares: Share[];
  /** The Shares page is reachable (cluster.read). */
  shareLinks: boolean;
  edit: boolean;
  onEdit: () => void;
  onToggle: () => void;
}) {
  const owned = services ? ownedBy(services, c.id) : [];
  const shareName = shareNamer(shares);
  const detail = customerPath(c.id);
  // Claims no owned service uses yet, so the list shows every domain once.
  const unused = c.domains.filter((d) => !owned.some((s) => s.domains.some((x) => x === d || x.endsWith(`.${d}`))));
  return (
    <Card
      level={3}
      className="acct-customer"
      title={
        <a href={detail} onClick={linkHandler(detail)}>
          {c.name}
        </a>
      }
      meta={c.email}
      actions={<StateBadges c={c} />}
    >
      <div className="acct-customer-grid">
        <div>
          <p className="acct-label">Owned services and domains</p>
          {services === null ? <p className="muted small">Services are not readable with your access.</p> : null}
          {owned.length || unused.length ? (
            <ul className="acct-list">
              {owned.map((s) => {
                const to = serviceHref(s.id);
                return (
                  <li key={s.id}>
                    <a href={to} onClick={linkHandler(to)}>
                      {serviceLabel(s)}
                    </a>
                  </li>
                );
              })}
              {unused.map((d) => (
                <li key={d} className="muted">
                  {d} <span className="small">· claimed, no service</span>
                </li>
              ))}
            </ul>
          ) : services !== null ? (
            <p className="muted small">No services or domain claims.</p>
          ) : null}
        </div>
        <div>
          <p className="acct-label">Linked shares</p>
          {c.share_ids.length ? (
            <ul className="acct-list">
              {c.share_ids.map((id) => {
                const to = sharePath(id);
                return (
                  <li key={id}>
                    {shareLinks ? (
                      <a href={to} onClick={linkHandler(to)}>
                        {shareName(id)}
                      </a>
                    ) : (
                      shareName(id)
                    )}
                  </li>
                );
              })}
            </ul>
          ) : (
            <p className="muted small">None</p>
          )}
          <p className="muted small">A link allows publishing the share; replication stays independent.</p>
        </div>
        <div>
          <p className="acct-label">Usage{c.usage ? ` · ${periodLabel(c.usage.period)}` : ""}</p>
          {c.usage ? <UsageMeters requests={c.usage.requests} bytes={c.usage.bytes} quota={c.quota} /> : <p className="muted small">No usage reported.</p>}
          {c.suspended && c.suspend_reason ? <p className="muted small">Suspended: {c.suspend_reason}</p> : null}
        </div>
      </div>
      <div className="actions acct-customer-actions">
        {edit ? (
          <button type="button" aria-label={`Edit customer ${c.name}`} onClick={onEdit}>
            Edit customer
          </button>
        ) : null}
        {edit ? (
          <button type="button" className={c.suspended ? undefined : "danger"} aria-label={`${c.suspended ? "Resume" : "Suspend"} delivery for ${c.name}`} onClick={onToggle}>
            {c.suspended ? "Resume delivery" : "Suspend delivery"}
          </button>
        ) : null}
        <a className="button" href={detail} onClick={linkHandler(detail)} aria-label={`Usage and history of ${c.name}`}>
          Usage and history
        </a>
      </div>
    </Card>
  );
}

/** Review before suspending or resuming delivery for a customer. */
function SuspendDialog({ c, owned, onClose, onDone }: { c: Customer; owned: Service[]; onClose: () => void; onDone: (msg: string) => void }) {
  const suspend = !c.suspended;
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const run = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.setSuspension(c.id, c.revision, suspend, suspend ? reason.trim() : undefined);
      onDone(suspend ? "Delivery suspended" : "Delivery resumed");
    } catch (e) {
      setError(toApiError(e));
      setBusy(false);
    }
  };
  return (
    <ReviewDialog
      open
      title={`${suspend ? "Suspend" : "Resume"} delivery · ${c.name}`}
      changes={[{ label: "Delivery", before: suspend ? stateInfo(c).label : "Suspended", after: suspend ? "Suspended" : "Resumed" }]}
      impact={
        <div className="stack acct-dialog">
          <ul className="acct-impact">
            {suspensionImpact(c, owned, suspend).map((l) => (
              <li key={l}>{l}</li>
            ))}
          </ul>
          {suspend ? (
            <Field label="Reason (shown to operators)" hint="Optional, for example billing hold">
              {(p) => <input {...p} value={reason} maxLength={256} disabled={busy} onChange={(e) => setReason(e.target.value)} />}
            </Field>
          ) : null}
        </div>
      }
      confirmLabel={suspend ? "Suspend delivery" : "Resume delivery"}
      danger={suspend}
      busy={busy}
      error={error?.message}
      onConfirm={() => void run()}
      onClose={onClose}
    />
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
  const back = { to: `${ACCOUNTS}#customers`, label: "Customers" };
  if (load.state === "loading")
    return (
      <>
        <PageHeader ref={headingRef} back={back} title="Customer" />
        <Loading label="Loading customer" />
      </>
    );
  if (load.state === "error")
    return (
      <>
        <PageHeader ref={headingRef} back={back} title={load.error.code === "not_found" ? "Customer not found" : "Customer"} />
        {load.error.code === "not_found" ? (
          <Empty title="No such customer in your access">It may have been deleted, or it belongs to a customer your scope does not include.</Empty>
        ) : (
          <ErrorState error={load.error} onRetry={reload} />
        )}
      </>
    );
  const { customer: c, services, shares } = load.data;
  const owned = services ? ownedBy(services, c.id) : [];
  const edit = can(session, "customer.edit");
  const ownership = can(session, "customer.manage") && !customerScoped(session);
  const shareName = shareNamer(shares);
  const done = (msg: string) => {
    setNotice(msg);
    reload();
  };
  return (
    <>
      <PageHeader ref={headingRef} back={back} title={c.name} summary={`${c.email} · ${c.id}`} />
      <StateBadges c={c} />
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
          <UsageMeters requests={usage.data.requests} bytes={usage.data.bytes} quota={c.quota} />
          {usage.data.exceeded_at ? <p className="bad-text small">Quota exceeded {new Date(usage.data.exceeded_at).toLocaleString()}</p> : null}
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
  const [asking, setAsking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const suspend = !c.suspended;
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
        <div className="actions">
          <button type="button" className={suspend ? "danger" : "primary"} onClick={() => setAsking(true)}>
            {suspend ? "Suspend delivery…" : "Resume delivery…"}
          </button>
        </div>
      ) : null}
      {asking ? (
        <SuspendDialog
          c={c}
          owned={owned}
          onClose={() => setAsking(false)}
          onDone={(msg) => {
            setAsking(false);
            onDone(`${msg}.`);
          }}
        />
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
