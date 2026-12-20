// The "why" of a version (PG3): which rule settled it, the two version
// vectors compared and what was adopted. Shared by the conflict list, the
// retained versions and the versions-across-servers view.

import type { VersionDecision, VersionRule, VersionVector } from "../api/shares";
import { ago } from "../servers/common";
import { StatusBadge, type Tone } from "../ui";
import { compareVectors, explainDecision, ruleText, utcTime, vectorEntries, winnerByText } from "./versions";

const ruleTone: Record<VersionRule, Tone> = {
  follows: "good",
  conflict: "bad",
  edit_beats_delete: "warn",
  merged: "good",
  mirror: "accent",
  restored: "accent",
};

export function RuleBadge({ rule }: { rule: VersionRule }) {
  return <StatusBadge tone={ruleTone[rule]}>{ruleText[rule]}</StatusBadge>;
}

/** A version vector as server:counter chips. */
export function Vector({ v, nameOf, label }: { v?: VersionVector; nameOf: (id: string) => string; label: string }) {
  const es = vectorEntries(v, nameOf);
  if (!es.length) return <span className="muted">empty</span>;
  return (
    <ul className="sh-vec" aria-label={label}>
      {es.map((e) => (
        <li key={e.node} title={e.node}>
          <span>{e.name}</span>
          <span className="mono">{e.counter}</span>
        </li>
      ))}
    </ul>
  );
}

function orderText(d: VersionDecision, me: string, peer: string): string {
  if (!d.local || !d.peer) return "";
  switch (compareVectors(d.local, d.peer)) {
    case "before":
      return `${peer}'s vector includes ${me}'s: ${me} held an ancestor.`;
    case "after":
      return `${me}'s vector includes ${peer}'s.`;
    case "equal":
      return "Equal vectors.";
    case "concurrent":
      return "Neither vector includes the other: concurrent edits.";
  }
}

/** Rule, explanation and the vectors behind one decision on member self. */
export function Explain({ d, self, nameOf, copyPath }: { d: VersionDecision; self: string; nameOf: (id: string) => string; copyPath?: string }) {
  const e = explainDecision(d, self, nameOf, copyPath);
  const me = nameOf(self);
  const peer = d.peer_node_id ? nameOf(d.peer_node_id) : "Peer";
  const order = orderText(d, me, peer);
  return (
    <div className="sh-explain">
      <p className="sh-explain-head">
        <RuleBadge rule={d.rule} />
        {d.winner_by ? <span className="muted small">Winner: {winnerByText[d.winner_by]}</span> : null}
      </p>
      <p>
        <strong>{e.title}</strong> {e.body}
      </p>
      <dl className="sh-explain-vectors">
        {d.local || d.local_deleted ? (
          <div>
            <dt>{d.rule === "conflict" ? `${me} kept as copy` : `${me} held`}</dt>
            <dd>
              <Vector v={d.local} nameOf={nameOf} label={`${me} version vector`} />
              <span className="muted small">{d.local_deleted ? "deleted" : d.local_mtime ? `saved ${utcTime(d.local_mtime)}` : ""}</span>
            </dd>
          </div>
        ) : null}
        {d.peer || d.peer_deleted ? (
          <div>
            <dt>{d.rule === "conflict" ? `Winner from ${peer}` : `${peer} held`}</dt>
            <dd>
              <Vector v={d.peer} nameOf={nameOf} label={`${peer} version vector`} />
              <span className="muted small">{d.peer_deleted ? "deleted" : d.peer_mtime ? `saved ${utcTime(d.peer_mtime)}` : ""}</span>
            </dd>
          </div>
        ) : null}
        {order ? (
          <div>
            <dt>Comparison</dt>
            <dd>{order}</dd>
          </div>
        ) : null}
        {d.result ? (
          <div>
            <dt>{me} adopted</dt>
            <dd>
              <Vector v={d.result} nameOf={nameOf} label={`${me} adopted version vector`} />
            </dd>
          </div>
        ) : null}
      </dl>
      <p className="muted small">
        Decided on {me} <time dateTime={d.at}>{ago(d.at)}</time>
      </p>
    </div>
  );
}
