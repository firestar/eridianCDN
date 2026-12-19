// Enrollment records shown under Add server: incoming invitations (the
// server calls Eridian) and outgoing enrollments (Eridian connects to a
// configured target; durable jobs with attempts, retry and cancel). The
// forms that create them live in the Add server wizard (AddServer.tsx).

import { useCallback, useEffect, useState } from "react";
import { api, type ApiError } from "../api/client";
import { remoteTerminal, type Invitation, type RemoteEnrollment, type RemoteState } from "../api/types";
import { ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { toApiError } from "../setup";
import { Card, StatusBadge, type Tone } from "../ui";
import { addServerLink, ConfirmButton, nodePath, usePoll, when } from "./common";

export const remoteStateText: Record<RemoteState, string> = {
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
export const remoteStateTone = (s: RemoteState): Tone =>
  s === "approved" ? "good" : s === "failed" || s === "rejected" ? "bad" : s === "canceled" ? "muted" : "warn";

const transportText = { agent: "Agent port", ssh: "SSH", winrm: "WinRM" } as const;
const invTone = (s: Invitation["state"]): Tone => (s === "active" ? "warn" : s === "used" ? "good" : "muted");
const invText = { active: "Waiting for check-in", used: "Used", expired: "Expired", revoked: "Revoked" } as const;

/** Invitations, newest first; active ones by default. */
export function InvitationList({ edit }: { edit: boolean }) {
  const [list, setList] = useState<Invitation[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [showAll, setShowAll] = useState(false);
  const [limit, setLimit] = useState(10);

  const load = useCallback(() => {
    api.invitations().then(
      (l) => {
        setList(l.sort((a, b) => b.created_at.localeCompare(a.created_at)));
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  }, []);
  useEffect(load, [load]);
  usePoll(load, 10_000);

  const revoke = async (inv: Invitation) => {
    try {
      await api.revokeInvitation(inv.id);
    } catch (err) {
      setError(toApiError(err));
    }
    load();
  };
  const shown = (list ?? []).filter((i) => showAll || i.state === "active");
  const active = (list ?? []).filter((i) => i.state === "active").length;

  return (
    <Card
      title="Invitations"
      meta={list ? `${active} active` : undefined}
      level={3}
      actions={
        <label className="inline-check">
          <input type="checkbox" checked={showAll} onChange={(e) => setShowAll(e.target.checked)} /> Show used, expired and revoked
        </label>
      }
    >
      {error ? <ErrorState error={error} onRetry={load} /> : null}
      {!list && !error ? <Loading label="Loading invitations" /> : null}
      {list && shown.length === 0 ? <p className="muted">{showAll ? "No invitations yet." : "No active invitations."}</p> : null}
      {shown.length ? (
        <ul className="sv-list" aria-label="Invitations">
          {shown.slice(0, limit).map((i) => (
            <li key={i.id} className="sv-row">
              <div className="sv-row-main">
                <b>{i.label || "Unlabelled invitation"}</b>
                <p className="muted">
                  {i.state === "used" ? `Used ${when(i.used_at)}` : i.state === "revoked" ? `Revoked ${when(i.revoked_at)}` : `Expires ${when(i.expires_at)}`}
                </p>
              </div>
              <div className="sv-row-side">
                <StatusBadge tone={invTone(i.state)}>{invText[i.state]}</StatusBadge>
                {i.node_id ? (
                  <a className="button" href={nodePath(i.node_id)} onClick={linkHandler(nodePath(i.node_id))}>
                    Open server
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
            </li>
          ))}
        </ul>
      ) : null}
      {shown.length > limit ? (
        <div className="sv-card-foot">
          <button type="button" onClick={() => setLimit((l) => l + 50)}>
            Show more ({shown.length - limit} left)
          </button>
        </div>
      ) : null}
    </Card>
  );
}

/** One outgoing enrollment job: state, attempts, error, retry and cancel. */
export function RemoteJobRow({ j, edit, onChanged, resume = true }: { j: RemoteEnrollment; edit: boolean; onChanged: () => void; resume?: boolean }) {
  const [error, setError] = useState<ApiError | null>(null);
  const op = async (what: "retry" | "cancel") => {
    try {
      await api.remoteEnrollmentOp(j.id, what, j.revision);
      setError(null);
    } catch (err) {
      setError(toApiError(err));
    }
    onChanged();
  };
  const review = addServerLink("outgoing", { job: j.id });
  return (
    <li className="sv-row">
      <div className="sv-row-main">
        <b>{j.name || j.target}</b>{" "}
        <span className="muted">
          {transportText[j.transport]} · {j.address}
        </span>
        <p className="muted">
          {j.attempts} attempt{j.attempts === 1 ? "" : "s"} · up to {j.max_attempts} per run
          {j.step ? ` · ${j.step}` : ""} · started {when(j.created_at)}
        </p>
        {j.error ? <p className="bad-text">{j.error}</p> : null}
        {error ? <p className="bad-text">{error.message}</p> : null}
      </div>
      <div className="sv-row-side">
        <StatusBadge tone={remoteStateTone(j.state)}>{remoteStateText[j.state]}</StatusBadge>
        {resume && j.node_id && j.state === "awaiting_approval" ? (
          <a className="button primary" href={review} onClick={linkHandler(review)}>
            Review and approve
          </a>
        ) : null}
        {j.node_id && j.state !== "awaiting_approval" ? (
          <a className="button" href={nodePath(j.node_id)} onClick={linkHandler(nodePath(j.node_id))}>
            Open server
          </a>
        ) : null}
        {edit && (j.state === "failed" || j.state === "canceled") ? (
          <button type="button" onClick={() => void op("retry")}>
            Retry
          </button>
        ) : null}
        {edit && !remoteTerminal(j.state) ? (
          <button type="button" className="danger" onClick={() => void op("cancel")}>
            Cancel
          </button>
        ) : null}
      </div>
    </li>
  );
}

/** Outgoing enrollment jobs; open ones (running, failed, awaiting approval) by default. */
export function RemoteJobs({ edit }: { edit: boolean }) {
  const [jobs, setJobs] = useState<RemoteEnrollment[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [filter, setFilter] = useState<"open" | "all">("open");
  const [limit, setLimit] = useState(10);

  const load = useCallback(() => {
    api.remoteEnrollments().then(
      (j) => {
        setJobs(j.sort((a, b) => b.created_at.localeCompare(a.created_at)));
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  }, []);
  useEffect(load, [load]);
  const all = jobs ?? [];
  const running = all.filter((j) => !remoteTerminal(j.state)).length;
  usePoll(load, running ? 2_000 : 10_000);

  const failed = all.filter((j) => j.state === "failed").length;
  const shown = filter === "open" ? all.filter((j) => !remoteTerminal(j.state) || j.state === "failed" || j.state === "awaiting_approval") : all;

  return (
    <Card
      title="Outgoing enrollments"
      meta={jobs ? `${running} running · ${failed} failed` : undefined}
      level={3}
      actions={
        <select value={filter} onChange={(e) => setFilter(e.target.value as "open" | "all")} aria-label="Which outgoing enrollments to show">
          <option value="open">Running, failed and awaiting approval</option>
          <option value="all">All</option>
        </select>
      }
    >
      {error ? <ErrorState error={error} onRetry={load} /> : null}
      {!jobs && !error ? <Loading label="Loading outgoing enrollments" /> : null}
      {jobs && shown.length === 0 ? <p className="muted">{filter === "open" ? "No open outgoing enrollments." : "No outgoing enrollments yet."}</p> : null}
      {shown.length ? (
        <ul className="sv-list" aria-label="Outgoing enrollments">
          {shown.slice(0, limit).map((j) => (
            <RemoteJobRow key={j.id} j={j} edit={edit} onChanged={load} />
          ))}
        </ul>
      ) : null}
      {shown.length > limit ? (
        <div className="sv-card-foot">
          <button type="button" onClick={() => setLimit((l) => l + 50)}>
            Show more ({shown.length - limit} left)
          </button>
        </div>
      ) : null}
    </Card>
  );
}
