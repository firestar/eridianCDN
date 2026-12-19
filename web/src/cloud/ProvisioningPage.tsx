// Provisioning (card 34, v25 layout): one card per cloud provider with its
// connected accounts, a full-width request form with a live cost estimate
// (provider-specific selectors, placement and share assignments), and the
// durable jobs: per-server progress, identity approval by fingerprint,
// delivery hold, drain, cancel, retry and server removal with cleanup.
// Nothing here approves or releases a server on its own; new servers
// always arrive pending with delivery held.

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type { Role, Session } from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { ErrorState, Loading } from "../components/States";
import { MultiPick } from "../delivery/MultiPick";
import type { Section } from "../nav";
import { linkHandler, navigate, useLocation } from "../router";
import { addServerLink, canEdit, ConfirmButton, inventoryLink, nodePath, useLabels, usePoll, when, type Labels } from "../servers/common";
import { Pairs } from "../servers/parts";
import "../servers/servers.css";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { roleText } from "../shares/model";
import { Card, PageHeader, ReviewDialog, StatusBadge } from "../ui";
import { cloud, type CloudAccount, type CloudCatalog, type CloudEstimate, type CloudProvision, type CloudServer } from "./api";
import {
  active,
  canCancel,
  canRemoveServer,
  diskTier,
  estimateKey,
  formProblems,
  imagesFor,
  keep,
  money,
  needsApproval,
  networksFor,
  newIdempotencyKey,
  PROVISIONING,
  provisionStateText,
  provisionTone,
  providerLabel,
  retryBlocker,
  SERVER_STEPS,
  serverProgress,
  serverStateText,
  serverTone,
  sizeHint,
  sizesFor,
  terms,
  toRequest,
  type ProvisionForm,
  type ShareRow,
} from "./model";

const ROLES: { value: Role; label: string }[] = [
  { value: "agent", label: "Agent (replication)" },
  { value: "edge", label: "Edge (content delivery)" },
  { value: "lookup", label: "Lookup (zone routing)" },
];

/** Always offered, connected or not; other providers appear once they have an account. */
const PROVIDERS = ["aws", "azure", "gcp"];
const ACCOUNTS = "/accounts#cloud";
const requestLink = (accountId: string) => `${PROVISIONING}?account=${encodeURIComponent(accountId)}#requests`;

export function ProvisioningPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const edit = canEdit(session);
  const labels = useLabels();
  const loc = useLocation();
  const asked = new URLSearchParams(loc.search).get("account") ?? "";
  const [accounts, setAccounts] = useState<CloudAccount[] | null>(null);
  const [provisions, setProvisions] = useState<CloudProvision[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);

  const load = useCallback(() => {
    Promise.all([cloud.accounts(), cloud.provisions()]).then(
      ([a, p]) => {
        setAccounts(a.sort((x, y) => x.provider.localeCompare(y.provider) || x.name.localeCompare(y.name)));
        setProvisions(p.sort((x, y) => y.created_at.localeCompare(x.created_at)));
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  }, []);
  useEffect(load, [load]);
  const moving = (provisions ?? []).some(active);
  usePoll(load, moving ? 2_000 : 8_000);

  const connected = (accounts ?? []).filter((a) => a.status === "connected");
  const current = connected.find((a) => a.id === asked) ?? connected[0];
  return (
    <>
      <PageHeader
        ref={headingRef}
        title={section.title}
        summary="Add servers through a connected cloud account. They enroll pending, with delivery disabled."
        actions={
          <>
            <a className="button" href={ACCOUNTS} onClick={linkHandler(ACCOUNTS)}>
              Manage accounts
            </a>
            <a className="button" href={addServerLink()} onClick={linkHandler(addServerLink())}>
              Add server
            </a>
          </>
        }
      />
      {error ? <ErrorState error={error} onRetry={load} /> : null}
      {!accounts && !error ? <Loading label="Loading cloud accounts" /> : null}
      <div className="sv-page">
        {accounts ? <ProviderCards accounts={accounts} provisions={provisions ?? []} edit={edit} current={current?.provider ?? ""} /> : null}
        {accounts ? <RequestPanel accounts={accounts} asked={current?.id ?? ""} labels={labels} edit={edit} onCreated={load} /> : null}
        {accounts && provisions ? <JobsPanel accounts={accounts} provisions={provisions} labels={labels} edit={edit} reload={load} /> : null}
      </div>
    </>
  );
}

// ---- providers ----

function ProviderCards({ accounts, provisions, edit, current }: { accounts: CloudAccount[]; provisions: CloudProvision[]; edit: boolean; current: string }) {
  const providers = [...new Set([...PROVIDERS, ...accounts.map((a) => a.provider)])];
  return (
    <div className="sv-providers" role="group" aria-label="Cloud providers">
      {providers.map((prov) => {
        const mine = accounts.filter((a) => a.provider === prov);
        const connected = mine.filter((a) => a.status === "connected");
        const trouble = mine.length - connected.length;
        const servers = provisions.filter((p) => p.provider === prov).reduce((n, p) => n + p.servers.filter((s) => s.state !== "deleted" && s.state !== "pending").length, 0);
        const name = providerLabel(prov);
        const first = connected[0];
        return (
          <section key={prov} className="ui-card sv-provider" aria-label={name} aria-current={edit && first && current === prov ? "true" : undefined}>
            <div>
              <h2>{name}</h2>
              <small>
                {connected.length} connected account{connected.length === 1 ? "" : "s"}
                {trouble ? ` · ${trouble} not connected` : ""}
              </small>
            </div>
            <p className="muted">
              {connected.length
                ? connected
                    .slice(0, 2)
                    .map((a) => a.name)
                    .join(", ") + (connected.length > 2 ? ` +${connected.length - 2}` : "") + " · "
                : ""}
              {servers} server{servers === 1 ? "" : "s"}
            </p>
            {first && edit ? (
              <button type="button" className="primary sv-provider-go" onClick={() => navigate(requestLink(first.id))}>
                Provision {name}
              </button>
            ) : first ? null : (
              <a className="button sv-provider-go" href={ACCOUNTS} onClick={linkHandler(ACCOUNTS)}>
                Add cloud account
              </a>
            )}
          </section>
        );
      })}
    </div>
  );
}

// ---- request ----

const emptyForm = (accountId: string): ProvisionForm => ({
  accountId,
  region: "",
  image: "",
  size: "",
  network: "",
  diskGiB: 64,
  quantity: 1,
  namePrefix: "",
  roles: ["agent", "edge"],
  maxAttempts: 3,
  siteId: "",
  groupIds: [],
  shares: [],
});

function RequestPanel({ accounts, asked, labels, edit, onCreated }: { accounts: CloudAccount[]; asked: string; labels: Labels; edit: boolean; onCreated: () => void }) {
  const connected = accounts.filter((a) => a.status === "connected");
  const [f, setF] = useState<ProvisionForm>(() => emptyForm(asked));
  const [catalog, setCatalog] = useState<CloudCatalog | null>(null);
  const [catError, setCatError] = useState<ApiError | null>(null);
  const [est, setEst] = useState<{ key: string; e: CloudEstimate } | null>(null);
  const [estError, setEstError] = useState<ApiError | null>(null);
  const [review, setReview] = useState<{ key: string; idem: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const [submitError, setSubmitError] = useState<ApiError | null>(null);
  const [created, setCreated] = useState<CloudProvision | null>(null);
  const set = (patch: Partial<ProvisionForm>) => {
    setF((cur) => ({ ...cur, ...patch }));
    setReview(null);
  };

  // The provider cards (and links from Cloud accounts) choose the account.
  useEffect(() => {
    if (asked && asked !== f.accountId) set({ ...emptyForm(asked) });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [asked]);

  // Catalog of the chosen account; selections follow what it offers.
  useEffect(() => {
    setCatalog(null);
    setCatError(null);
    setEst(null);
    if (!f.accountId) return;
    const ctl = new AbortController();
    cloud.catalog(f.accountId, ctl.signal).then(
      (c) => !ctl.signal.aborted && setCatalog(c),
      (e: unknown) => !ctl.signal.aborted && setCatError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [f.accountId]);
  useEffect(() => {
    if (!catalog) return;
    setF((cur) => {
      const region = keep(cur.region, catalog.regions);
      const image = keep(cur.image, imagesFor(catalog, region));
      const size = keep(cur.size, sizesFor(catalog, region, image));
      const network = keep(cur.network, networksFor(catalog, region));
      const diskGiB = Math.max(cur.diskGiB, catalog.disk.min_gib);
      return region === cur.region && image === cur.image && size === cur.size && network === cur.network && diskGiB === cur.diskGiB
        ? cur
        : { ...cur, region, image, size, network, diskGiB };
    });
  }, [catalog, f.region, f.image]);

  const problems = formProblems(f, catalog);
  const valid = !!catalog && Object.keys(problems).length === 0;
  const req = useMemo(() => toRequest(f), [f]);
  const key = estimateKey(req);

  // Live estimate (debounced): the controller prices it from the catalog.
  useEffect(() => {
    if (!valid) return;
    const ctl = new AbortController();
    const t = setTimeout(() => {
      cloud.estimate(req, ctl.signal).then(
        (e) => {
          if (ctl.signal.aborted) return;
          setEst({ key, e });
          setEstError(null);
        },
        (e: unknown) => !ctl.signal.aborted && setEstError(toApiError(e)),
      );
    }, 350);
    return () => {
      clearTimeout(t);
      ctl.abort();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, valid]);
  const fresh = est && est.key === key ? est.e : null;

  const submit = async () => {
    if (!fresh || !review) return;
    setBusy(true);
    setSubmitError(null);
    try {
      const r = await cloud.create({ ...req, confirm_monthly_usd_micros: fresh.monthly_usd_micros, idempotency_key: review.idem });
      setCreated(r.provision);
      setReview(null);
      setF((cur) => ({ ...emptyForm(cur.accountId), region: cur.region, image: cur.image, size: cur.size, network: cur.network }));
      onCreated();
    } catch (e) {
      const err = toApiError(e);
      setSubmitError(err);
      if (err.details?.reason === "cost_changed") {
        // Re-price; the operator reviews the new amount before confirming.
        setEst(null);
        setReview(null);
        cloud.estimate(req).then((e2) => setEst({ key, e: e2 }), () => undefined);
      }
    } finally {
      setBusy(false);
    }
  };

  const acct = accounts.find((a) => a.id === f.accountId);
  const t = terms(acct?.provider ?? "");
  const opts = useMemo(() => {
    if (!catalog) return null;
    return {
      regions: catalog.regions.map((r): ComboOption => ({ value: r.id, label: r.name, hint: r.id })),
      images: imagesFor(catalog, f.region).map((i): ComboOption => ({ value: i.id, label: i.name, hint: [i.os, i.arch].filter(Boolean).join(" · ") })),
      sizes: sizesFor(catalog, f.region, f.image).map((s): ComboOption => ({ value: s.id, label: s.id, hint: sizeHint(s) })),
      networks: networksFor(catalog, f.region).map((n): ComboOption => ({ value: n.id, label: n.name, hint: n.id })),
    };
  }, [catalog, f.region, f.image]);
  const siteOpts = useMemo(
    () => [{ value: "", label: "No site" }, ...labels.sites.map((s): ComboOption => ({ value: s.id, label: s.name, hint: s.description ?? "" }))],
    [labels.sites],
  );
  const groupOpts = useMemo(() => labels.groups.map((g): ComboOption => ({ value: g.id, label: g.name })), [labels.groups]);
  const shareOpts = useMemo(() => labels.shares.map((s): ComboOption => ({ value: s.id, label: s.name, hint: s.paused ? "paused" : "" })), [labels.shares]);
  const img = catalog?.images.find((i) => i.id === f.image);
  const win = img?.os === "windows";

  if (!edit) {
    return (
      <Card title="New servers" titleId="area-requests">
        <p className="muted">Your access can follow provisioning jobs but not start them.</p>
      </Card>
    );
  }
  if (connected.length === 0) {
    // The provider cards already say so and link to Cloud accounts.
    return (
      <h2 id="area-requests" tabIndex={-1} className="visually-hidden">
        Provisioning requests
      </h2>
    );
  }

  const fe = (field: string, local?: string) => local ?? fieldError(estError ?? submitError, field);
  const shareRow = (i: number, patch: Partial<ShareRow>) => set({ shares: f.shares.map((s, j) => (j === i ? { ...s, ...patch } : s)) });
  const regionName = catalog?.regions.find((r) => r.id === f.region)?.name ?? f.region;

  return (
    <Card title={acct ? `Provision · ${providerLabel(acct.provider)}` : "New servers"} titleId="area-requests" meta={acct?.name}>
      {created ? (
        <p className="notice" role="status">
          Provision of {created.quantity} server{created.quantity === 1 ? "" : "s"} queued ({money(created.estimate.monthly_usd_micros)}/month). Follow it in{" "}
          <a href={`${PROVISIONING}#jobs`} onClick={linkHandler(`${PROVISIONING}#jobs`)}>
            Provisioning jobs
          </a>
          .
        </p>
      ) : null}
      <form
        className="sv-request"
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          setSubmitError(null);
          if (valid && fresh) setReview({ key, idem: newIdempotencyKey() });
        }}
      >
        <div className="sv-form">
          <fieldset className="sv-set">
            <legend>Account and location</legend>
            <div className="sv-grid">
              <Field label={t.account} error={fe("account_id", problems.account)}>
                {(p) => (
                  <select {...p} value={f.accountId} onChange={(e) => set({ ...emptyForm(e.target.value) })}>
                    {[...new Set(connected.map((a) => a.provider))].map((prov) => (
                      <optgroup key={prov} label={providerLabel(prov)}>
                        {connected
                          .filter((a) => a.provider === prov)
                          .map((a) => (
                            <option key={a.id} value={a.id}>
                              {a.name}
                              {a.last_check?.provider_account ? ` · ${a.last_check.provider_account}` : ""}
                            </option>
                          ))}
                      </optgroup>
                    ))}
                  </select>
                )}
              </Field>
              {opts ? (
                <Field label={t.region} error={fe("region", problems.region)} hint={`${catalog?.regions.length ?? 0} offered`}>
                  {(p) => <Combobox id={p.id} value={f.region} options={opts.regions} onChange={(v) => set({ region: v })} placeholder={`Search ${t.region.toLowerCase()}s`} {...comboAria(p)} />}
                </Field>
              ) : null}
            </div>
            {catError ? <ErrorState error={catError} /> : null}
            {f.accountId && !catalog && !catError ? <Loading label="Loading what this account offers" /> : null}
          </fieldset>

          {catalog && opts ? (
            <>
              <fieldset className="sv-set">
                <legend>Servers</legend>
                <div className="sv-grid">
                  <Field label={t.image} error={fe("image", problems.image)}>
                    {(p) => <Combobox id={p.id} value={f.image} options={opts.images} onChange={(v) => set({ image: v })} placeholder="Search images" {...comboAria(p)} />}
                  </Field>
                  <Field label={t.size} error={fe("size", problems.size)} hint={opts.sizes.length ? `${opts.sizes.length} fit this image` : undefined}>
                    {(p) => <Combobox id={p.id} value={f.size} options={opts.sizes} onChange={(v) => set({ size: v })} placeholder="Search sizes" {...comboAria(p)} />}
                  </Field>
                  <Field label={t.network} error={fe("network", problems.network)}>
                    {(p) => <Combobox id={p.id} value={f.network} options={opts.networks} onChange={(v) => set({ network: v })} placeholder="Search networks" {...comboAria(p)} />}
                  </Field>
                </div>
                <div className="sv-grid">
                  <Field
                    label={`${catalog.disk.type} disk (GiB)`}
                    error={fe("disk_gib", problems.disk)}
                    hint={diskTier(catalog, f.diskGiB) || `${catalog.disk.min_gib}–${catalog.disk.max_gib} GiB · ${money(catalog.disk.monthly_usd_micros_per_gib)}/GiB-month`}
                  >
                    {(p) => (
                      <input
                        {...p}
                        type="number"
                        inputMode="numeric"
                        min={catalog.disk.min_gib}
                        max={catalog.disk.max_gib}
                        value={f.diskGiB}
                        onChange={(e) => set({ diskGiB: Number(e.target.value) })}
                      />
                    )}
                  </Field>
                  <Field label="Quantity" error={fe("quantity", problems.quantity)}>
                    {(p) => <input {...p} type="number" inputMode="numeric" min={1} max={50} value={f.quantity} onChange={(e) => set({ quantity: Number(e.target.value) })} />}
                  </Field>
                  <Field label="Name prefix" error={fe("name_prefix", problems.prefix)} hint={`Servers are named ${f.namePrefix || "cloud"}-01, -02…`}>
                    {(p) => (
                      <input {...p} value={f.namePrefix} maxLength={40} autoComplete="off" placeholder="cloud" onChange={(e) => set({ namePrefix: e.target.value.toLowerCase() })} />
                    )}
                  </Field>
                  <Field label="Attempts per run">
                    {(p) => (
                      <select {...p} value={f.maxAttempts} onChange={(e) => set({ maxAttempts: Number(e.target.value) })}>
                        {Array.from({ length: 10 }, (_, i) => i + 1).map((n) => (
                          <option key={n} value={n}>
                            {n}
                          </option>
                        ))}
                      </select>
                    )}
                  </Field>
                </div>
                <div role="group" aria-labelledby="roles-l" className="sv-form">
                  <p id="roles-l" className="label-like">
                    Roles
                  </p>
                  <div className="form-row">
                    {ROLES.map((r) => (
                      <label key={r.value} className="inline-check">
                        <input
                          type="checkbox"
                          checked={f.roles.includes(r.value)}
                          onChange={(e) => set({ roles: e.target.checked ? [...f.roles, r.value] : f.roles.filter((x) => x !== r.value) })}
                        />{" "}
                        {r.label}
                      </label>
                    ))}
                  </div>
                  {problems.roles ? <p className="field-error">{problems.roles}</p> : null}
                </div>
              </fieldset>

              <fieldset className="sv-set">
                <legend>Placement and shares</legend>
                <div className="sv-grid">
                  <Field label="Site" error={fe("placement.site_id")}>
                    {(p) => <Combobox id={p.id} value={f.siteId} options={siteOpts} onChange={(v) => set({ siteId: v })} placeholder="Search sites" {...comboAria(p)} />}
                  </Field>
                  <Field label="Groups" error={fe("placement.group_ids")}>
                    {(p) => <MultiPick id={p.id} label="groups" values={f.groupIds} options={groupOpts} onChange={(v) => set({ groupIds: v })} placeholder="Search groups to add" />}
                  </Field>
                </div>
                {f.shares.length ? (
                  <ul className="sv-list" aria-label="Share assignments">
                    {f.shares.map((s, i) => (
                      <li key={i} className="sv-row">
                        <div className="sv-grid" style={{ flex: "1 1 520px" }}>
                          <Field label={`Share ${i + 1}`} error={fe(`shares[${i}].share_id`, problems[`share${i}`])}>
                            {(p) => <Combobox id={p.id} value={s.share_id} options={shareOpts} onChange={(v) => shareRow(i, { share_id: v })} placeholder="Search shares" {...comboAria(p)} />}
                          </Field>
                          <Field label="Role">
                            {(p) => (
                              <select {...p} value={s.role} onChange={(e) => shareRow(i, { role: e.target.value as ShareRow["role"] })}>
                                {(Object.keys(roleText) as ShareRow["role"][]).map((r) => (
                                  <option key={r} value={r}>
                                    {roleText[r]}
                                  </option>
                                ))}
                              </select>
                            )}
                          </Field>
                          <Field label="Folder on each server" error={fe(`shares[${i}].path`, problems[`path${i}`])}>
                            {(p) => <input {...p} value={s.path} autoComplete="off" spellCheck={false} onChange={(e) => shareRow(i, { path: e.target.value })} />}
                          </Field>
                        </div>
                        <button type="button" onClick={() => set({ shares: f.shares.filter((_, j) => j !== i) })} aria-label={`Remove share assignment ${i + 1}`}>
                          Remove
                        </button>
                      </li>
                    ))}
                  </ul>
                ) : (
                  <p className="muted small">No share assignments: the servers join no share until you add them to one.</p>
                )}
                <div className="actions">
                  <button
                    type="button"
                    disabled={f.shares.length >= 16 || labels.shares.length === 0}
                    onClick={() => set({ shares: [...f.shares, { share_id: "", role: "receive_only", path: win ? "D:\\eridian\\" : "/srv/eridian/" }] })}
                  >
                    Add share assignment
                  </button>
                </div>
                <p className="muted small">Applied when each server enrolls. Replication starts only after a server is approved. Membership never publishes content; services do.</p>
              </fieldset>
            </>
          ) : null}
        </div>

        <aside className="sv-inner sv-estimate" aria-live="polite" aria-labelledby="est-h">
          <h3 id="est-h">Estimated cost</h3>
          {!catalog ? <p className="muted">Choose an account to see what it offers.</p> : null}
          {catalog && !valid ? <p className="muted">Complete the request to see the estimate.</p> : null}
          {valid && !fresh && !estError ? <Loading label="Pricing" /> : null}
          {estError ? <InlineError error={estError} /> : null}
          {valid && fresh && catalog ? <EstimateView e={fresh} catalog={catalog} size={f.size} /> : null}
          <button type="submit" className="primary sv-provider-go" disabled={!valid || !fresh}>
            Review provisioning
          </button>
          {!review && submitError ? <InlineError error={submitError} /> : null}
        </aside>
      </form>

      {review && fresh && catalog ? (
        <ReviewDialog
          open
          size="lg"
          title={`Provision ${f.quantity} · ${providerLabel(catalog.provider)} · ${regionName}`}
          confirmLabel={`Provision ${f.quantity} for ${money(fresh.monthly_usd_micros, fresh.currency)}/month`}
          busy={busy}
          error={submitError?.message}
          onConfirm={() => void submit()}
          onClose={() => setReview(null)}
          changes={[
            { label: "Account", after: acct?.name ?? f.accountId },
            { label: t.region, after: regionName },
            { label: "Servers", after: `${f.quantity} × ${f.size} · ${img?.name ?? f.image} · ${f.diskGiB} GiB ${catalog.disk.type}` },
            { label: t.network, after: catalog.networks.find((n) => n.id === f.network)?.name ?? f.network },
            { label: "Names and roles", after: `${f.namePrefix || "cloud"}-01… · ${f.roles.join(", ")}` },
            {
              label: "Placement",
              after: `${f.siteId ? labels.siteName(f.siteId) : "No site"}${f.groupIds.length ? ` · ${f.groupIds.map(labels.groupName).join(", ")}` : " · no groups"}`,
            },
            { label: "Shares", after: f.shares.length ? f.shares.map((s) => `${labels.shareName(s.share_id)} → ${s.path} (${roleText[s.role]})`).join("; ") : "None" },
            { label: "Monthly estimate", after: money(fresh.monthly_usd_micros, fresh.currency) },
          ]}
          impact={
            <>
              New servers enroll <strong>pending with delivery disabled</strong>. They cost money from creation until removed, whether or not you approve them.
              {fresh.note ? ` Estimate: ${fresh.note}.` : ""}
            </>
          }
        />
      ) : null}
    </Card>
  );
}

/** Passes Field's description and invalid state through to a Combobox. */
function comboAria(p: { "aria-describedby"?: string; "aria-invalid"?: boolean }) {
  return { ...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {}), ...(p["aria-invalid"] ? { invalid: true } : {}) };
}

function EstimateView({ e, catalog, size }: { e: CloudEstimate; catalog: CloudCatalog; size: string }) {
  const s = catalog.sizes.find((x) => x.id === size);
  return (
    <>
      <p className="est-total">
        <strong>{money(e.monthly_usd_micros, e.currency)}</strong> per month
      </p>
      <Pairs
        label="Estimate breakdown"
        rows={[
          [`Compute · ${s?.name ?? size}`, money(e.compute_usd_micros, e.currency)],
          [`Disk · ${catalog.disk.type}`, money(e.disk_usd_micros, e.currency)],
          ["Per server", money(e.per_server_usd_micros, e.currency)],
          [`× ${e.quantity} server${e.quantity === 1 ? "" : "s"}`, money(e.monthly_usd_micros, e.currency)],
        ]}
      />
      {e.note ? <p className="muted small">{e.note}</p> : null}
    </>
  );
}

// ---- jobs ----

type JobFilter = "open" | "all";

function JobsPanel({
  accounts,
  provisions,
  labels,
  edit,
  reload,
}: {
  accounts: CloudAccount[];
  provisions: CloudProvision[];
  labels: Labels;
  edit: boolean;
  reload: () => void;
}) {
  const [filter, setFilter] = useState<JobFilter>("open");
  const [account, setAccount] = useState("");
  const [limit, setLimit] = useState(20);
  const weekAgo = new Date(Date.now() - 7 * 86_400_000).toISOString();
  const open = (p: CloudProvision) =>
    active(p) ||
    p.state === "awaiting_approval" ||
    p.servers.some(needsApproval) ||
    ((p.state === "failed" || p.state === "canceled") && p.updated_at >= weekAgo);
  const shown = provisions.filter((p) => (filter === "all" || open(p)) && (!account || p.account_id === account));
  const counts = {
    running: provisions.filter(active).length,
    awaiting: provisions.reduce((n, p) => n + p.servers.filter(needsApproval).length, 0),
    failed: provisions.filter((p) => p.state === "failed").length,
  };
  return (
    <section className="sv-page" aria-labelledby="area-jobs">
      <div className="sv-job-head">
        <div>
          <h2 id="area-jobs" tabIndex={-1} style={{ margin: 0 }}>
            Provisioning jobs
          </h2>
          {provisions.length ? (
            <p className="muted small" role="status" style={{ margin: "3px 0 0" }}>
              {counts.running} running · {counts.awaiting} server{counts.awaiting === 1 ? "" : "s"} awaiting approval · {counts.failed} failed
            </p>
          ) : null}
        </div>
        {provisions.length ? (
          <div className="sv-row-side">
            <select value={filter} onChange={(e) => setFilter(e.target.value as JobFilter)} aria-label="Which provisioning jobs to show" title="Needs attention: running, awaiting approval, and failed or canceled in the last 7 days">
              <option value="open">Needs attention</option>
              <option value="all">All jobs</option>
            </select>
            {accounts.length > 1 ? (
              <select value={account} onChange={(e) => setAccount(e.target.value)} aria-label="Filter jobs by account">
                <option value="">All accounts</option>
                {accounts.map((a) => (
                  <option key={a.id} value={a.id}>
                    {a.name}
                  </option>
                ))}
              </select>
            ) : null}
          </div>
        ) : null}
      </div>
      {shown.length === 0 ? (
        <div className="ui-card sv-job">
          <p className="muted">{provisions.length === 0 ? "No jobs yet. Choose a provider to add servers." : filter === "open" ? "No jobs need attention." : "No jobs for this account."}</p>
        </div>
      ) : null}
      {shown.length ? (
        <ul className="sv-jobs" aria-label="Provisioning jobs">
          {shown.slice(0, limit).map((p) => (
            <JobItem key={p.id} p={p} account={accounts.find((a) => a.id === p.account_id)} labels={labels} edit={edit} reload={reload} />
          ))}
        </ul>
      ) : null}
      {shown.length > limit ? (
        <div>
          <button type="button" onClick={() => setLimit((l) => l + 50)}>
            Show more ({shown.length - limit} left)
          </button>
        </div>
      ) : null}
    </section>
  );
}

type RunFn = (label: string, fn: () => Promise<unknown>) => Promise<void>;

function JobItem({ p, account, labels, edit, reload }: { p: CloudProvision; account?: CloudAccount | undefined; labels: Labels; edit: boolean; reload: () => void }) {
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState("");
  const run: RunFn = async (label, fn) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      setNote(label);
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
    reload();
  };
  const t = terms(p.provider);
  const blocker = retryBlocker(p);
  const awaiting = p.servers.filter(needsApproval);
  const approve = (list: CloudServer[]) =>
    run(`Approved ${list.length} server${list.length === 1 ? "" : "s"}`, async () => {
      const nodes = await Promise.all(list.map((s) => api.node(s.node_id!)));
      const res = await api.fleetAction(
        "approve",
        nodes.map((n, i) => ({ id: n.id, revision: n.revision, fingerprint: list[i]!.fingerprint! })),
      );
      if (res.failed) throw new Error(res.items.find((it) => !it.ok)?.error?.message ?? `${res.failed} approvals failed`);
    });
  const heldApproved = p.servers.filter((s) => s.membership === "approved" && s.delivery === "held").length;
  const heldHref = inventoryLink({ delivery: "held", membership: "approved" });
  const titleId = `job-${p.id}`;

  return (
    <li className="ui-card sv-job" aria-labelledby={titleId}>
      <div className="sv-job-head">
        <b id={titleId}>
          {p.quantity} × {p.size} · {providerLabel(p.provider)} · {p.region}
        </b>
        <StatusBadge tone={provisionTone(p.state)}>{provisionStateText[p.state]}</StatusBadge>
      </div>
      <p className="muted">
        {account?.name ?? "Removed account"} · {t.image} {p.image} · {t.network} {p.network} · {p.disk_gib} GiB · {money(p.estimate.monthly_usd_micros, p.estimate.currency)}/mo
      </p>
      <p className="muted small">
        {p.placement?.site_id ? labels.siteName(p.placement.site_id) : "No site"}
        {p.placement?.group_ids?.length ? ` · ${p.placement.group_ids.map(labels.groupName).join(", ")}` : ""} ·{" "}
        {p.shares?.length ? p.shares.map((s) => `${labels.shareName(s.share_id)} → ${s.path} (${roleText[s.role]})`).join("; ") : "No share"} · roles {p.roles.join(", ")} ·
        attempt {p.attempts} of {p.max_attempts}
        {p.step ? ` · ${p.step}` : ""} · started {when(p.created_at)}
      </p>
      {p.error ? <p className="bad-text">{p.error}</p> : null}
      {p.cleanup ? (
        <p className={`small ${p.cleanup === "failed" ? "bad-text" : "muted"}`}>
          Cleanup {p.cleanup === "pending" ? "is deleting instances that are not kept…" : p.cleanup === "done" ? "finished" : "failed; it is retried automatically"}
        </p>
      ) : null}
      <ul className="sv-job-servers" aria-label={`Servers of ${p.quantity} × ${p.size} in ${p.region}`}>
        {p.servers.map((sv) => (
          <ServerItem key={sv.index} p={p} sv={sv} edit={edit} busy={busy} run={run} approve={approve} />
        ))}
      </ul>
      {heldApproved ? (
        <p className="notice small">
          {heldApproved} approved server{heldApproved === 1 ? " has" : "s have"} delivery disabled: {heldApproved === 1 ? "it does" : "they do"} not serve traffic until released.{" "}
          <a href={heldHref} onClick={linkHandler(heldHref)}>
            Review held servers
          </a>
        </p>
      ) : null}
      <InlineError error={error} />
      {note ? (
        <p className="visually-hidden" role="status">
          {note}
        </p>
      ) : null}
      {edit && (awaiting.length > 1 || canCancel(p) || p.state === "failed" || p.state === "canceled") ? (
        <div className="actions">
          {p.state === "failed" || p.state === "canceled" ? (
            <button
              type="button"
              className="primary"
              disabled={busy || !!blocker || account?.status !== "connected"}
              aria-describedby={`retry-${p.id}`}
              onClick={() => void run("Retry queued", () => cloud.retry(p))}
            >
              Retry
            </button>
          ) : null}
          {awaiting.length > 1 ? (
            <ConfirmButton
              label={`Approve all ${awaiting.length}`}
              className="primary"
              name={`Approve all ${awaiting.length} servers of this provision`}
              confirmLabel="Approve identities"
              message={`Approve ${awaiting.length} servers with the fingerprints shown? Delivery stays disabled.`}
              disabled={busy}
              onConfirm={() => void approve(awaiting)}
            />
          ) : null}
          {canCancel(p) ? (
            <ConfirmButton
              label="Cancel"
              name={`Cancel provision ${p.quantity} × ${p.size} in ${p.region}`}
              confirmLabel="Cancel provisioning"
              message="Servers whose node is not approved are deleted by the cleanup job; approved servers are kept."
              disabled={busy}
              onConfirm={() => void run("Provision canceled", () => cloud.cancel(p))}
            />
          ) : null}
        </div>
      ) : null}
      {edit && (p.state === "failed" || p.state === "canceled") ? (
        <p id={`retry-${p.id}`} className="muted small">
          {blocker || (account?.status !== "connected" ? `Retry needs ${account?.name ?? "the account"} connected.` : "Retry recreates deleted servers with new instances; enrolled servers are kept.")}
        </p>
      ) : null}
    </li>
  );
}

function ServerItem({
  p,
  sv,
  edit,
  busy,
  run,
  approve,
}: {
  p: CloudProvision;
  sv: CloudServer;
  edit: boolean;
  busy: boolean;
  run: RunFn;
  approve: (list: CloudServer[]) => Promise<void>;
}) {
  const prog = serverProgress(sv);
  const [drain, setDrain] = useState<"draining" | "active" | null>(null);
  const managed = sv.membership === "approved" && !!sv.node_id && sv.state !== "deleted" && sv.state !== "deleting";
  const setDelivery = (to: "draining" | "active") =>
    run(to === "active" ? `${sv.name} released for delivery` : `${sv.name} draining`, async () => {
      const n = await api.node(sv.node_id!);
      await api.setDelivery(n.id, n.revision, to);
    });
  return (
    <li className="sv-job-server">
      <div className="sv-job-head">
        <div>
          {sv.node_id ? (
            <a href={nodePath(sv.node_id)} onClick={linkHandler(nodePath(sv.node_id))}>
              <b>{sv.name}</b>
            </a>
          ) : (
            <b>{sv.name}</b>
          )}{" "}
          <span className="muted small">
            {sv.instance_id ?? "no instance"}
            {sv.address ? ` · ${sv.address}` : ""}
            {sv.generation ? ` · recreated ${sv.generation}×` : ""}
          </span>
        </div>
        <span className="sv-row-side">
          <StatusBadge tone={serverTone(sv.state)}>{serverStateText[sv.state]}</StatusBadge>
          {sv.delivery && sv.node_id && sv.state !== "deleted" ? (
            <StatusBadge tone={sv.delivery === "active" ? "good" : sv.delivery === "draining" ? "warn" : "muted"}>
              {sv.delivery === "held" ? "Delivery held" : sv.delivery === "active" ? "Serving" : "Draining"}
            </StatusBadge>
          ) : null}
        </span>
      </div>
      {sv.state !== "deleted" && sv.state !== "deleting" ? (
        <ol className="progress-steps" aria-label={`Progress of ${sv.name}`}>
          {SERVER_STEPS.map((label, i) => {
            const st = i < prog.done ? "done" : i === prog.done ? (prog.failed ? "failed" : prog.ended ? "todo" : "current") : "todo";
            return (
              <li key={label} className={`ps-${st}`} aria-current={st === "current" ? "step" : undefined}>
                <span className="visually-hidden">{st === "done" ? "Done: " : st === "failed" ? "Failed: " : st === "current" ? "In progress: " : "Not yet: "}</span>
                {label}
              </li>
            );
          })}
        </ol>
      ) : null}
      {sv.fingerprint && sv.state !== "deleted" && sv.membership !== "approved" ? (
        <p className="small">
          Fingerprint <code className="fp">{sv.fingerprint}</code>
        </p>
      ) : null}
      {sv.setup === "failed" ? <p className="bad-text small">Placement or shares not applied: {sv.setup_error}. Fix it on the server page.</p> : null}
      {sv.error ? <p className={`small ${sv.state === "failed" ? "bad-text" : "muted"}`}>{sv.error}</p> : null}
      {edit && (needsApproval(sv) || canRemoveServer(p, sv) || managed) ? (
        <div className="actions">
          {needsApproval(sv) ? (
            <ConfirmButton
              label="Approve…"
              className="primary"
              name={`Approve ${sv.name}`}
              confirmLabel="Approve identity"
              message={
                <>
                  Fingerprint must match what {sv.name} reported: <code className="fp">{sv.fingerprint}</code>. Delivery stays disabled.
                </>
              }
              disabled={busy}
              onConfirm={() => void approve([sv])}
            />
          ) : null}
          {managed && sv.delivery === "active" ? (
            <button type="button" disabled={busy} onClick={() => setDrain("draining")}>
              Drain
            </button>
          ) : null}
          {managed && sv.delivery && sv.delivery !== "active" ? (
            <button type="button" disabled={busy} onClick={() => setDrain("active")}>
              {sv.delivery === "draining" ? "Resume" : "Release for delivery"}
            </button>
          ) : null}
          {canRemoveServer(p, sv) ? (
            <ConfirmButton
              label="Remove server"
              name={`Remove ${sv.name}`}
              message={`Deletes the instance at the provider${sv.membership === "pending" ? " and rejects its pending node" : ""}.`}
              disabled={busy}
              onConfirm={() => void run(`${sv.name} removal queued`, () => cloud.removeServer(p, sv.index))}
            />
          ) : null}
        </div>
      ) : null}
      {drain !== null ? (
      <ReviewDialog
        open
        title={drain === "active" ? `Release ${sv.name} for delivery` : `Drain ${sv.name}`}
        changes={[{ label: "Delivery", before: sv.delivery === "active" ? "Serving" : sv.delivery === "draining" ? "Draining" : "Delivery held", after: drain === "active" ? "Serving" : "Draining" }]}
        impact={
          drain === "active"
            ? "Allow traffic where readiness checks pass: services that target this server may use it."
            : "Stop serving traffic. Share sync and the instance cost continue."
        }
        confirmLabel={drain === "active" ? "Release for delivery" : "Drain server"}
        busy={busy}
        onConfirm={() => {
          const to = drain;
          setDrain(null);
          if (to) void setDelivery(to);
        }}
        onClose={() => setDrain(null)}
      />
      ) : null}
    </li>
  );
}
