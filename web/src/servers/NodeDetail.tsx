// One server: identity, live health, delivery and maintenance controls,
// site/group placement, share memberships and the services that select it.

import { useCallback, useEffect, useState, type FormEvent, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type { NodeHealth, NodeIdentity, NodeServicePlacement, Session, ShareMember, TargetState } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { PageHeading } from "../pages";
import { linkHandler } from "../router";
import { Field, InlineError, toApiError } from "../setup";
import { canEdit, ConfirmButton, ConnLabel, DeliveryBadge, inventoryLink, MembershipBadge, normFingerprint, SERVERS, usePoll, when, type Labels } from "./common";
import { can } from "../access";
import { auditHref, newNodeRuleHref, nodeAlertsHref } from "../ops/model";
import { serviceHref } from "../delivery/serviceModel";
import { AgentSettingsPanel } from "./AgentSettings";
import { NodeActionsPanel } from "../ops/NodeActions";

/** Peer links, alerts, audit history and a prefilled automation rule for this server (cards 36, 38). */
function RelatedLinks({ id, session }: { id: string; session: Session }) {
  const links: [string, string][] = [
    ["Peer links", `/network?node=${encodeURIComponent(id)}#links`],
    ["Open alerts", nodeAlertsHref(id)],
  ];
  if (can(session, "audit.read")) links.push(["Audit history", auditHref("node", id)]);
  if (canEdit(session)) links.push(["New automation rule", newNodeRuleHref(id)]);
  return (
    <ul className="quick" aria-label="Related to this server">
      {links.map(([label, href]) => (
        <li key={label}>
          <a href={href} onClick={linkHandler(href)}>
            {label}
          </a>
        </li>
      ))}
    </ul>
  );
}

const targetText: Record<TargetState, string> = {
  serving: "Serving",
  excluded: "Excluded",
  not_edge: "Not an edge",
  not_approved: "Not approved",
  no_member: "No share membership",
  held: "Delivery held",
  draining: "Draining",
  maintenance: "Maintenance",
  folder_unavailable: "Folder unavailable",
};

interface Detail {
  node: NodeIdentity & { peer_address?: string };
  health: NodeHealth;
  shares: ShareMember[];
  services: NodeServicePlacement[];
}

export function NodeDetail({
  id,
  from,
  session,
  labels,
  headingRef,
}: {
  id: string;
  from: string;
  session: Session;
  labels: Labels;
  headingRef: Ref<HTMLHeadingElement>;
}) {
  const edit = canEdit(session);
  const [d, setD] = useState<Detail | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(false);

  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const [node, health, shares, services] = await Promise.all([
          api.node(id, signal),
          api.nodeHealth(id, signal),
          api.nodeShares(id, signal),
          api.nodeServices(id, signal),
        ]);
        if (signal?.aborted) return;
        setD({ node, health, shares, services });
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [id],
  );
  useEffect(() => {
    const ctl = new AbortController();
    setD(null);
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), 10_000, !busy);

  // Inventory filters come back only as a query string (never a URL).
  const back = `${SERVERS}${from.startsWith("?") ? from : ""}#inventory`;
  const run = async (what: string, fn: () => Promise<unknown>) => {
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      await fn();
      setNotice(what);
      await load();
    } catch (e) {
      setOpError(toApiError(e));
      if (toApiError(e).code === "revision_mismatch") await load();
    } finally {
      setBusy(false);
    }
  };

  const title = d?.node.name ?? "Server";
  return (
    <>
      <p className="crumbs">
        <a href={back} onClick={linkHandler(back)}>
          ← Server inventory
        </a>
      </p>
      <PageHeading ref={headingRef} title={title} summary={d ? `${d.node.hostname} · ${d.node.id}` : undefined} />
      {error && !d ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!d && !error ? <Loading label="Loading server" /> : null}
      {d ? (
        <div className="stack wide">
          <div className="badges big">
            <MembershipBadge m={d.node.membership} />
            <DeliveryBadge d={d.node.delivery} membership={d.node.membership} />
            {d.node.maintenance ? <span className="badge badge-warn">Maintenance</span> : null}
            <ConnLabel c={d.health.connectivity} at={d.health.last_heartbeat_at} />
            {d.health.eligible ? <span className="badge badge-good">Eligible for lookups</span> : null}
          </div>
          <RelatedLinks id={d.node.id} session={session} />
          {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
          {notice ? (
            <p className="ok-line" role="status">
              {notice}
            </p>
          ) : null}
          <InlineError error={opError} />
          <div className="grid">
            {edit ? <Actions d={d} busy={busy} run={run} /> : null}
            <Identity d={d} />
            <Health h={d.health} />
            <Placement d={d} labels={labels} edit={edit} busy={busy} run={run} />
            <AgentSettingsPanel
              kind="nodes"
              id={d.node.id}
              name={d.node.name}
              edit={edit && d.node.membership !== "revoked" && d.node.membership !== "decommissioned"}
              version={`${d.node.revision}:${d.health.desired_revision}:${d.health.applied_revision}:${d.health.connectivity}`}
            />
            <Shares d={d} labels={labels} />
            <Services d={d} labels={labels} />
            <NodeActionsPanel nodeId={d.node.id} />
          </div>
        </div>
      ) : null}
    </>
  );
}

type Run = (what: string, fn: () => Promise<unknown>) => Promise<void>;

function Actions({ d, busy, run }: { d: Detail; busy: boolean; run: Run }) {
  const n = d.node;
  const [fp, setFp] = useState("");
  const [reason, setReason] = useState("");
  const live = n.membership !== "revoked" && n.membership !== "decommissioned";
  const fpOk = fp !== "" && normFingerprint(fp) === normFingerprint(n.fingerprint);
  const approve = (e: FormEvent) => {
    e.preventDefault();
    if (fpOk) void run("Approved. Delivery stays held until you release it.", () => api.approveNode(n.id, n.revision, n.fingerprint));
  };
  const r = reason.trim() || undefined;
  return (
    <section className="panel stack" aria-labelledby="actions-h">
      <h2 id="actions-h">Actions</h2>
      {n.membership === "pending" ? (
        <form className="stack" onSubmit={approve}>
          <p className="muted">Approve only if this key fingerprint equals the one the server printed.</p>
          <code className="fp">{n.fingerprint}</code>
          <Field
            label="Fingerprint printed on the server"
            hint="From meridian enroll or meridian identity on that host."
            error={fp !== "" && !fpOk ? "Does not match the enrolled key. Do not approve; reject it and investigate." : undefined}
          >
            {(p) => <input {...p} className="mono" value={fp} onChange={(e) => setFp(e.target.value)} spellCheck={false} autoComplete="off" />}
          </Field>
          <div className="actions">
            <button type="submit" className="primary" disabled={busy || !fpOk}>
              Approve server
            </button>
          </div>
        </form>
      ) : null}
      {live ? (
        <>
          <Field label="Reason (optional, audited)">{(p) => <input {...p} value={reason} maxLength={256} onChange={(e) => setReason(e.target.value)} />}</Field>
          <div className="actions">
            {n.membership === "approved" && n.delivery !== "active" ? (
              <button type="button" className="primary" disabled={busy} onClick={() => run("Released for delivery.", () => api.setDelivery(n.id, n.revision, "active", r))}>
                Release for delivery
              </button>
            ) : null}
            {n.delivery === "active" ? (
              <button type="button" disabled={busy} onClick={() => run("Draining: lookups stop selecting this server.", () => api.setDelivery(n.id, n.revision, "draining", r))}>
                Drain
              </button>
            ) : null}
            {n.delivery !== "held" ? (
              <button type="button" disabled={busy} onClick={() => run("Delivery held.", () => api.setDelivery(n.id, n.revision, "held", r))}>
                Hold delivery
              </button>
            ) : null}
            <button
              type="button"
              disabled={busy}
              onClick={() => run(n.maintenance ? "Maintenance ended." : "Maintenance started.", () => api.setMaintenance(n.id, n.revision, !n.maintenance, r))}
            >
              {n.maintenance ? "End maintenance" : "Start maintenance"}
            </button>
          </div>
          {n.delivery === "draining" ? (
            <p className="muted small">{d.health.drained ? "Drained: no requests in flight. Safe to hold." : `${d.health.in_flight} requests in flight.`}</p>
          ) : null}
        </>
      ) : null}
      <div className="actions danger-zone">
        {live ? (
          <ConfirmButton
            label={n.membership === "pending" ? "Reject enrollment" : "Revoke"}
            message="Certificates stop working and this key can never enroll again."
            disabled={busy}
            onConfirm={() =>
              void run(n.membership === "pending" ? "Enrollment rejected." : "Membership revoked.", () => api.revokeNode(n.id, n.revision))
            }
          />
        ) : null}
        {n.membership !== "decommissioned" ? (
          <ConfirmButton
            label="Decommission"
            message="Permanent: certificates revoked, key retired, share memberships deleted."
            disabled={busy || n.delivery !== "held"}
            describedBy="decom-hint"
            onConfirm={() => void run("Decommissioned. The server can never enroll again with this key.", () => api.decommissionNode(n.id, n.revision))}
          />
        ) : null}
      </div>
      {n.membership !== "decommissioned" ? (
        <p id="decom-hint" className="muted small">
          {n.delivery === "held" ? "Decommissioning is permanent; files stay on the server." : "Drain and hold delivery before decommissioning."}
        </p>
      ) : null}
    </section>
  );
}

function Identity({ d }: { d: Detail }) {
  const n = d.node;
  const rows: [string, string][] = [
    ["Node ID", n.id],
    ["Hostname", n.hostname],
    ["Platform", `${n.platform.os}/${n.platform.arch}`],
    ["Roles", n.roles.join(", ")],
    ["Version", n.version || "—"],
    ["Enrolled", when(n.enrolled_at)],
    ["Peer address", n.peer_address || "—"],
    ["Revision", String(n.revision)],
  ];
  return (
    <section className="panel" aria-labelledby="identity-h">
      <h2 id="identity-h">Identity</h2>
      <dl className="kv">
        {rows.map(([k, v]) => (
          <div key={k}>
            <dt>{k}</dt>
            <dd className={k === "Node ID" || k === "Peer address" ? "mono" : undefined}>{v}</dd>
          </div>
        ))}
        <div>
          <dt>Fingerprint</dt>
          <dd className="fp">{n.fingerprint}</dd>
        </div>
      </dl>
    </section>
  );
}

function Health({ h }: { h: NodeHealth }) {
  return (
    <section className="panel" aria-labelledby="health-h">
      <h2 id="health-h">Health</h2>
      <dl className="kv">
        <div>
          <dt>Control</dt>
          <dd>
            <ConnLabel c={h.connectivity} at={h.last_heartbeat_at} />
          </dd>
        </div>
        <div>
          <dt>Status</dt>
          <dd>{h.status ?? "—"}</dd>
        </div>
        <div>
          <dt>Config</dt>
          <dd>
            {h.membership !== "approved"
              ? "Not delivered until approved"
              : h.in_sync
                ? "In sync"
                : `Applied r${h.applied_revision} of r${h.desired_revision}`}
            {h.apply_error ? <span className="bad-text"> · rejected: {h.apply_error}</span> : null}
          </dd>
        </div>
        <div>
          <dt>Agent started</dt>
          <dd>{when(h.agent_started_at)}</dd>
        </div>
        <div>
          <dt>In flight</dt>
          <dd>{h.in_flight}</dd>
        </div>
      </dl>
      {h.checks?.length ? (
        <ul className="checks" aria-label="Health checks">
          {h.checks.map((c) => (
            <li key={c.name}>
              <span className={`dot dot-${c.status === "ok" ? "ok" : c.status === "degraded" ? "degraded" : "offline"}`} aria-hidden="true" />
              <strong>{c.name}</strong> {c.status}
              {c.message ? <span className="muted"> · {c.message}</span> : null}
            </li>
          ))}
        </ul>
      ) : null}
    </section>
  );
}

function Placement({ d, labels, edit, busy, run }: { d: Detail; labels: Labels; edit: boolean; busy: boolean; run: Run }) {
  const n = d.node;
  const groups = n.group_ids ?? [];
  const [add, setAdd] = useState("");
  const live = n.membership !== "revoked" && n.membership !== "decommissioned";
  const can = edit && live;
  const setSite = (site: string) => void run("Site changed.", () => api.setAssignment(n.id, n.revision, site, groups));
  const siteOptions = [{ value: "", label: "No site" }, ...labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id }))];
  const groupOptions = labels.groups.filter((g) => !groups.includes(g.id)).map((g) => ({ value: g.id, label: g.name, hint: g.id }));
  return (
    <section className="panel stack" aria-labelledby="placement-h">
      <h2 id="placement-h">Site and groups</h2>
      {can ? (
        <Field label="Site">{(p) => <Combobox id={p.id} value={n.site_id ?? ""} options={siteOptions} onChange={setSite} disabled={busy} />}</Field>
      ) : (
        <p>
          Site:{" "}
          {n.site_id ? (
            <a href={inventoryLink({ site: n.site_id })} onClick={linkHandler(inventoryLink({ site: n.site_id }))}>
              {labels.siteName(n.site_id)}
            </a>
          ) : (
            "none"
          )}
        </p>
      )}
      <div>
        <p className="label-like">Groups</p>
        {groups.length ? (
          <ul className="chips chips-edit" aria-label="Groups">
            {groups.map((g) => (
              <li key={g}>
                <a href={inventoryLink({ group: g })} onClick={linkHandler(inventoryLink({ group: g }))}>
                  {labels.groupName(g)}
                </a>
                {can ? (
                  <button
                    type="button"
                    className="chip-x"
                    aria-label={`Remove from ${labels.groupName(g)}`}
                    disabled={busy}
                    onClick={() => run("Group removed.", () => api.setAssignment(n.id, n.revision, n.site_id ?? "", groups.filter((x) => x !== g)))}
                  >
                    ×
                  </button>
                ) : null}
              </li>
            ))}
          </ul>
        ) : (
          <p className="muted">No groups.</p>
        )}
      </div>
      {can && groupOptions.length ? (
        <div className="form-row">
          <Field label="Add to group">{(p) => <Combobox id={p.id} value={add} options={groupOptions} onChange={setAdd} placeholder="Search groups" />}</Field>
          <button
            type="button"
            disabled={busy || !add}
            onClick={() =>
              run("Group added.", async () => {
                await api.setAssignment(n.id, n.revision, n.site_id ?? "", [...groups, add]);
                setAdd("");
              })
            }
          >
            Add
          </button>
        </div>
      ) : null}
    </section>
  );
}

function Shares({ d, labels }: { d: Detail; labels: Labels }) {
  return (
    <section className="panel" aria-labelledby="shares-h">
      <h2 id="shares-h">Shares ({d.shares.length})</h2>
      {d.shares.length === 0 ? (
        <Empty title="No share memberships">Replication is configured per share; this server stores none yet.</Empty>
      ) : (
        <ul className="link-list">
          {d.shares.map((m) => (
            <li key={m.share_id}>
              <a href={`/shares/${encodeURIComponent(m.share_id)}`} onClick={linkHandler(`/shares/${encodeURIComponent(m.share_id)}`)}>
                {labels.shareName(m.share_id)}
              </a>{" "}
              <span className="muted small">
                {m.role.replace("_", " ")} · <span className="mono">{m.path}</span> · {m.paused ? "paused" : (m.status?.state ?? "pending")}
              </span>
              {m.status?.message ? <div className="muted small">{m.status.message}</div> : null}
              <div className="small">
                <a href={inventoryLink({ share: m.share_id })} onClick={linkHandler(inventoryLink({ share: m.share_id }))}>
                  Other servers with this share
                </a>
              </div>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function Services({ d, labels }: { d: Detail; labels: Labels }) {
  return (
    <section className="panel" aria-labelledby="services-h">
      <h2 id="services-h">Published services ({d.services.length})</h2>
      {d.services.length === 0 ? (
        <Empty title="No service selects this server">Publication is explicit: a service must target its site, a group or the server itself.</Empty>
      ) : (
        <ul className="link-list">
          {d.services.map((s) => (
            <li key={s.service_id}>
              <a href={serviceHref(s.service_id)} onClick={linkHandler(serviceHref(s.service_id))}>
                {s.service_name}
              </a>{" "}
              <span className={`badge badge-${s.state === "serving" ? "good" : s.delivered ? "warn" : "muted"}`}>{targetText[s.state]}</span>
              <div className="muted small">
                {s.domains.join(", ")}
                {s.path_prefix} · from {labels.shareName(s.share_id)}
                {s.path ? <span className="mono"> ({s.path})</span> : null}
              </div>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}
