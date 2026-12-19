// Shared console components (design system from the approved console design).
// Pages compose these instead of styling their own cards, tiles and tables;
// every class they use is defined in styles.css under "Design system".

import { forwardRef, useId, type ReactNode } from "react";
import { linkHandler } from "../router";
import { utcClock } from "./chartMath";

export type Tone = "good" | "warn" | "bad" | "muted" | "accent";

function cx(...parts: (string | false | null | undefined)[]): string {
  return parts.filter(Boolean).join(" ");
}

// ---- page header ----

export interface PageHeaderProps {
  title: string;
  /** One line under the title. */
  summary?: ReactNode;
  /** "← label" link above the title (detail pages). */
  back?: { to: string; label: string };
  /** Buttons on the right: secondary first, the primary (className "primary") last. */
  actions?: ReactNode;
}

/** Page title with primary and secondary actions. The ref receives route-change focus. */
export const PageHeader = forwardRef<HTMLHeadingElement, PageHeaderProps>(function PageHeader({ title, summary, back, actions }, ref) {
  return (
    <div className="page-head">
      <div className="page-head-main">
        {back ? (
          <a className="page-back" href={back.to} onClick={linkHandler(back.to)}>
            <span aria-hidden="true">← </span>
            {back.label}
          </a>
        ) : null}
        <h1 ref={ref} tabIndex={-1}>
          {title}
        </h1>
        {summary ? <p className="muted">{summary}</p> : null}
      </div>
      {actions ? (
        <div className="actions page-head-actions" role="group" aria-label="Page actions">
          {actions}
        </div>
      ) : null}
    </div>
  );
});

// ---- card ----

export interface CardProps {
  /** Heading text; omit for an untitled card. */
  title?: ReactNode;
  /** Heading element id (search and hash links focus "area-…" ids). */
  titleId?: string;
  /** Heading level: 2 for page areas (default), 3 for cards inside an area. */
  level?: 2 | 3;
  /** Small muted note beside the title, e.g. "UTC" or "Requests/s". */
  meta?: ReactNode;
  /** Buttons or links at the right of the header. */
  actions?: ReactNode;
  /** No body padding: tables, entry lists and charts run edge to edge. */
  flush?: boolean;
  /** Accessible name when there is no title. */
  label?: string;
  className?: string;
  children?: ReactNode;
}

/** Panel with a header row (title, meta, actions) and a body. */
export function Card({ title, titleId, level = 2, meta, actions, flush, label, className, children }: CardProps) {
  const auto = useId();
  const id = titleId ?? `${auto}-h`;
  const H = level === 2 ? "h2" : "h3";
  return (
    <section className={cx("ui-card", flush && "ui-card-flush", className)} aria-labelledby={title ? id : undefined} aria-label={title ? undefined : label}>
      {title || actions ? (
        <header className="ui-card-head">
          <div className="ui-card-title">
            {title ? (
              <H id={id} tabIndex={-1}>
                {title}
              </H>
            ) : null}
            {meta ? <span className="ui-card-meta">{meta}</span> : null}
          </div>
          {actions ? <div className="actions">{actions}</div> : null}
        </header>
      ) : null}
      <div className="ui-card-body">{children}</div>
    </section>
  );
}

// ---- KPI band ----

export interface KpiProps {
  label: string;
  /** The figure, already formatted ("484 / 500"). */
  value: ReactNode;
  /** Line under the figure ("13 offline · 3 unknown"). */
  sub?: ReactNode;
  /** Colors the figure; warn and bad mean "needs attention". */
  tone?: Tone;
  /** In-console destination: the tile becomes a link. */
  to?: string;
  /** Or an action: the tile becomes a button. */
  onClick?: () => void;
}

/** One tile of a KpiBand: label, large value, sub-line. Clickable with to or onClick. */
export function Kpi({ label, value, sub, tone, to, onClick }: KpiProps) {
  const body = (
    <>
      <span className="ui-kpi-label">
        {label}
        {to || onClick ? <span aria-hidden="true"> ↗</span> : null}
      </span>
      <strong className={cx("ui-kpi-value", tone && `tone-${tone}`)}>{value}</strong>
      {sub ? <small className="ui-kpi-sub">{sub}</small> : null}
    </>
  );
  if (to)
    return (
      <a className="ui-kpi" href={to} onClick={linkHandler(to)}>
        {body}
      </a>
    );
  if (onClick)
    return (
      <button type="button" className="ui-kpi" onClick={onClick}>
        {body}
      </button>
    );
  return <div className="ui-kpi">{body}</div>;
}

/** Joined row of Kpi tiles (four across, two at ≤1150px). */
export function KpiBand({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="ui-kpis" role="group" aria-label={label}>
      {children}
    </div>
  );
}

// ---- ranked bar list ----

export interface RankedItem {
  id: string;
  label: string;
  /** Sets the bar length relative to the largest value (or max). */
  value: number;
  /** Formatted value shown at the right; defaults to the number. */
  display?: string;
  /** In-console destination for the row. */
  to?: string;
}

/** Rows ordered as given, each with a proportional bar ("Busiest sites"). */
export function RankedBars({ items, max, label }: { items: readonly RankedItem[]; max?: number; label: string }) {
  const top = max ?? Math.max(0, ...items.map((i) => i.value));
  return (
    <ol className="ui-ranked" aria-label={label}>
      {items.map((it) => {
        const width = top > 0 ? Math.max(0, Math.min(100, (100 * it.value) / top)) : 0;
        const row = (
          <>
            <b>{it.label}</b>
            <span className="ui-ranked-value">{it.display ?? it.value.toLocaleString()}</span>
            <span className="ui-ranked-track" aria-hidden="true">
              <span style={{ width: `${width}%` }} />
            </span>
          </>
        );
        return (
          <li key={it.id}>
            {it.to ? (
              <a className="ui-ranked-row" href={it.to} onClick={linkHandler(it.to)}>
                {row}
              </a>
            ) : (
              <div className="ui-ranked-row">{row}</div>
            )}
          </li>
        );
      })}
    </ol>
  );
}

/** Label and value line under a ranked list ("Origin misses · 4,433 req/s"). */
export function StatLine({ label, value }: { label: string; value: ReactNode }) {
  return (
    <p className="ui-statline">
      <span>{label}</span>
      <strong>{value}</strong>
    </p>
  );
}

// ---- event stream ----

export interface StreamEvent {
  id: string;
  /** ISO time; shown as HH:MM:SS UTC. */
  time: string;
  tone?: Tone;
  title: ReactNode;
  detail?: ReactNode;
  /** In-console destination for the title. */
  to?: string;
}

/** One row: time, tone dot, title, detail. */
export function EventRow({ event }: { event: StreamEvent }) {
  const d = new Date(event.time);
  return (
    <li className="ui-event">
      <time dateTime={event.time} title={d.toLocaleString()}>
        {Number.isNaN(d.getTime()) ? "—" : utcClock(d)}
      </time>
      <span className={`dot dot-${event.tone ?? "muted"}`} aria-hidden="true" />
      <b>
        {event.to ? (
          <a href={event.to} onClick={linkHandler(event.to)}>
            {event.title}
          </a>
        ) : (
          event.title
        )}
      </b>
      {event.detail ? <span className="ui-event-detail">{event.detail}</span> : null}
    </li>
  );
}

/** Newest-first list of EventRow; log draws a rule between rows (history views). */
export function EventStream({ events, label, log }: { events: readonly StreamEvent[]; label: string; log?: boolean }) {
  return (
    <ol className={cx("ui-events", log && "ui-events-log")} aria-label={label}>
      {events.map((e) => (
        <EventRow key={e.id} event={e} />
      ))}
    </ol>
  );
}

// ---- status ----

/** Filled badge: tone plus text, never color alone. */
export function StatusBadge({ tone = "muted", children }: { tone?: Tone; children: ReactNode }) {
  return <span className={`badge badge-${tone}`}>{children}</span>;
}

/** Dot followed by its state in words. */
export function StatusDot({ tone = "muted", children }: { tone?: Tone; children: ReactNode }) {
  return (
    <span className="ui-status">
      <span className={`dot dot-${tone}`} aria-hidden="true" />
      {children}
    </span>
  );
}

// ---- segmented control ----

export interface SegOption<V extends string> {
  value: V;
  label: string;
}

/** Small pressed-button group (chart ranges: 15m / 1h / 24h). */
export function Segmented<V extends string>({
  label,
  options,
  value,
  onChange,
}: {
  label: string;
  options: readonly SegOption<V>[];
  value: V;
  onChange: (v: V) => void;
}) {
  return (
    <div className="ui-seg" role="group" aria-label={label}>
      {options.map((o) => (
        <button key={o.value} type="button" aria-pressed={o.value === value} onClick={() => onChange(o.value)}>
          {o.label}
        </button>
      ))}
    </div>
  );
}

// ---- data table ----

export interface Column<T> {
  id: string;
  header: ReactNode;
  cell: (row: T) => ReactNode;
  /** Right-aligned numeric column. */
  num?: boolean;
  /** Hidden at phone width. */
  optional?: boolean;
  /** Rendered as the row header (<th scope="row">). */
  rowHeader?: boolean;
}

export interface DataTableProps<T> {
  /** Accessible caption (visually hidden). */
  caption: string;
  columns: readonly Column<T>[];
  rows: readonly T[];
  rowKey: (row: T) => string;
  /** Shown instead of the table when there are no rows. */
  empty?: ReactNode;
  compact?: boolean;
  /** Highlights the row with this key. */
  selectedKey?: string;
}

/** Design table: uppercase head, hover rows, horizontal scroll inside its frame. */
export function DataTable<T>({ caption, columns, rows, rowKey, empty, compact, selectedKey }: DataTableProps<T>) {
  if (rows.length === 0 && empty) return <>{empty}</>;
  return (
    <div className="table-wrap">
      <table className={cx("table", compact && "compact")}>
        <caption className="visually-hidden">{caption}</caption>
        <thead>
          <tr>
            {columns.map((c) => (
              <th key={c.id} scope="col" className={cx(c.num && "num", c.optional && "col-opt") || undefined}>
                {c.header}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => {
            const key = rowKey(r);
            return (
              <tr key={key} aria-selected={selectedKey === undefined ? undefined : key === selectedKey}>
                {columns.map((c) => {
                  const cls = cx(c.num && "num", c.optional && "col-opt") || undefined;
                  return c.rowHeader ? (
                    <th key={c.id} scope="row" className={cls}>
                      {c.cell(r)}
                    </th>
                  ) : (
                    <td key={c.id} className={cls}>
                      {c.cell(r)}
                    </td>
                  );
                })}
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
