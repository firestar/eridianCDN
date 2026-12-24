// Review and apply: the controller's preview of the staged changes
// (before/after, problems, warnings), then apply. Screens for a conflict
// (someone changed the domain meanwhile) and a partial failure (a provider
// stopped part way).

import { useCallback, useEffect, useState } from "react";
import { isApiError } from "../api/client";
import { Dialog, StatusBadge } from "../ui";
import { dnsApi } from "./api";
import { fullName, problemsByKey, setKey, toChangeSet, type StagedMap } from "./model";
import { Note } from "./parts";
import { updateWorkspace, useWorkspace } from "./state";
import type { DnsChangeItem, DnsChangePreview, DnsChangeResult, DnsDomain, DnsProblem, DnsRecordSet, DnsWarning } from "./types";

type Phase =
  | { kind: "previewing" }
  | { kind: "preview"; p: DnsChangePreview; keys: string[] }
  | { kind: "applying"; p: DnsChangePreview; keys: string[] }
  | { kind: "done"; r: DnsChangeResult }
  | { kind: "partial"; r: DnsChangeResult; keys: string[] }
  | { kind: "conflict"; changed: Conflict[] }
  | { kind: "error"; msg: string };

interface Conflict {
  key: string;
  read?: DnsRecordSet;
  now?: DnsRecordSet;
  mine?: DnsRecordSet;
}

export function ReviewDialog({
  domain,
  revision,
  byKey,
  onClose,
  onReload,
  onApplied,
  onFix,
}: {
  domain: DnsDomain;
  revision: number;
  byKey: Map<string, DnsRecordSet>;
  onClose: () => void;
  onReload: () => void;
  onApplied: () => void;
  onFix: (key: string) => void;
}) {
  const [ws] = useWorkspace(domain.id);
  const [phase, setPhase] = useState<Phase>({ kind: "previewing" });
  const [comment, setComment] = useState("");
  const [rev, setRev] = useState(revision);
  const hosted = domain.backend === "eridian";

  const preview = useCallback(
    async (staged: StagedMap, r: number) => {
      setPhase({ kind: "previewing" });
      const cs = toChangeSet(staged, r);
      try {
        const p = await dnsApi.preview(domain.id, { expected_revision: cs.expected_revision, changes: cs.changes });
        setPhase({ kind: "preview", p, keys: cs.keys });
        // The record panel shows each record's problems inline.
        const by = problemsByKey(p.problems, cs.keys);
        updateWorkspace(domain.id, (w) => ({ ...w, problems: Object.fromEntries(Object.entries(by).map(([k, ps]) => [k, ps.map((x) => x.message)])) }));
      } catch (e) {
        setPhase({ kind: "error", msg: e instanceof Error ? e.message : String(e) });
      }
    },
    [domain.id],
  );
  useEffect(() => {
    void preview(ws.staged, rev);
    // once on open; later previews are explicit
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  /** Reads the records again and re-bases the staged changes on them. */
  const rebase = async () => {
    setPhase({ kind: "previewing" });
    try {
      const list = await dnsApi.records(domain.id);
      const now = new Map(list.items.map((s) => [setKey(s), s]));
      const changed: Conflict[] = [];
      const staged: StagedMap = {};
      for (const s of Object.values(ws.staged)) {
        const cur = now.get(s.key);
        if ((s.base?.version ?? "") !== (cur?.version ?? "")) changed.push({ key: s.key, ...(s.base ? { read: s.base } : {}), ...(cur ? { now: cur } : {}), ...(s.after ? { mine: s.after } : {}) });
        if (!s.after && !cur) continue; // deleted already
        staged[s.key] = { key: s.key, ...(cur ? { base: cur } : {}), ...(s.after ? { after: s.after } : {}) };
      }
      updateWorkspace(domain.id, (w) => ({ ...w, staged, problems: {}, revision: list.revision }));
      setRev(list.revision);
      onReload();
      setPhase({ kind: "conflict", changed });
    } catch (e) {
      setPhase({ kind: "error", msg: e instanceof Error ? e.message : String(e) });
    }
  };

  const apply = async (p: DnsChangePreview, keys: string[]) => {
    setPhase({ kind: "applying", p, keys });
    const cs = toChangeSet(ws.staged, rev, comment.trim());
    try {
      const r = await dnsApi.apply(domain.id, { expected_revision: cs.expected_revision, changes: cs.changes, ...(cs.comment ? { comment: cs.comment } : {}) });
      const failed = r.items.some((i) => i.error);
      // Applied items leave the staged list; failed and untried ones stay.
      updateWorkspace(domain.id, (w) => {
        const staged = { ...w.staged };
        r.items.forEach((it, i) => {
          if (!it.error) delete staged[cs.keys[i] ?? ""];
        });
        return { ...w, staged: failed ? staged : {}, problems: {}, revision: r.revision };
      });
      onApplied();
      setPhase(failed ? { kind: "partial", r, keys: cs.keys } : { kind: "done", r });
    } catch (e) {
      if (isApiError(e) && e.code === "revision_mismatch") {
        await rebase();
        return;
      }
      setPhase({ kind: "error", msg: e instanceof Error ? e.message : String(e) });
    }
  };

  const busy = phase.kind === "applying" || phase.kind === "previewing";
  let body;
  let footer;
  switch (phase.kind) {
    case "previewing":
      body = <p className="muted">Asking the controller what these changes do…</p>;
      footer = <button type="button" onClick={onClose}>Cancel</button>;
      break;
    case "error":
      body = <Note tone="bad">{phase.msg}</Note>;
      footer = (
        <>
          <button type="button" onClick={onClose}>
            Close
          </button>
          <button type="button" className="primary" onClick={() => void preview(ws.staged, rev)}>
            Try again
          </button>
        </>
      );
      break;
    case "preview":
    case "applying": {
      const { p, keys } = phase;
      const probs = problemsByKey(p.problems, keys);
      const blocked = (p.problems?.length ?? 0) > 0;
      const changes = p.items.filter((i) => i.action !== "unchanged").length;
      const conflict = p.problems?.some((x) => x.code === "revision_mismatch");
      // Problems of changes the preview has no item for (it stopped early).
      const orphans = keys.flatMap((k, i) => (i >= p.items.length && probs[k] ? probs[k]!.map((pr) => ({ k, pr })) : []));
      body = (
        <>
          <p className="muted">
            {changes} change{changes === 1 ? "" : "s"} to {domain.name}. Nothing is live until you apply.
          </p>
          {conflict ? (
            <Note tone="warn">
              Someone changed records you edited after you opened them.{" "}
              <button type="button" className="link" onClick={() => void rebase()}>
                Read the latest records and keep my changes
              </button>
            </Note>
          ) : null}
          {probs[""]?.map((pr, i) => (
            <Note key={i} tone="bad">
              {pr.message}
            </Note>
          ))}
          {orphans.map(({ k, pr }, i) => (
            <p key={`o${i}`} className="field-error" role="alert">
              <b className="mono">{keyLabel(k, domain.name)}</b>: {pr.message}{" "}
              <button type="button" className="link" onClick={() => onFix(k)}>
                Fix
              </button>
            </p>
          ))}
          <ul className="dns-diff-list">
            {p.items.map((it, i) => (
              <DiffItem key={i} item={it} domain={domain.name} problems={probs[keys[i] ?? ""] ?? []} onFix={() => onFix(keys[i] ?? "")} />
            ))}
          </ul>
          <Warnings list={p.warnings} />
          {blocked ? <Note tone="bad">Fix the problems above, then review again.</Note> : null}
          {!blocked ? (
            <div className="field">
              <label htmlFor="dns-comment">Note for the history (optional)</label>
              <input id="dns-comment" value={comment} maxLength={256} onChange={(e) => setComment(e.target.value)} placeholder="Why this change" />
            </div>
          ) : null}
          {hosted ? <p className="field-hint">Your nameservers get the new version within seconds. Resolvers may keep old answers for up to the record's time to remember.</p> : null}
        </>
      );
      footer = (
        <>
          <button type="button" onClick={busy ? undefined : onClose} aria-disabled={busy || undefined}>
            Back
          </button>
          <button
            type="button"
            className="primary"
            aria-disabled={blocked || busy || undefined}
            aria-busy={phase.kind === "applying" || undefined}
            onClick={blocked || busy ? undefined : () => void apply(p, keys)}
          >
            {phase.kind === "applying" ? <span className="spinner" aria-hidden="true" /> : null}
            Apply
          </button>
        </>
      );
      break;
    }
    case "done":
      body = (
        <Note tone="good">
          Applied.{" "}
          {hosted
            ? `Version ${phase.r.serial ?? ""} goes to your nameservers now; open a record to see what each one answers.`
            : "The provider has the new records."}
        </Note>
      );
      footer = (
        <button type="button" className="primary" onClick={onClose}>
          Done
        </button>
      );
      break;
    case "partial": {
      const ok = phase.r.items.filter((i) => !i.error).length;
      body = (
        <>
          <Note tone="warn">
            {ok} of {phase.r.items.length} changes were applied at the provider; then one failed
            {phase.r.items.length - ok > 1 ? " and the rest were not tried" : ""}. {phase.r.items.length - ok > 1 ? "Those changes are" : "It is"} still in your
            unsaved changes.
          </Note>
          <ul className="dns-diff-list">
            {phase.r.items.map((it, i) => (
              <li key={i} className="dns-diff">
                <div className="dns-diff-head">
                  <b>{fullName(it.name, domain.name)}</b> <span className="dns-type">{it.type}</span>{" "}
                  {it.error ? (
                    <StatusBadge tone={it.error.message === "not tried" ? "muted" : "bad"}>{it.error.message === "not tried" ? "Not tried" : "Failed"}</StatusBadge>
                  ) : (
                    <StatusBadge tone="good">Applied</StatusBadge>
                  )}
                </div>
                {it.error && it.error.message !== "not tried" ? <p className="field-error">{it.error.message}</p> : null}
              </li>
            ))}
          </ul>
        </>
      );
      footer = (
        <button type="button" className="primary" onClick={onClose}>
          Back to the records
        </button>
      );
      break;
    }
    case "conflict":
      body = (
        <>
          <Note tone="warn">Someone changed {domain.name} after you opened it. Your changes are kept and now build on the latest records.</Note>
          {phase.changed.length ? (
            <>
              <p>These records changed meanwhile. Check that your version is still what you want:</p>
              <ul className="dns-diff-list">
                {phase.changed.map((c) => (
                  <li key={c.key} className="dns-diff">
                    <div className="dns-diff-head">
                      <b>{keyLabel(c.key, domain.name)}</b>
                    </div>
                    <p className="mono small">
                      <span className="muted">When you read it: </span>
                      {c.read ? c.read.values.join(", ") : "absent"}
                    </p>
                    <p className="mono small">
                      <span className="muted">Now: </span>
                      {c.now ? c.now.values.join(", ") : "deleted"}
                    </p>
                    <p className="mono small">
                      <span className="muted">Yours: </span>
                      {c.mine ? c.mine.values.join(", ") : "delete"}
                    </p>
                  </li>
                ))}
              </ul>
            </>
          ) : (
            <p className="muted">None of the records you changed were touched; only other records changed.</p>
          )}
        </>
      );
      footer = (
        <>
          <button type="button" onClick={onClose}>
            Back to the records
          </button>
          <button type="button" className="primary" onClick={() => void preview(ws.staged, rev)}>
            Review again
          </button>
        </>
      );
      break;
  }
  return (
    <Dialog open title={`Review changes to ${domain.name}`} onClose={onClose} size="lg" dismissible={!busy} footer={footer}>
      <div aria-live="polite">{body}</div>
    </Dialog>
  );
}

/** "www/A" as "www.example.com A". */
function keyLabel(key: string, domain: string): string {
  const i = key.lastIndexOf("/");
  return `${fullName(key.slice(0, i), domain)} ${key.slice(i + 1)}`;
}
function setLine(s: DnsRecordSet | undefined): string {
  if (!s) return "";
  return `${s.values.join(", ")}${s.ttl ? ` · ${s.ttl} s` : ""}${s.proxied === undefined ? "" : s.proxied ? " · proxied" : " · DNS only"}`;
}

function DiffItem({ item, domain, problems, onFix }: { item: DnsChangeItem; domain: string; problems: DnsProblem[]; onFix: () => void }) {
  const label = { create: "Add", update: "Change", delete: "Delete", unchanged: "No change" }[item.action];
  return (
    <li className={`dns-diff dns-diff-${item.action}`}>
      <div className="dns-diff-head">
        <b>{fullName(item.name, domain)}</b> <span className="dns-type">{item.type}</span>{" "}
        <StatusBadge tone={item.action === "delete" ? "bad" : item.action === "unchanged" ? "muted" : "accent"}>{label}</StatusBadge>
      </div>
      {item.before && item.action !== "create" ? (
        <p className="dns-old mono">
          <span aria-hidden="true">− </span>
          <span className="visually-hidden">Before: </span>
          {setLine(item.before)}
        </p>
      ) : null}
      {item.after && item.action !== "delete" ? (
        <p className="dns-new mono">
          <span aria-hidden="true">+ </span>
          <span className="visually-hidden">After: </span>
          {setLine(item.after)}
        </p>
      ) : null}
      {problems.map((p, i) => (
        <p key={i} className="field-error" role="alert">
          {p.message}{" "}
          <button type="button" className="link" onClick={onFix}>
            Fix
          </button>
        </p>
      ))}
      {item.warnings?.map((w, i) => (
        <p key={i} className="dns-warn small">
          {w.message}
        </p>
      ))}
    </li>
  );
}

export function Warnings({ list, title = "Worth knowing" }: { list: readonly DnsWarning[] | undefined; title?: string }) {
  if (!list?.length) return null;
  return (
    <div className="dns-warnings">
      <p className="eyebrow">{title}</p>
      <ul>
        {list.map((w, i) => (
          <li key={i}>
            {w.name ? <b className="mono">{w.name}{w.type ? ` ${w.type}` : ""}: </b> : null}
            {w.message}
          </li>
        ))}
      </ul>
    </div>
  );
}
