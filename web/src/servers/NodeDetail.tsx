// One server (v25 layout): header with status and the next action, then
// full-width cards for the management connection and CDN delivery, a
// two-column row (site, usage and identity beside agent settings), share
// memberships with their catch-up (PG7) and automation actions. Every
// state change is reviewed in a dialog first and is checked against the
// revision that was shown.

import { useCallback, useEffect, useState, type FormEvent, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type { EnrollmentDirection, NodeHealth, NodeIdentity, NodeServicePlacement, Session, ShareMember, TargetState } from "../api/types";
import { can } from "../access";
import { Combobox } from "../components/Combobox";
import { ErrorState, Loading } from "../components/States";
import { delivery, type ZoneRoute } from "../delivery/api";
import { serviceHref } from "../delivery/serviceModel";
import { renamedHosts } from "../delivery/zoneDns";
import { net, type NodePoint } from "../network/api";
import { NodeActionsPanel } from "../ops/NodeActions";
import { auditHref, newNodeRuleHref, nodeAlertsHref } from "../ops/model";
import { linkHandler } from "../router";
import { Field, InlineError, toApiError } from "../setup";
import { NodeCatchup } from "../shares/Catchup";
import { roleText } from "../shares/model";
import { Card, DataTable, Dialog, Meter, PageHeader, ReviewDialog, StatusBadge, type Column, type ReviewChange, type Tone } from "../ui";
import { AgentSettingsPanel } from "./AgentSettings";
import { NodeSettingsPanel } from "./NodeSettings";
import { ago, canEdit, inventoryLink, NodeStatusBadges, nodeStatus, normFingerprint, SERVERS, usePoll, when, type Labels } from "./common";
import { osName } from "./Inventory";
import { Pairs, usageTone } from "./parts";
import { NodeReachPanel } from "./Reach";

const targetText: Record<TargetState, string> = {
  serving: "Serving",
  excluded: "Excluded",
  not_edge: "Not an edge",
  not_approved: "Not approved",
  no_member: "Missing share membership",
  held: "Delivery held",
  draining: "Draining",
  maintenance: "Maintenance",
  folder_unavailable: "Folder unavailable",
};

const roleName: Record<string, string> = { controller: "Controller", agent: "Agent", edge: "Edge", lookup: "Lookup" };
const deliveryText = { held: "Delivery held", active: "Serving", draining: "Draining" } as const;

/** Latest host gauges; cpu and memory arrive only from agents that report them. */
type Gauges = NodePoint & { cpu_ratio?: number; mem_ratio?: number };

/** How the server joined, when a record of it still exists. */
export type Origin = { how: "incoming" } | { how: "outgoing"; transport: string } | null;

interface Detail {
  node: NodeIdentity & { peer_address?: string };
  health: NodeHealth;
  shares: ShareMember[];
  services: NodeServicePlacement[];
}

type Act = "release" | "drain" | "hold" | "maintenance" | "revoke" | "decommission";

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
  const [gauges, setGauges] = useState<Gauges | null>(null);
  const [origin, setOrigin] = useState<Origin>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(false);
  const [act, setAct] = useState<Act | null>(null);
  const [renaming, setRenaming] = useState(false);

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
      // Usage is optional: a server that reports no telemetry just shows none.
      net.node(id, "1h", signal).then(
        (t) => {
          if (signal?.aborted) return;
          const last = [...t.points].reverse().find((p) => !p.missing);
          setGauges(last ?? null);
        },
        () => undefined,
      );
    },
    [id],
  );
  useEffect(() => {
    const ctl = new AbortController();
    setD(null);
    setGauges(null);
    setOrigin(null);
    void load(ctl.signal);
    // Which way it enrolled. The node record says it (enrollment_direction);
    // the remote-enrollment job adds the transport while it exists. An
    // invitation alone does not mean incoming: the controller also issues
    // one when it dials a server's control listener (card PD6).
    Promise.all([api.remoteEnrollments(ctl.signal).catch(() => []), api.invitations(ctl.signal).catch(() => [])]).then(([jobs, invs]) => {
      if (ctl.signal.aborted) return;
      const job = jobs.find((j) => j.node_id === id);
      if (job) setOrigin({ how: "outgoing", transport: job.transport });
      else if (invs.some((i) => i.node_id === id)) setOrigin({ how: "incoming" });
    });
    return () => ctl.abort();
  }, [load, id]);
  usePoll(() => void load(), 10_000, !busy && act === null && !renaming);

  // Inventory filters come back only as a query string (never a URL).
  const back = `${SERVERS}${from.startsWith("?") ? from : ""}#inventory`;
  const run = async (what: string, fn: () => Promise<unknown>) => {
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      await fn();
      setNotice(what);
      setAct(null);
      await load();
    } catch (e) {
      setOpError(toApiError(e));
      if (toApiError(e).code === "revision_mismatch") await load();
    } finally {
      setBusy(false);
    }
  };
  const open = (a: Act) => {
    setOpError(null);
    setAct(a);
  };

  const n = d?.node;
  const live = !!n && n.membership !== "revoked" && n.membership !== "decommissioned";
  return (
    <>
      <PageHeader
        ref={headingRef}
        title={n?.name ?? "Server"}
        back={{ to: back, label: "Servers" }}
        summary={n && n.hostname !== n.name ? n.hostname : undefined}
        actions={
          n && edit && live ? (
            <>
              <button type="button" disabled={busy} onClick={() => setRenaming(true)}>
                Rename
              </button>
              {n.membership === "approved" && n.delivery !== "active" ? (
                <button type="button" className="primary" disabled={busy} onClick={() => open("release")}>
                  Release for delivery
                </button>
              ) : null}
              {n.delivery === "active" ? (
                <button type="button" disabled={busy} onClick={() => open("drain")}>
                  Drain
                </button>
              ) : null}
              <button type="button" className="danger" disabled={busy} onClick={() => open("revoke")}>
                {n.membership === "pending" ? "Reject" : "Revoke"}
              </button>
            </>
          ) : undefined
        }
      />
      {error && !d ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!d && !error ? <Loading label="Loading server" /> : null}
      {d && n ? (
        <div className="sv-page">
          <p className="sv-headline">
            <NodeStatusBadges n={n} h={d.health} />
            {n.membership === "approved" && nodeStatus(n, d.health).extra?.label !== deliveryText[n.delivery] ? (
              <StatusBadge tone={n.delivery === "active" ? "good" : n.delivery === "draining" ? "warn" : "muted"}>{deliveryText[n.delivery]}</StatusBadge>
            ) : null}
            {d.health.eligible ? <StatusBadge tone="good">Eligible for lookups</StatusBadge> : null}
            {n.roles.map((r) => (
              <StatusBadge key={r}>{roleName[r] ?? r}</StatusBadge>
            ))}
          </p>
          {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
          {notice ? (
            <p className="ok-line" role="status">
              {notice}
            </p>
          ) : null}
          {act === null ? <InlineError error={opError} /> : null}

          {n.membership === "pending" && edit ? <Approve n={n} busy={busy} run={run} /> : null}
          <Management d={d} origin={origin} session={session} />
          {n.membership !== "decommissioned" ? (
            <NodeReachPanel
              id={n.id}
              edit={edit && live}
              labels={labels}
              version={`${n.revision}:${d.health.connectivity}:${d.health.last_heartbeat_at ?? ""}`}
            />
          ) : null}
          <Delivery d={d} labels={labels} edit={edit && live} busy={busy} open={open} />
          <div className="sv-two">
            <SiteCard d={d} gauges={gauges} labels={labels} edit={edit && live} busy={busy} run={run} />
            <AgentSettingsPanel
              kind="nodes"
              id={n.id}
              name={n.name}
              edit={edit && live}
              version={`${n.revision}:${d.health.desired_revision}:${d.health.applied_revision}:${d.health.connectivity}`}
            />
          </div>
          <NodeSettingsPanel
            target={{ kind: "nodes", id: n.id }}
            title="Node settings"
            edit={edit && live}
            version={`${n.revision}:${d.health.desired_revision}:${d.health.applied_revision}:${d.health.connectivity}`}
          />
          <Shares d={d} labels={labels} />
          {d.shares.length ? <NodeCatchup nodeId={n.id} /> : null}
          <NodeActionsPanel nodeId={n.id} />
          {edit && n.membership !== "decommissioned" ? (
            <Card title="Retire server" level={3}>
              <p className="muted">
                {n.delivery === "held"
                  ? "Decommissioning is permanent: certificates are revoked, the key is retired and share memberships are deleted. Files stay on the server."
                  : "Drain and hold delivery before decommissioning."}
              </p>
              <div className="sv-card-foot">
                <button type="button" className="danger" disabled={busy || n.delivery !== "held"} onClick={() => open("decommission")}>
                  Decommission
                </button>
              </div>
            </Card>
          ) : null}
        </div>
      ) : null}
      {d && act ? <ActDialog act={act} d={d} busy={busy} error={opError} run={run} onClose={() => setAct(null)} /> : null}
      {d && renaming ? (
        <RenameDialog
          n={d.node}
          onClose={() => setRenaming(false)}
          onStale={() => void load()}
          onRenamed={(node) => {
            setRenaming(false);
            setOpError(null);
            setNotice(`Renamed to ${node.name}.`);
            void load();
          }}
        />
      ) : null}
    </>
  );
}

/**
 * Renames a server (PUT /api/v1/nodes/{id}/name, checked against the
 * revision shown). An edge's host name under each zone's edge domain is
 * derived from its name, so the dialog says which host names change first.
 */
function RenameDialog({ n, onRenamed, onStale, onClose }: { n: NodeIdentity; onRenamed: (node: NodeIdentity) => void; onStale: () => void; onClose: () => void }) {
  const [name, setName] = useState(n.name);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [zones, setZones] = useState<ZoneRoute[]>([]);
  const isEdge = n.roles.includes("edge");
  useEffect(() => {
    if (!isEdge) return;
    const ctl = new AbortController();
    // Without cluster.read on zones the warning is simply not shown.
    delivery.zones(ctl.signal).then((z) => !ctl.signal.aborted && setZones(z), () => undefined);
    return () => ctl.abort();
  }, [isEdge]);
  const next = name.trim();
  const hosts = renamedHosts(n, next, zones);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      onRenamed(await api.renameNode(n.id, n.revision, next));
    } catch (err) {
      const ae = toApiError(err);
      setError(ae);
      if (ae.code === "revision_mismatch") onStale();
    } finally {
      setBusy(false);
    }
  };
  // A clash with another server's name or edge label belongs to the field.
  const nameError = !error
    ? undefined
    : error.code === "already_exists"
      ? `Another server is already named “${next}” or uses that edge label. Choose a different name.`
      : error.field === "name"
        ? error.message
        : undefined;
  return (
    <Dialog
      open
      title={`Rename ${n.name}`}
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="submit" form="node-rename-form" className="primary" disabled={busy || !next || next === n.name}>
            {busy ? "Renaming…" : "Rename"}
          </button>
        </>
      }
    >
      <form id="node-rename-form" className="stack" onSubmit={(e) => void submit(e)} aria-label={`Rename ${n.name}`}>
        <Field label="Name" hint="1–128 characters on one line. No other server may have this name. The host name stays as the server reported it." error={nameError}>
          {(p) => (
            <input
              {...p}
              value={name}
              required
              maxLength={128}
              spellCheck={false}
              autoComplete="off"
              data-autofocus=""
              onChange={(e) => {
                setName(e.target.value);
                setError(null);
              }}
            />
          )}
        </Field>
      </form>
      {hosts.length ? (
        <div className="sv-rename-warn" role="status">
          <p className="tone-warn">This server is an edge that zones route to. Renaming it changes its edge host name:</p>
          <ul>
            {hosts.map((h) => (
              <li key={h.domain}>
                <span className="mono">{h.from || "no host name"}</span> → <span className="mono">{h.to || "no host name"}</span>
                <span className="muted small"> · {h.managed ? "Eridian updates the DNS record" : "update the DNS record yourself"}</span>
              </li>
            ))}
          </ul>
          <p className="muted small">Lookups redirect clients to the new name from their next snapshot; certificates must cover it.</p>
        </div>
      ) : null}
      {error && !nameError ? <InlineError error={error} /> : null}
    </Dialog>
  );
}
type Run = (what: string, fn: () => Promise<unknown>) => Promise<void>;

/** Reviews one state change: what it does, what it touches, an audited reason. */
function ActDialog({ act, d, busy, error, run, onClose }: { act: Act; d: Detail; busy: boolean; error: ApiError | null; run: Run; onClose: () => void }) {
  const n = d.node;
  const [reason, setReason] = useState("");
  const r = reason.trim() || undefined;
  const serving = d.services.filter((s) => s.state === "serving");
  const pending = n.membership === "pending";
  const spec: Record<Act, { title: string; confirm: string; danger?: boolean; text: string; reason: boolean; done: string; fn: () => Promise<unknown> }> = {
    release: {
      title: `Release ${n.name} for delivery`,
      confirm: "Release for delivery",
      text: "Lookups may select this server for every service that targets it and whose share it holds.",
      reason: true,
      done: "Released for delivery.",
      fn: () => api.setDelivery(n.id, n.revision, "active", r),
    },
    drain: {
      title: `Drain ${n.name}`,
      confirm: "Drain server",
      text: "New lookups stop selecting this server; requests in flight finish. Shares keep syncing.",
      reason: true,
      done: "Draining: lookups stop selecting this server.",
      fn: () => api.setDelivery(n.id, n.revision, "draining", r),
    },
    hold: {
      title: `Hold delivery on ${n.name}`,
      confirm: "Hold delivery",
      text: "The server stops serving at once and stays out of delivery until released. Shares keep syncing.",
      reason: true,
      done: "Delivery held.",
      fn: () => api.setDelivery(n.id, n.revision, "held", r),
    },
    maintenance: {
      title: n.maintenance ? `End maintenance on ${n.name}` : `Start maintenance on ${n.name}`,
      confirm: n.maintenance ? "End maintenance" : "Start maintenance",
      text: n.maintenance
        ? "The server returns to its delivery state and alerts resume."
        : "The server is taken out of delivery and its alerts are muted until maintenance ends.",
      reason: true,
      done: n.maintenance ? "Maintenance ended." : "Maintenance started.",
      fn: () => api.setMaintenance(n.id, n.revision, !n.maintenance, r),
    },
    revoke: {
      title: pending ? `Reject ${n.name}` : `Revoke ${n.name}`,
      confirm: pending ? "Reject enrollment" : "Revoke server",
      danger: true,
      text: "Its certificates stop working at once and this key can never enroll again. Rejoining needs a new enrollment and approval.",
      reason: false,
      done: pending ? "Enrollment rejected." : "Membership revoked.",
      fn: () => api.revokeNode(n.id, n.revision),
    },
    decommission: {
      title: `Decommission ${n.name}`,
      confirm: "Decommission",
      danger: true,
      text: "Permanent: certificates are revoked, the key is retired and share memberships are deleted. Files stay on the server.",
      reason: false,
      done: "Decommissioned. The server can never enroll again with this key.",
      fn: () => api.decommissionNode(n.id, n.revision),
    },
  };
  const s = spec[act];
  const stops = act === "drain" || act === "hold" || act === "revoke" || act === "decommission" || (act === "maintenance" && !n.maintenance);
  const membership = pending ? "Awaiting approval" : n.membership === "approved" ? "Approved" : n.membership === "revoked" ? "Revoked" : "Decommissioned";
  const change: Record<Act, ReviewChange> = {
    release: { label: "Delivery", before: deliveryText[n.delivery], after: "Serving" },
    drain: { label: "Delivery", before: deliveryText[n.delivery], after: "Draining" },
    hold: { label: "Delivery", before: deliveryText[n.delivery], after: "Delivery held" },
    maintenance: { label: "Maintenance", before: n.maintenance ? "On" : "Off", after: n.maintenance ? "Off" : "On" },
    revoke: { label: "Membership", before: membership, after: pending ? "Rejected" : "Revoked" },
    decommission: { label: "Membership", before: membership, after: "Decommissioned" },
  };
  return (
    <ReviewDialog
      open
      title={s.title}
      changes={[change[act]]}
      confirmLabel={s.confirm}
      danger={!!s.danger}
      busy={busy}
      error={error?.message}
      onConfirm={() => void run(s.done, s.fn)}
      onClose={onClose}
      impact={
        <div className="sv-form">
          <p>{s.text}</p>
          {stops && serving.length ? (
            <p>
              Serving now · {serving.length} service{serving.length === 1 ? "" : "s"}: {serving.slice(0, 6).map((x) => x.service_name).join(", ")}
              {serving.length > 6 ? ` and ${serving.length - 6} more` : ""}
            </p>
          ) : null}
          {(act === "revoke" || act === "decommission") && d.shares.length ? (
            <p>
              Share memberships · {d.shares.length}
              {act === "decommission" ? " (deleted)" : " (no longer synced)"}
            </p>
          ) : null}
          {s.reason ? (
            <Field label="Reason (optional, audited)">{(p) => <input {...p} value={reason} maxLength={256} onChange={(e) => setReason(e.target.value)} />}</Field>
          ) : null}
        </div>
      }
    />
  );
}

/** Identity approval: the operator repeats the fingerprint printed on the server. */
function Approve({ n, busy, run }: { n: Detail["node"]; busy: boolean; run: Run }) {
  const [fp, setFp] = useState("");
  const fpOk = fp !== "" && normFingerprint(fp) === normFingerprint(n.fingerprint);
  const approve = (e: FormEvent) => {
    e.preventDefault();
    if (fpOk) void run("Approved. Delivery stays held until you release it.", () => api.approveNode(n.id, n.revision, n.fingerprint));
  };
  return (
    <Card title="Verify server identity" actions={<StatusBadge tone="warn">Awaiting approval</StatusBadge>}>
      <form className="sv-form" onSubmit={approve}>
        <p className="muted">Approve only if this key fingerprint equals the one the server printed. Reject any mismatch.</p>
        <code className="sv-fp">{n.fingerprint}</code>
        <Field
          label="Fingerprint printed on the server"
          hint="From eridian enroll or eridian identity on that host."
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
    </Card>
  );
}

/**
 * How the server enrolled, from the node record first (card PD6): a
 * controller-dialed enrollment also issues an invitation, so the
 * invitation list alone cannot tell incoming from outgoing.
 */
export function enrolledHow(dir: EnrollmentDirection | undefined, origin: Origin): string {
  if (origin?.how === "outgoing") return `by Eridian over ${origin.transport === "agent" ? "the agent port" : origin.transport.toUpperCase()} (outgoing)`;
  if (dir === "outgoing") return "by Eridian over the server's control listener (outgoing)";
  if (dir === "cloud") return "by Eridian after cloud provisioning (outgoing)";
  if (dir === "incoming" || origin?.how === "incoming") return "with an invitation (incoming)";
  return "";
}

function Management({ d, origin, session }: { d: Detail; origin: Origin; session: Session }) {
  const n = d.node;
  const h = d.health;
  const st = nodeStatus(n, h).main;
  const links: [string, string][] = [
    ["Peer links", `/network?node=${encodeURIComponent(n.id)}#links`],
    ["Open alerts", nodeAlertsHref(n.id)],
  ];
  if (can(session, "audit.read")) links.push(["Audit history", auditHref("node", n.id)]);
  if (canEdit(session)) links.push(["New automation rule", newNodeRuleHref(n.id)]);
  const config =
    h.membership !== "approved" ? "Not delivered until approved" : h.in_sync ? `r${h.applied_revision} · in sync` : `r${h.applied_revision} of r${h.desired_revision}`;
  return (
    <Card title="Management connection" actions={<StatusBadge tone={st.tone}>{st.label}</StatusBadge>}>
      <p>
        Managed agent · {h.reach_mode === "controller_dials" ? "Eridian → server (the controller opens the connection)" : "Server → Eridian"}
        {enrolledHow(n.enrollment_direction, origin) ? <span className="muted"> · enrolled {enrolledHow(n.enrollment_direction, origin)}</span> : null}
      </p>
      <Pairs
        label="Management connection"
        rows={[
          ["Last heartbeat", h.last_heartbeat_at ? <span title={when(h.last_heartbeat_at)}>{ago(h.last_heartbeat_at)}</span> : "Never"],
          h.agent_started_at ? ["Agent started", when(h.agent_started_at)] : null,
          ["Configuration", h.apply_error ? <span className="bad-text">Rejected · {h.apply_error}</span> : config],
          n.peer_address ? ["Peer address", <span className="mono">{n.peer_address}</span>] : null,
          ["Enrolled", when(n.enrolled_at)],
        ]}
      />
      <nav className="sv-links" aria-label="Related to this server">
        {links.map(([label, href]) => (
          <a key={label} href={href} onClick={linkHandler(href)}>
            {label}
          </a>
        ))}
      </nav>
    </Card>
  );
}

function Delivery({ d, labels, edit, busy, open }: { d: Detail; labels: Labels; edit: boolean; busy: boolean; open: (a: Act) => void }) {
  const n = d.node;
  const tone = (s: NodeServicePlacement): Tone => (s.state === "serving" ? "good" : s.delivered ? "warn" : "muted");
  const manage = "/delivery#services";
  return (
    <Card
      title="CDN delivery"
      meta={`${d.services.length} service${d.services.length === 1 ? "" : "s"}`}
      actions={
        <>
          {edit && n.delivery !== "held" ? (
            <button type="button" disabled={busy} onClick={() => open("hold")}>
              Hold delivery
            </button>
          ) : null}
          {edit ? (
            <button type="button" disabled={busy} onClick={() => open("maintenance")}>
              {n.maintenance ? "End maintenance" : "Start maintenance"}
            </button>
          ) : null}
          <a className="button" href={manage} onClick={linkHandler(manage)}>
            Manage services
          </a>
        </>
      }
    >
      {n.delivery === "draining" ? (
        <p className="muted">{d.health.drained ? "Drained: no requests in flight. Safe to hold." : `${d.health.in_flight} requests in flight.`}</p>
      ) : null}
      {n.membership === "approved" && n.delivery === "held" ? <p className="muted">Delivery is disabled. Release the server to let eligible services use it.</p> : null}
      {d.services.length === 0 ? (
        <p className="muted">No service selects this server. Publication is explicit: a service must target its site, a group or the server itself.</p>
      ) : (
        <ul className="sv-list" aria-label="Services that select this server">
          {d.services.map((s) => (
            <li key={s.service_id} className="sv-row">
              <div className="sv-row-main">
                <a href={serviceHref(s.service_id)} onClick={linkHandler(serviceHref(s.service_id))}>
                  {s.domains.length ? `${s.domains[0]}${s.path_prefix}` : s.service_name}
                </a>
                <p className="muted">
                  {s.service_name}
                  {s.domains.length > 1 ? ` · +${s.domains.length - 1} domain${s.domains.length === 2 ? "" : "s"}` : ""} · {labels.shareName(s.share_id)} ·{" "}
                  {s.path ? <span className="mono">{s.path}</span> : "No folder"}
                </p>
              </div>
              <div className="sv-row-side">
                <StatusBadge tone={tone(s)}>{targetText[s.state]}</StatusBadge>
              </div>
            </li>
          ))}
        </ul>
      )}
    </Card>
  );
}

function SiteCard({ d, gauges, labels, edit, busy, run }: { d: Detail; gauges: Gauges | null; labels: Labels; edit: boolean; busy: boolean; run: Run }) {
  const n = d.node;
  const h = d.health;
  const groups = n.group_ids ?? [];
  const [add, setAdd] = useState("");
  const siteOptions = [{ value: "", label: "No site" }, ...labels.sites.map((s) => ({ value: s.id, label: s.name }))];
  const groupOptions = labels.groups.filter((g) => !groups.includes(g.id)).map((g) => ({ value: g.id, label: g.name }));
  const site = labels.sites.find((s) => s.id === n.site_id);
  const meters: [string, number][] = [];
  if (gauges) {
    if (typeof gauges.cpu_ratio === "number") meters.push(["CPU", gauges.cpu_ratio]);
    if (typeof gauges.mem_ratio === "number") meters.push(["RAM", gauges.mem_ratio]);
    if (gauges.disk_used_ratio > 0) meters.push(["Disk", gauges.disk_used_ratio]);
  }
  return (
    <Card title={site ? site.name : "No site"} meta={site?.description} level={2}>
      {meters.length ? (
        <div className="sv-meters" role="group" aria-label="Resource use">
          {meters.map(([label, ratio]) => (
            <Meter key={label} label={label} value={Math.round(100 * ratio)} max={100} display={`${Math.round(100 * ratio)}%`} {...(usageTone(ratio) ? { tone: usageTone(ratio)! } : {})} />
          ))}
        </div>
      ) : null}
      <Pairs
        label="Server identity"
        rows={[
          ["Agent", `${osName(n.platform.os)} ${n.platform.arch} · ${n.version || "version unknown"}`],
          ["Roles", n.roles.map((r) => roleName[r] ?? r).join(", ")],
          ["Hostname", n.hostname],
          ["Server ID", <span className="mono">{n.id}</span>],
          ["Fingerprint", <span className="mono">{n.fingerprint}</span>],
          h.status ? ["Health", h.status === "ok" ? "OK" : h.status === "degraded" ? "Degraded" : "Failing"] : null,
          n.delivery !== "held" ? ["Requests in flight", h.in_flight.toLocaleString()] : null,
        ]}
      />
      {h.checks?.length ? (
        <ul className="sv-checks" aria-label="Health checks">
          {h.checks.map((c) => (
            <li key={c.name}>
              <span className={`dot dot-${c.status === "ok" ? "ok" : c.status === "degraded" ? "degraded" : "offline"}`} aria-hidden="true" /> <strong>{c.name}</strong> {c.status}
              {c.message ? <span className="muted"> · {c.message}</span> : null}
            </li>
          ))}
        </ul>
      ) : null}

      <h3 className="sv-sub" id="placement-h">
        Site and groups
      </h3>
      <div className="sv-form">
      {edit ? (
        <Field label="Site">
          {(p) => (
            <Combobox id={p.id} value={n.site_id ?? ""} options={siteOptions} onChange={(v) => void run("Site changed.", () => api.setAssignment(n.id, n.revision, v, groups))} disabled={busy} />
          )}
        </Field>
      ) : null}
      {groups.length ? (
        <ul className="chips chips-edit" aria-label="Groups">
          {groups.map((g) => (
            <li key={g}>
              <a href={inventoryLink({ group: g })} onClick={linkHandler(inventoryLink({ group: g }))}>
                {labels.groupName(g)}
              </a>
              {edit ? (
                <button
                  type="button"
                  className="chip-x"
                  aria-label={`Remove from ${labels.groupName(g)}`}
                  disabled={busy}
                  onClick={() => void run("Group removed.", () => api.setAssignment(n.id, n.revision, n.site_id ?? "", groups.filter((x) => x !== g)))}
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
      {edit && groupOptions.length ? (
        <div className="form-row">
          <Field label="Add to group">{(p) => <Combobox id={p.id} value={add} options={groupOptions} onChange={setAdd} placeholder="Search groups" />}</Field>
          <button
            type="button"
            disabled={busy || !add}
            onClick={() =>
              void run("Group added.", async () => {
                await api.setAssignment(n.id, n.revision, n.site_id ?? "", [...groups, add]);
                setAdd("");
              })
            }
          >
            Add
          </button>
        </div>
      ) : null}
      </div>
      {n.site_id ? (
        <div className="sv-card-foot">
          <a href={inventoryLink({ site: n.site_id })} onClick={linkHandler(inventoryLink({ site: n.site_id }))}>
            Other servers at this site
          </a>
        </div>
      ) : null}
    </Card>
  );
}

function Shares({ d, labels }: { d: Detail; labels: Labels }) {
  const columns: Column<ShareMember>[] = [
    {
      id: "share",
      header: "Share",
      rowHeader: true,
      cell: (m) => {
        const href = `/shares/${encodeURIComponent(m.share_id)}`;
        return (
          <a href={href} onClick={linkHandler(href)}>
            {labels.shareName(m.share_id)}
          </a>
        );
      },
    },
    { id: "role", header: "Role", cell: (m) => roleText[m.role] },
    { id: "path", header: "Local path", cell: (m) => <span className="mono">{m.path}</span> },
    {
      id: "state",
      header: "State",
      cell: (m) => {
        const st = m.paused ? "paused" : (m.status?.state ?? "pending");
        const tone: Tone = st === "active" ? "good" : st === "rejected" || st === "unavailable" ? "bad" : "warn";
        return (
          <span title={m.status?.message}>
            <StatusBadge tone={tone}>{st[0]!.toUpperCase() + st.slice(1)}</StatusBadge>
          </span>
        );
      },
    },
    {
      id: "net",
      header: "Network",
      optional: true,
      cell: (m) => {
        const peers = inventoryLink({ share: m.share_id });
        return (
          <a href={peers} onClick={linkHandler(peers)}>
            Other servers
          </a>
        );
      },
    },
  ];
  return (
    <Card title={`Share memberships · ${d.shares.length}`} flush>
      <DataTable
        caption="Share memberships of this server"
        columns={columns}
        rows={d.shares}
        rowKey={(m) => m.share_id}
        empty={
          <p className="muted sv-foot">
            No shares assigned.{" "}
            <a href="/shares" onClick={linkHandler("/shares")}>
              Browse shares
            </a>
          </p>
        }
      />
    </Card>
  );
}
