// Agent-side automation actions delivered to one server (card 37b/37c):
// redial, alternate path, throttle and rescan, with their outcome as the
// node reported it. GET /api/v1/nodes/{id}/actions, newest first.

import { useCallback, useEffect, useState } from "react";
import type { ApiError } from "../api/client";
import { ErrorState, Loading } from "../components/States";
import { useNodeNames } from "../network/NetworkPage";
import { nodePath, usePoll, when } from "../servers/common";
import { toApiError } from "../setup";
import { ops, type NodeActionKind, type NodeActionRecord, type NodeActionState } from "./api";
import { AUTOMATION, duration, mbps, type Tone } from "./model";
import { Badge, Link } from "./ui";

const kindText: Record<NodeActionKind, string> = {
  redial: "Redial",
  alternate_path: "Route around",
  throttle: "Throttle",
  rescan: "Rescan shares",
};

const stateText: Record<NodeActionState, { label: string; tone: Tone }> = {
  pending: { label: "Pending", tone: "warn" },
  done: { label: "Done", tone: "good" },
  failed: { label: "Failed", tone: "bad" },
};

export function NodeActionsPanel({ nodeId }: { nodeId: string }) {
  const names = useNodeNames();
  const [items, setItems] = useState<NodeActionRecord[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const l = await ops.nodeActions(nodeId, signal);
        if (signal?.aborted) return;
        setItems(l.items ?? []);
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [nodeId],
  );
  useEffect(() => {
    const ctl = new AbortController();
    setItems(null);
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  const pending = !!items?.some((r) => r.state === "pending");
  usePoll(() => void load(), pending ? 5_000 : 30_000, true);

  return (
    <section className="panel" aria-labelledby="node-actions-h">
      <h2 id="node-actions-h">Automation actions{items ? ` (${items.length})` : ""}</h2>
      <p className="muted small">Agent-side actions automation rules asked this server to run: redial, route around or throttle a link from a peer, or rescan its shares.</p>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!items && !error ? <Loading label="Loading automation actions" /> : null}
      {items && !items.length ? <p className="muted">No automation actions yet.</p> : null}
      {items?.length ? (
        <ul className="link-list" aria-label="Automation actions on this server, newest first">
          {items.map((r) => {
            const a = r.action;
            const st = stateText[r.state] ?? { label: r.state, tone: "muted" as Tone };
            return (
              <li key={a.id}>
                <strong>{kindText[a.kind] ?? a.kind}</strong>
                {a.peer_node_id ? (
                  <>
                    {" link from "}
                    <Link to={nodePath(a.peer_node_id)}>{names.name(a.peer_node_id)}</Link>
                  </>
                ) : null}
                {a.rate_bytes_per_second ? ` to ${mbps(a.rate_bytes_per_second)} MB/s` : ""}
                {a.duration_seconds ? ` for ${duration(a.duration_seconds)}` : ""} <Badge tone={st.tone}>{st.label}</Badge>
                {r.message ? <div className={r.state === "failed" ? "small bad-text" : "small"}>{r.message}</div> : null}
                <div className="muted small">
                  issued <time dateTime={a.issued_at}>{when(a.issued_at)}</time>
                  {r.finished_at ? (
                    <>
                      {" · finished "}
                      <time dateTime={r.finished_at}>{when(r.finished_at)}</time>
                    </>
                  ) : r.state === "pending" ? (
                    ` · expires ${when(a.expires_at)}`
                  ) : (
                    ""
                  )}
                  {r.rule_id ? (
                    <>
                      {" · "}
                      <Link to={`${AUTOMATION}?rule=${encodeURIComponent(r.rule_id)}#rules`}>rule</Link>
                    </>
                  ) : null}
                </div>
                {a.reason ? <div className="muted small">{a.reason}</div> : null}
              </li>
            );
          })}
        </ul>
      ) : null}
    </section>
  );
}
