// Shared pieces of the Operations, Automation and Alerts screens (card 38).

import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import type { ApiError } from "../api/client";
import type { MeridianEvent } from "../api/types";
import { linkHandler } from "../router";
import { when } from "../servers/common";
import { toApiError } from "../setup";
import type { Subject } from "./api";
import { actorLabel, eventSummary, subjectHref, subjectKindLabel, type Tone } from "./model";

export function Badge({ tone, children }: { tone: Tone; children: ReactNode }) {
  return <span className={`badge badge-${tone}`}>{children}</span>;
}

/** In-console link (client-side navigation for plain clicks). */
export function Link({ to, children, label }: { to: string; children: ReactNode; label?: string }) {
  return (
    <a href={to} onClick={linkHandler(to)} aria-label={label}>
      {children}
    </a>
  );
}

/** Link to the page showing a subject, or its kind and ID as text. */
export function SubjectLink({ subject, name }: { subject?: Subject | null | undefined; name?: string }) {
  if (!subject) return <span className="muted">—</span>;
  const href = subjectHref(subject);
  const text = (
    <>
      {subjectKindLabel(subject.kind)} <span className="mono small">{name ?? subject.id}</span>
    </>
  );
  return href ? <Link to={href}>{text}</Link> : <span>{text}</span>;
}

export interface Paged<T, P> {
  items: T[];
  first: P | null;
  cursor: string;
  loading: boolean;
  more: boolean;
  error: ApiError | null;
  loadMore: () => void;
  /** Reload the first page; quiet keeps the current list on screen meanwhile. */
  reload: (quiet?: boolean) => void;
}

/**
 * Newest-first cursor paging. fetch receives the before cursor (undefined
 * for the first page); the first page's whole document is kept (counts).
 */
export function usePaged<T, P extends { items: T[]; next_cursor?: string }>(
  fetch: (before: string | undefined, signal?: AbortSignal) => Promise<P>,
  deps: readonly unknown[],
): Paged<T, P> {
  const [items, setItems] = useState<T[]>([]);
  const [first, setFirst] = useState<P | null>(null);
  const [cursor, setCursor] = useState("");
  const [loading, setLoading] = useState(true);
  const [more, setMore] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  const quiet = useRef(false);
  const fetchRef = useRef(fetch);
  fetchRef.current = fetch;

  useEffect(() => {
    const ctl = new AbortController();
    if (!quiet.current) {
      setLoading(true);
      setItems([]);
      setFirst(null);
    }
    quiet.current = false;
    fetchRef.current(undefined, ctl.signal).then(
      (p) => {
        if (ctl.signal.aborted) return;
        setItems(p.items ?? []);
        setFirst(p);
        setCursor(p.next_cursor ?? "");
        setError(null);
        setLoading(false);
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        setError(toApiError(e));
        setLoading(false);
      },
    );
    return () => ctl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nonce, ...deps]);

  const loadMore = useCallback(() => {
    if (!cursor) return;
    setMore(true);
    fetchRef.current(cursor).then(
      (p) => {
        setItems((x) => [...x, ...(p.items ?? [])]);
        setCursor(p.next_cursor ?? "");
        setMore(false);
      },
      (e: unknown) => {
        setError(toApiError(e));
        setMore(false);
      },
    );
  }, [cursor]);
  const reload = useCallback((q = false) => {
    quiet.current = q;
    setNonce((n) => n + 1);
  }, []);
  return { items, first, cursor, loading, more, error, loadMore, reload };
}

export function MoreButton({ paged, label }: { paged: Pick<Paged<unknown, never>, "cursor" | "more" | "loadMore">; label: string }) {
  if (!paged.cursor) return null;
  return (
    <button type="button" onClick={paged.loadMore} disabled={paged.more}>
      {paged.more ? "Loading…" : `Show older ${label}`}
    </button>
  );
}

/** Redacted JSON document (payload, result). */
export function Json({ value, label }: { value: unknown; label: string }) {
  if (value === undefined || value === null) return null;
  return (
    <details className="json">
      <summary>{label}</summary>
      <pre className="mono small" tabIndex={0} aria-label={label}>
        {JSON.stringify(value, null, 2)}
      </pre>
    </details>
  );
}

/** Audit events as a list; subject links are shown unless hideSubject. */
export function EventList({
  events,
  label,
  hideSubject,
  userName,
  subjectName,
}: {
  events: MeridianEvent[];
  label: string;
  hideSubject?: boolean;
  userName?: (id: string) => string | undefined;
  /** Display name for a subject (e.g. a server name), when known. */
  subjectName?: (s: Subject) => string | undefined;
}) {
  return (
    <ol className="activity" aria-label={label}>
      {events.map((ev) => {
        const d = eventSummary(ev);
        return (
          <li key={ev.id}>
            <span className={d.bad ? "bad-text" : undefined}>
              <strong>{d.title}</strong>
            </span>
            {d.detail ? <span className="muted small"> · {d.detail}</span> : null}
            <span className="small">
              {hideSubject ? null : (
                <>
                  <SubjectLink subject={ev.subject} name={subjectName?.(ev.subject)} />
                  {" · "}
                </>
              )}
              <span className="muted">
                by {actorLabel(ev, userName)} · <code>{ev.type}</code>
              </span>
            </span>
            <time className="muted small" dateTime={ev.time}>
              {when(ev.time)}
            </time>
          </li>
        );
      })}
    </ol>
  );
}

/** Polite status line for completed actions. */
export function Notice({ text }: { text: string }) {
  if (!text) return null;
  return (
    <p className="ok-line" role="status" aria-live="polite">
      {text}
    </p>
  );
}

/** Tab strip addressed by hash (console search lands on tabs). */
export function Tabs({ label, tabs, current, hrefOf }: { label: string; tabs: readonly { id: string; title: string }[]; current: string; hrefOf: (id: string) => string }) {
  return (
    <nav className="tabs" aria-label={label}>
      {tabs.map((t) => {
        const href = hrefOf(t.id);
        return (
          <a key={t.id} href={href} aria-current={current === t.id ? "page" : undefined} onClick={linkHandler(href)}>
            {t.title}
          </a>
        );
      })}
    </nav>
  );
}
