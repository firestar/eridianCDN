// Enrollment in both directions (direction is relative to Meridian):
// incoming invitations the server uses to call Meridian, and outgoing
// enrollments where Meridian connects to a configured target. Remote
// enrollments are durable jobs with attempts, retry and cancel.

import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { api, type ApiError } from "../api/client";
import {
  remoteTerminal,
  TOKEN_PLACEHOLDER,
  type Invitation,
  type RemoteEnrollment,
  type RemoteState,
  type RemoteTarget,
  type Session,
  type SetupWizard,
} from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { CommandBlock, CopyButton, Field, InlineError, toApiError } from "../setup";
import { canEdit, ConfirmButton, inventoryLink, nodePath, usePoll, when } from "./common";

const lifetimes: [number, string][] = [
  [900, "15 minutes"],
  [3600, "1 hour"],
  [86400, "24 hours"],
  [604800, "7 days"],
];

const stateText: Record<RemoteState, string> = {
  queued: "Queued",
  connecting: "Connecting",
  installing: "Installing",
  enrolling: "Enrolling",
  awaiting_approval: "Awaiting approval",
  approved: "Approved",
  rejected: "Rejected",
  failed: "Failed",
  canceled: "Canceled",
};
const stateTone = (s: RemoteState) =>
  s === "approved" ? "good" : s === "failed" || s === "rejected" ? "bad" : s === "canceled" ? "muted" : "warn";

export function Enrollment({ session }: { session: Session }) {
  const edit = canEdit(session);
  const [pending, setPending] = useState<number | null>(null);
  const [wizard, setWizard] = useState<SetupWizard | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    api.fleet({ membership: "pending" }, undefined, 1, ctl.signal).then((p) => !ctl.signal.aborted && setPending(p.matching), () => undefined);
    api.wizard(ctl.signal).then((w) => !ctl.signal.aborted && setWizard(w), () => undefined);
    return () => ctl.abort();
  }, []);
  const refreshPending = useCallback(() => {
    api.fleet({ membership: "pending" }, undefined, 1).then((p) => setPending(p.matching), () => undefined);
  }, []);
  usePoll(refreshPending, 10_000);

  return (
    <div className="stack wide">
      <h2 id="area-enrollment" tabIndex={-1}>
        Enrollment
      </h2>
      <p className="muted">
        Direction is relative to Meridian. New servers always start with delivery held: approve their identity, then release them when ready.
      </p>
      <div className="notice row-between" role="status">
        <span>
          <strong>{pending ?? "–"}</strong> server{pending === 1 ? "" : "s"} awaiting identity approval.
        </span>
        {pending ? (
          <a className="button" href={inventoryLink({ membership: "pending" })} onClick={linkHandler(inventoryLink({ membership: "pending" }))}>
            Review pending servers
          </a>
        ) : null}
      </div>
      <div className="grid">
        <Incoming edit={edit} wizard={wizard} />
        <Outgoing edit={edit} />
      </div>
    </div>
  );
}

// ---- incoming: server -> Meridian ----

function Incoming({ edit, wizard }: { edit: boolean; wizard: SetupWizard | null }) {
  const [label, setLabel] = useState("");
  const [ttl, setTtl] = useState(3600);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [issued, setIssued] = useState<Invitation | null>(null);
  const [platform, setPlatform] = useState<"linux" | "windows">("linux");
  const [list, setList] = useState<Invitation[] | null>(null);
  const [listError, setListError] = useState<ApiError | null>(null);
  const [showAll, setShowAll] = useState(false);
  const [limit, setLimit] = useState(20);

  const load = useCallback(() => {
    api.invitations().then(
      (l) => {
        setList(l.sort((a, b) => b.created_at.localeCompare(a.created_at)));
        setListError(null);
      },
      (e: unknown) => setListError(toApiError(e)),
    );
  }, []);
  useEffect(load, [load]);
  usePoll(load, 10_000);

  const create = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      setIssued(await api.createInvitation(label.trim(), ttl));
      setLabel("");
      load();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const revoke = async (inv: Invitation) => {
    try {
      await api.revokeInvitation(inv.id);
      if (issued?.id === inv.id) setIssued(null);
      load();
    } catch (err) {
      setListError(toApiError(err));
    }
  };

  const commands = (wizard?.commands ?? [])
    .filter((c) => c.purpose === "enroll" && c.platform === platform)
    .map((c) => ({ ...c, command: issued?.token ? c.command.split(TOKEN_PLACEHOLDER).join(issued.token) : c.command }));
  const shown = (list ?? []).filter((i) => showAll || i.state === "active");

  return (
    <section className="panel stack" aria-labelledby="incoming-h">
      <h3 id="incoming-h">Incoming · server connects to Meridian</h3>
      <p className="muted">Issue a single-use invitation, install the agent on the server and enroll it with the token.</p>
      {wizard && !wizard.node_listener ? (
        <p className="notice notice-bad" role="alert">
          No node listener: set <code>controller.node_listen</code> and restart the controller before servers can enroll.
        </p>
      ) : null}
      {edit ? (
        <form className="form-row" onSubmit={create}>
          <Field label="Label (optional)">{(p) => <input {...p} value={label} maxLength={128} onChange={(e) => setLabel(e.target.value)} placeholder="e.g. sfo rack 7" />}</Field>
          <Field label="Lifetime">
            {(p) => (
              <select {...p} value={ttl} onChange={(e) => setTtl(Number(e.target.value))}>
                {lifetimes.map(([v, l]) => (
                  <option key={v} value={v}>
                    {l}
                  </option>
                ))}
              </select>
            )}
          </Field>
          <button type="submit" className="primary" disabled={busy}>
            Create invitation
          </button>
        </form>
      ) : null}
      <InlineError error={error} />
      {issued?.token ? (
        <div className="stack issued" aria-label="New invitation">
          <Field label="Invitation token" hint="Single use. Shown once; copy it now.">
            {(p) => (
              <div className="cmd-row">
                <input {...p} className="mono" readOnly value={issued.token ?? ""} onFocus={(e) => e.currentTarget.select()} />
                <CopyButton text={issued.token ?? ""} label="invitation token" />
              </div>
            )}
          </Field>
          <Field label="Server platform">
            {(p) => (
              <select {...p} value={platform} onChange={(e) => setPlatform(e.target.value as "linux" | "windows")}>
                <option value="linux">Linux (.deb / .rpm)</option>
                <option value="windows">Windows (MSI, PowerShell as Administrator)</option>
              </select>
            )}
          </Field>
          {commands.length ? (
            <ol className="cmds" aria-label="Enrollment commands">
              {commands.map((c) => (
                <CommandBlock key={c.id} cmd={c} />
              ))}
            </ol>
          ) : null}
          <div className="actions">
            <button type="button" onClick={() => setIssued(null)}>
              Done
            </button>
          </div>
        </div>
      ) : null}

      <div className="row-between">
        <h4>Invitations</h4>
        <label className="inline-check">
          <input type="checkbox" checked={showAll} onChange={(e) => setShowAll(e.target.checked)} /> Show used, expired and revoked
        </label>
      </div>
      {listError ? <ErrorState error={listError} onRetry={load} /> : null}
      {!list && !listError ? <Loading label="Loading invitations" /> : null}
      {list && shown.length === 0 ? <Empty title={showAll ? "No invitations yet" : "No active invitations"} /> : null}
      {shown.length ? (
        <ul className="jobs" aria-label="Invitations">
          {shown.slice(0, limit).map((i) => (
            <li key={i.id} className="job">
              <div className="row-between">
                <div>
                  <strong>{i.label || "No label"}</strong> <span className="muted small mono">{i.id}</span>
                </div>
                <span className={`badge badge-${i.state === "active" ? "warn" : i.state === "used" ? "good" : "muted"}`}>{i.state}</span>
              </div>
              <p className="muted small job-meta">
                {i.state === "used" ? `Used ${when(i.used_at)}` : i.state === "revoked" ? `Revoked ${when(i.revoked_at)}` : `Expires ${when(i.expires_at)}`}
              </p>
              {i.node_id || (edit && i.state === "active") ? (
                <div className="actions">
                  {i.node_id ? (
                    <a className="button" href={nodePath(i.node_id)} onClick={linkHandler(nodePath(i.node_id))}>
                      View server
                    </a>
                  ) : null}
                  {edit && i.state === "active" ? (
                    <ConfirmButton
                      label="Revoke"
                      name={`Revoke invitation ${i.label || i.id}`}
                      message="It can no longer be used to enroll."
                      onConfirm={() => void revoke(i)}
                    />
                  ) : null}
                </div>
              ) : null}
            </li>
          ))}
        </ul>
      ) : null}
      {shown.length > limit ? (
        <button type="button" onClick={() => setLimit((l) => l + 50)}>
          Show more ({shown.length - limit} left)
        </button>
      ) : null}
    </section>
  );
}

// ---- outgoing: Meridian -> server ----

function Outgoing({ edit }: { edit: boolean }) {
  const [targets, setTargets] = useState<RemoteTarget[] | null>(null);
  const [jobs, setJobs] = useState<RemoteEnrollment[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [formError, setFormError] = useState<ApiError | null>(null);
  const [target, setTarget] = useState("");
  const [name, setName] = useState("");
  const [attempts, setAttempts] = useState(3);
  const [busy, setBusy] = useState(false);
  const [filter, setFilter] = useState<"open" | "all">("open");
  const [limit, setLimit] = useState(25);

  const load = useCallback(() => {
    Promise.all([api.remoteTargets(), api.remoteEnrollments()]).then(
      ([t, j]) => {
        setTargets(t.sort((a, b) => a.name.localeCompare(b.name)));
        setJobs(j.sort((a, b) => b.created_at.localeCompare(a.created_at)));
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  }, []);
  useEffect(load, [load]);
  const running = (jobs ?? []).some((j) => !remoteTerminal(j.state));
  usePoll(load, running ? 2_000 : 10_000);

  const start = async (e: FormEvent) => {
    e.preventDefault();
    if (!target) return;
    setBusy(true);
    setFormError(null);
    try {
      await api.createRemoteEnrollment(target, name.trim(), attempts);
      setName("");
      load();
    } catch (err) {
      setFormError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const op = async (j: RemoteEnrollment, what: "retry" | "cancel") => {
    try {
      await api.remoteEnrollmentOp(j.id, what, j.revision);
    } catch (err) {
      setError(toApiError(err));
    }
    load();
  };

  const targetOptions = useMemo(
    () =>
      (targets ?? []).map((t) => ({
        value: t.name,
        label: t.name,
        hint: `${t.transport} · ${t.address}${t.platform ? ` · ${t.platform.os}/${t.platform.arch}` : ""}`,
      })),
    [targets],
  );
  const open = (jobs ?? []).filter((j) => !remoteTerminal(j.state) || j.state === "failed" || j.state === "awaiting_approval");
  const shown = filter === "open" ? open : (jobs ?? []);
  const counts = { running: (jobs ?? []).filter((j) => !remoteTerminal(j.state)).length, failed: (jobs ?? []).filter((j) => j.state === "failed").length };
  const sel = targets?.find((t) => t.name === target);

  return (
    <section className="panel stack" aria-labelledby="outgoing-h">
      <h3 id="outgoing-h">Outgoing · Meridian connects to server</h3>
      <p className="muted">
        Meridian reaches a target configured in <code>controller.remote_enroll</code>: a preinstalled agent, or SSH/WinRM to install a signed
        package. The host identity is verified first; the agent then calls back and waits for approval.
      </p>
      {error ? <ErrorState error={error} onRetry={load} /> : null}
      {!targets && !error ? <Loading label="Loading remote targets" /> : null}
      {targets && targets.length === 0 ? (
        <Empty title="No remote targets configured">
          Add targets and credential references under <code>controller.remote_enroll</code> in the controller configuration. Addresses are never
          accepted from the console.
        </Empty>
      ) : null}
      {edit && targets && targets.length > 0 ? (
        <form className="stack" onSubmit={start}>
          <Field label="Target" hint={sel ? `Host identity pinned to ${sel.host_key}` : `${targets.length} configured targets`}>
            {(p) => <Combobox id={p.id} value={target} options={targetOptions} onChange={setTarget} placeholder="Search targets" />}
          </Field>
          <div className="form-row">
            <Field label="Server name (optional)">{(p) => <input {...p} value={name} maxLength={128} onChange={(e) => setName(e.target.value)} />}</Field>
            <Field label="Attempts">
              {(p) => (
                <select {...p} value={attempts} onChange={(e) => setAttempts(Number(e.target.value))}>
                  {Array.from({ length: 10 }, (_, i) => i + 1).map((n) => (
                    <option key={n} value={n}>
                      {n}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            <button type="submit" className="primary" disabled={busy || !target}>
              Start enrollment
            </button>
          </div>
          <InlineError error={formError} />
        </form>
      ) : null}

      <div className="row-between">
        <h4>
          Enrollment jobs <span className="muted small">· {counts.running} running · {counts.failed} failed</span>
        </h4>
        <label className="inline-select">
          <span>Show</span>
          <select value={filter} onChange={(e) => setFilter(e.target.value as "open" | "all")} aria-label="Which enrollment jobs to show">
            <option value="open">Running, failed and awaiting approval</option>
            <option value="all">All</option>
          </select>
        </label>
      </div>
      {jobs && shown.length === 0 ? <Empty title={filter === "open" ? "No open enrollment jobs" : "No enrollment jobs yet"} /> : null}
      {shown.length ? (
        <ul className="jobs" aria-label="Enrollment jobs">
          {shown.slice(0, limit).map((j) => (
            <li key={j.id} className="job">
              <div className="row-between">
                <div>
                  <strong>{j.name || j.target}</strong> <span className="muted small">{j.transport} · {j.address}</span>
                </div>
                <span className={`badge badge-${stateTone(j.state)}`}>{stateText[j.state]}</span>
              </div>
              <p className="muted small job-meta">
                {j.attempts} attempt{j.attempts === 1 ? "" : "s"} so far · up to {j.max_attempts} per run
                {j.step ? ` · ${j.step}` : ""} · started {when(j.created_at)}
                {j.job_id ? (
                  <>
                    {" "}
                    · job <code>{j.job_id}</code>
                  </>
                ) : null}
              </p>
              {j.error ? (
                <p className="bad-text small">
                  {j.error} {j.error_code ? <code>{j.error_code}</code> : null}
                </p>
              ) : null}
              {j.fingerprint ? (
                <p className="small">
                  Fingerprint <code className="fp">{j.fingerprint}</code>
                </p>
              ) : null}
              <div className="actions">
                {j.node_id ? (
                  <a className="button" href={nodePath(j.node_id)} onClick={linkHandler(nodePath(j.node_id))}>
                    {j.state === "awaiting_approval" ? "Review and approve" : "View server"}
                  </a>
                ) : null}
                {edit && (j.state === "failed" || j.state === "canceled") ? (
                  <button type="button" onClick={() => op(j, "retry")}>
                    Retry
                  </button>
                ) : null}
                {edit && !remoteTerminal(j.state) ? (
                  <button type="button" className="danger" onClick={() => op(j, "cancel")}>
                    Cancel
                  </button>
                ) : null}
              </div>
            </li>
          ))}
        </ul>
      ) : null}
      {shown.length > limit ? (
        <button type="button" onClick={() => setLimit((l) => l + 50)}>
          Show more ({shown.length - limit} left)
        </button>
      ) : null}
    </section>
  );
}
