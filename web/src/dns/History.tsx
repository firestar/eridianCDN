// History of a hosted domain, newest first, with undo (preview, then apply).

import { useEffect, useState } from "react";
import { api } from "../api/client";
import { ErrorState, Loading } from "../components/States";
import { Dialog, StatusBadge } from "../ui";
import { dnsApi } from "./api";
import type { DnsContext } from "./DnsPage";
import { fullName } from "./model";
import { Note } from "./parts";
import { Warnings } from "./Review";
import type { DnsChangePreview, DnsDomain, DnsHistoryEntry } from "./types";

const kindText: Record<string, string> = {
  change: "Change",
  import: "Import",
  undo: "Undo",
  zone: "Zone records",
  acme: "Certificate proof",
  settings: "Nameservers or settings",
};

export function HistoryTab({ ctx, domain, onApplied }: { ctx: DnsContext; domain: DnsDomain; onApplied: () => void }) {
  const [items, setItems] = useState<DnsHistoryEntry[]>([]);
  const [cursor, setCursor] = useState<string | undefined>();
  const [state, setState] = useState<"loading" | "ready" | "more">("loading");
  const [error, setError] = useState<Error | null>(null);
  const [nonce, setNonce] = useState(0);
  const [undo, setUndo] = useState<DnsHistoryEntry | null>(null);
  const [names, setNames] = useState<Record<string, string>>({});
  useEffect(() => {
    api.users().then(
      (us) => setNames(Object.fromEntries(us.map((u) => [u.id, u.display_name || u.email]))),
      () => undefined, // without team.read the ID stays
    );
  }, []);
  const who = (h: DnsHistoryEntry) => {
    if (h.actor_name) return h.actor_name;
    if (typeof h.actor === "string") return h.actor;
    if (h.actor.kind === "system") return "Eridian";
    if (h.actor.id === ctx.session.user.id) return "You";
    return names[h.actor.id ?? ""] ?? h.actor.id ?? "";
  };

  useEffect(() => {
    const ctl = new AbortController();
    setState((s) => (s === "ready" ? s : "loading"));
    dnsApi.history(domain.id, undefined, ctl.signal).then(
      (p) => {
        if (ctl.signal.aborted) return;
        setItems(p.items ?? []);
        setCursor(p.next_cursor);
        setState("ready");
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(e as Error),
    );
    return () => ctl.abort();
  }, [domain.id, nonce]);
  const more = async () => {
    setState("more");
    try {
      const p = await dnsApi.history(domain.id, cursor);
      setItems((x) => [...x, ...(p.items ?? [])]);
      setCursor(p.next_cursor);
    } finally {
      setState("ready");
    }
  };
  if (error) return <ErrorState error={error as never} onRetry={() => setNonce((n) => n + 1)} />;
  if (state === "loading" && items.length === 0) return <Loading label="Loading history" />;
  return (
    <section className="ui-card dns-history" aria-label="History">
      {items.length === 0 ? <p className="muted dns-pad">No changes yet.</p> : null}
      <ol className="dns-hist-list">
        {items.map((h) => (
          <li key={h.seq} className="dns-hist">
            <details>
              <summary>
                <span className="dns-hist-when">{new Date(h.at).toLocaleString()}</span>
                <span className="dns-hist-what">
                  <StatusBadge tone={h.kind === "undo" ? "warn" : h.kind === "zone" || h.kind === "acme" || h.kind === "settings" ? "muted" : "accent"}>
                    {kindText[h.kind] ?? h.kind}
                  </StatusBadge>{" "}
                  {h.items.length} record set{h.items.length === 1 ? "" : "s"}
                  {h.undo_of ? ` · undoes #${h.undo_of}` : ""}
                  {h.comment ? <span className="muted"> · “{h.comment}”</span> : null}
                </span>
                <span className="muted dns-hist-who">
                  {who(h)} · version {h.serial}
                </span>
              </summary>
              <ul className="dns-diff-list">
                {h.items.map((it, i) => (
                  <li key={i} className="dns-diff">
                    <b>{fullName(it.name, domain.name)}</b> <span className="dns-type">{it.type}</span>
                    {it.before ? <p className="dns-old mono">− {it.before.values.join(", ")}</p> : null}
                    {it.after ? <p className="dns-new mono">+ {it.after.values.join(", ")}</p> : null}
                  </li>
                ))}
              </ul>
            </details>
            {ctx.canEdit && (h.kind === "change" || h.kind === "import" || h.kind === "undo") ? (
              <button type="button" className="ghost" onClick={() => setUndo(h)} aria-label={`Undo change ${h.seq} from ${new Date(h.at).toLocaleString()}`}>
                Undo
              </button>
            ) : null}
          </li>
        ))}
      </ol>
      {cursor ? (
        <button type="button" className="dns-pad link" onClick={more} disabled={state === "more"}>
          Load older changes
        </button>
      ) : null}
      {undo ? (
        <UndoDialog
          domain={domain}
          entry={undo}
          onClose={() => setUndo(null)}
          onApplied={() => {
            setNonce((n) => n + 1);
            onApplied();
          }}
        />
      ) : null}
    </section>
  );
}

function UndoDialog({ domain, entry, onClose, onApplied }: { domain: DnsDomain; entry: DnsHistoryEntry; onClose: () => void; onApplied: () => void }) {
  const [p, setP] = useState<DnsChangePreview | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);
  useEffect(() => {
    dnsApi.undo(domain.id, entry.seq).then(setP, (e: unknown) => setError(e instanceof Error ? e.message : String(e)));
  }, [domain.id, entry.seq]);
  const blocked = !p?.change_set || !!p.problems?.length;
  const apply = async () => {
    if (!p?.change_set) return;
    setBusy(true);
    setError("");
    try {
      await dnsApi.apply(domain.id, { ...p.change_set, expected_revision: p.revision });
      setDone(true);
      onApplied();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      open
      title={`Undo change #${entry.seq}`}
      onClose={onClose}
      dismissible={!busy}
      size="lg"
      footer={
        done ? (
          <button type="button" className="primary" onClick={onClose}>
            Done
          </button>
        ) : (
          <>
            <button type="button" onClick={onClose}>
              Cancel
            </button>
            <button type="button" className="primary" aria-disabled={blocked || busy || undefined} onClick={blocked || busy ? undefined : apply}>
              Apply undo
            </button>
          </>
        )
      }
    >
      {done ? (
        <Note tone="good">Undone. The domain is back to how this change found it.</Note>
      ) : !p && !error ? (
        <p className="muted">Working out what to put back…</p>
      ) : p ? (
        <>
          <p className="muted">This puts back the records as they were before the change.</p>
          {p.problems?.map((pr, i) => (
            <Note key={i} tone="bad">
              {pr.code === "revision_mismatch" ? `${pr.message}: a later change touched it, so this undo cannot put it back. Edit the record directly instead.` : pr.message}
            </Note>
          ))}
          <ul className="dns-diff-list">
            {p.items.map((it, i) => (
              <li key={i} className="dns-diff">
                <b>{fullName(it.name, domain.name)}</b> <span className="dns-type">{it.type}</span>
                {it.before && it.action !== "create" ? <p className="dns-old mono">− {it.before.values.join(", ")}</p> : null}
                {it.after && it.action !== "delete" ? <p className="dns-new mono">+ {it.after.values.join(", ")}</p> : null}
              </li>
            ))}
          </ul>
          <Warnings list={p.warnings} />
        </>
      ) : null}
      {error ? (
        <p className="form-error" role="alert">
          {error}
        </p>
      ) : null}
    </Dialog>
  );
}
