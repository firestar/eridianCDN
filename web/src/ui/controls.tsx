// Wizard steps, choice cards, meters, entry rows and the empty state.

import { useEffect, useId, useRef, type KeyboardEvent, type ReactNode } from "react";
import { linkHandler } from "../router";
import type { Tone } from "./components";
import { meterPercent, rovingIndex } from "./logic";

function cx(...parts: (string | false | null | undefined)[]): string {
  return parts.filter(Boolean).join(" ");
}

// ---- stepper ----

export interface Step {
  id: string;
  label: string;
}

export interface StepperProps {
  steps: readonly Step[];
  /** id of the step being worked on. */
  current: string;
  /** Makes finished steps buttons that go back to them. Later steps stay plain text. */
  onStep?: (id: string) => void;
  /** Accessible name; defaults to "Steps". */
  label?: string;
}

/** Numbered wizard steps (Add server, setup): done, current and upcoming. */
export function Stepper({ steps, current, onStep, label = "Steps" }: StepperProps) {
  const at = steps.findIndex((s) => s.id === current);
  return (
    <ol className="ui-stepper" aria-label={label} style={{ gridTemplateColumns: `repeat(${Math.max(1, steps.length)}, minmax(0, 1fr))` }}>
      {steps.map((s, i) => {
        const state = i < at ? "done" : i === at ? "current" : "todo";
        const body = (
          <>
            <span className="ui-step-num" aria-hidden="true">
              {state === "done" ? "✓" : i + 1}
            </span>
            <span className="ui-step-label">{s.label}</span>
            {state === "done" ? <span className="visually-hidden"> (done)</span> : null}
          </>
        );
        return (
          <li key={s.id} className={`ui-step ui-step-${state}`} aria-current={state === "current" ? "step" : undefined}>
            {onStep && state === "done" ? (
              <button type="button" onClick={() => onStep(s.id)}>
                {body}
              </button>
            ) : (
              <span>{body}</span>
            )}
          </li>
        );
      })}
    </ol>
  );
}

/** Segment bar for overall progress (the 5-segment setup bar): done, the one in progress, the rest. */
export function ProgressSegments({ total, done, label = "Progress" }: { total: number; done: number; label?: string }) {
  const n = Math.max(0, Math.floor(total));
  const d = Math.max(0, Math.min(n, Math.floor(done)));
  return (
    <div className="ui-segments" role="progressbar" aria-label={label} aria-valuemin={0} aria-valuemax={n} aria-valuenow={d} aria-valuetext={`${d} of ${n} done`}>
      {Array.from({ length: n }, (_, i) => (
        <span key={i} className={i < d ? "done" : i === d ? "current" : undefined} />
      ))}
    </div>
  );
}

// ---- choice cards ----

export interface ChoiceCardProps {
  title: string;
  description: ReactNode;
  icon?: ReactNode;
  selected: boolean;
  onSelect: () => void;
  disabled?: boolean;
  /** Small uppercase line above the title ("Recommended"). */
  eyebrow?: string;
}

/** One option of a ChoiceGroup: a large radio with a title and a description. */
export function ChoiceCard({ title, description, icon, selected, onSelect, disabled, eyebrow }: ChoiceCardProps) {
  const id = useId();
  return (
    <button
      type="button"
      role="radio"
      className="ui-choice"
      aria-checked={selected}
      aria-labelledby={`${id}-t`}
      aria-describedby={`${id}-d`}
      disabled={disabled}
      onClick={onSelect}
    >
      <span className="ui-choice-mark" aria-hidden="true" />
      {icon ? (
        <span className="ui-choice-icon" aria-hidden="true">
          {icon}
        </span>
      ) : null}
      {eyebrow ? <span className="eyebrow">{eyebrow}</span> : null}
      <b id={`${id}-t`}>{title}</b>
      <span id={`${id}-d`} className="ui-choice-desc">
        {description}
      </span>
    </button>
  );
}

/**
 * Radio group of ChoiceCards. One tab stop (the selected card, else the first
 * enabled one); arrow keys, Home and End move and select, as native radios do.
 */
export function ChoiceGroup({ label, children, columns }: { label: string; children: ReactNode; columns?: 2 | 3 }) {
  const ref = useRef<HTMLDivElement>(null);
  const id = useId();
  const radios = () => Array.from(ref.current?.querySelectorAll<HTMLButtonElement>('[role="radio"]') ?? []);

  // Roving tabindex, recomputed whenever the cards re-render.
  useEffect(() => {
    const all = radios();
    const stop = all.find((r) => r.getAttribute("aria-checked") === "true" && !r.disabled) ?? all.find((r) => !r.disabled);
    for (const r of all) r.tabIndex = r === stop ? 0 : -1;
  });

  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    const all = radios();
    const next = rovingIndex(
      e.key,
      all.indexOf(document.activeElement as HTMLButtonElement),
      all.map((r) => r.disabled),
    );
    if (next === null) {
      if (e.key.startsWith("Arrow") || e.key === "Home" || e.key === "End") e.preventDefault();
      return;
    }
    e.preventDefault();
    all[next]?.focus();
    all[next]?.click();
  };

  return (
    <div className="ui-choices-wrap">
      <p className="ui-choices-label" id={id}>
        {label}
      </p>
      <div ref={ref} className={cx("ui-choices", columns && `ui-choices-${columns}`)} role="radiogroup" aria-labelledby={id} onKeyDown={onKeyDown}>
        {children}
      </div>
    </div>
  );
}

// ---- meter ----

export interface MeterProps {
  value: number;
  max: number;
  label: string;
  /** Bar color; warn and bad mean "near or over the limit". */
  tone?: Tone;
  /** Text at the right; defaults to "value / max". */
  display?: string;
}

/** Labelled bar: usage against a quota, CPU, disk. */
export function Meter({ value, max, label, tone, display }: MeterProps) {
  const id = useId();
  const text = display ?? `${value.toLocaleString()} / ${max.toLocaleString()}`;
  return (
    <div className="ui-meter">
      <div className="ui-meter-head">
        <span id={id}>{label}</span>
        <strong className={tone && tone !== "accent" ? `tone-${tone}` : undefined}>{text}</strong>
      </div>
      <div className="ui-meter-track" role="meter" aria-labelledby={id} aria-valuemin={0} aria-valuemax={max} aria-valuenow={value} aria-valuetext={text}>
        <span className={tone ? `ui-meter-${tone}` : undefined} style={{ width: `${meterPercent(value, max)}%` }} />
      </div>
    </div>
  );
}

// ---- entry rows ----

export interface EntryRowProps {
  primary: ReactNode;
  secondary?: ReactNode;
  /** Right-aligned note: a time, a count, a badge. */
  meta?: ReactNode;
  /** Buttons at the far right. */
  actions?: ReactNode;
  /** Leading dot. Say the state in words in primary or meta as well. */
  tone?: Tone;
  /** In-console destination for the primary text. */
  to?: string;
}

/** Compact list row (alerts, automation rules). Use inside EntryList. */
export function EntryRow({ primary, secondary, meta, actions, tone, to }: EntryRowProps) {
  return (
    <li className="ui-entry">
      {tone ? <span className={`dot dot-${tone}`} aria-hidden="true" /> : null}
      <div className="ui-entry-main">
        <b>
          {to ? (
            <a href={to} onClick={linkHandler(to)}>
              {primary}
            </a>
          ) : (
            primary
          )}
        </b>
        {secondary ? <small>{secondary}</small> : null}
      </div>
      {meta ? <div className="ui-entry-meta">{meta}</div> : null}
      {actions ? <div className="actions ui-entry-actions">{actions}</div> : null}
    </li>
  );
}

/** List of EntryRow with rules between rows; sits flush inside a Card. */
export function EntryList({ label, children }: { label: string; children: ReactNode }) {
  return (
    <ul className="ui-entries" aria-label={label}>
      {children}
    </ul>
  );
}

// ---- empty state ----

export interface EmptyStateProps {
  title: string;
  /** One or two sentences: why it is empty and what to do next. */
  children?: ReactNode;
  /** The next step, usually one primary button. */
  action?: ReactNode;
  icon?: ReactNode;
}

/** Shown where a list or chart would be when there is nothing to show yet. */
export function EmptyState({ title, children, action, icon }: EmptyStateProps) {
  return (
    <div className="ui-empty">
      {icon ? (
        <span className="ui-empty-icon" aria-hidden="true">
          {icon}
        </span>
      ) : null}
      <p className="ui-empty-title">{title}</p>
      {children ? <div className="ui-empty-body">{children}</div> : null}
      {action ? <div className="ui-empty-action">{action}</div> : null}
    </div>
  );
}
