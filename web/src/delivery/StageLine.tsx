// Edge line with stage cuts (card PG5): the servers of a rollout in plan
// order, cut into stages. Before the start it shows the server's dry run
// (which servers each stage releases); during a rollout each server
// carries its live state (pending / applying / applied / failed / ...).

import { useState } from "react";
import type { RolloutNodeStatus } from "./api";
import type { LineNode } from "./rolloutPlan";
import "./rollouts.css";

const CHIPS = 48;

const stateWord: Record<RolloutNodeStatus, string> = {
  pending: "pending",
  applying: "applying",
  applied: "applied",
  failed: "failed",
  disconnected: "disconnected",
  skipped: "skipped",
  unsupported: "needs an upgrade",
};

const mark = (s?: RolloutNodeStatus) => (s === "applied" ? "✓" : s === "failed" ? "!" : s === "applying" ? "…" : "");

export function StageLine({
  title,
  cuts,
  percents,
  current = -1,
  live = false,
  active = true,
}: {
  title: string;
  cuts: LineNode[][];
  percents: number[];
  /** Highest released stage (0-based); -1 before the start. */
  current?: number;
  live?: boolean;
  /** The rollout is still running or paused (otherwise no stage is "current"). */
  active?: boolean;
}) {
  const [open, setOpen] = useState<Record<number, boolean>>({});
  return (
    <ol className="rl-line" aria-label={title}>
      {cuts.map((ns, i) => {
        const released = live && i <= current;
        const isCurrent = live && active && i === current;
        const shown = open[i] ? ns : ns.slice(0, CHIPS);
        const more = ns.length - shown.length;
        const tag = live ? (isCurrent ? "current" : released ? "released" : "not released") : "";
        return (
          <li key={i} className={`rl-stage${released ? " rl-released" : ""}${isCurrent ? " rl-current" : ""}`}>
            <div className="rl-cut">
              <strong>Stage {i + 1}</strong>
              <span className="muted small">
                {percents[i] ?? 100}% · {ns.length} server{ns.length === 1 ? "" : "s"}
                {tag ? ` · ${tag}` : ""}
              </span>
            </div>
            {ns.length ? (
              <ul className="rl-nodes">
                {shown.map((n) => (
                  <li key={n.id} className="rl-node" data-state={n.state ?? "planned"} title={n.error || undefined}>
                    <span className="rl-dot" aria-hidden="true">
                      {mark(n.state)}
                    </span>
                    <span className="rl-name">{n.name}</span>
                    {n.named ? <span className="rl-tag">canary</span> : null}
                    {n.state ? <span className="rl-state">{stateWord[n.state] ?? n.state}</span> : null}
                  </li>
                ))}
                {more > 0 || open[i] ? (
                  <li className="rl-more">
                    <button type="button" className="link" onClick={() => setOpen({ ...open, [i]: !open[i] })} aria-expanded={!!open[i]}>
                      {open[i] ? `Show first ${CHIPS}` : `+${more} more in stage ${i + 1}`}
                    </button>
                  </li>
                ) : null}
              </ul>
            ) : (
              <p className="muted small rl-empty">No server lands in this stage{percents[i] === 100 ? "; earlier stages already cover every server" : ""}.</p>
            )}
          </li>
        );
      })}
    </ol>
  );
}
