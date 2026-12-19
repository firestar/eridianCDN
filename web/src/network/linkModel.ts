// Link policy form model (card 42c): pure helpers shared by the editor and
// its tests. Rates are entered in MiB/s like share bandwidth (empty or 0 =
// no cap); slow threshold and attempts may be left empty for the defaults.

import { mibs, parseMiBs } from "../shares/model";
import { LINK_LIMITS, type LinkPolicy, type LinkPolicySpec } from "./api";

export interface LinkForm {
  from: string;
  to: string;
  enabled: boolean;
  forward: string; // MiB/s
  reverse: string; // MiB/s
  slowMs: string;
  attempts: string;
  note: string;
}

export type LinkFormErrors = Partial<Record<keyof LinkForm, string>>;

/** Fleet default slow threshold (telemetry DefaultDegradedLatency). */
export const DEFAULT_SLOW_MS = 500;

export function emptyLinkForm(from = "", to = ""): LinkForm {
  return { from, to, enabled: true, forward: "", reverse: "", slowMs: "", attempts: "", note: "" };
}

export function formOf(p: LinkPolicy): LinkForm {
  return {
    from: p.from_node_id,
    to: p.to_node_id,
    enabled: p.enabled,
    forward: mibs(p.forward_bytes_per_second),
    reverse: mibs(p.reverse_bytes_per_second),
    slowMs: p.slow_ms ? String(p.slow_ms) : "",
    attempts: p.max_attempts ? String(p.max_attempts) : "",
    note: p.note ?? "",
  };
}

function intIn(text: string, min: number, max: number): number {
  const t = text.trim();
  if (t === "") return 0;
  if (!/^\d+$/.test(t)) return NaN;
  const v = Number(t);
  return v >= min && v <= max ? v : NaN;
}

/** Validates the form; spec is set only when there are no errors. */
export function specOf(f: LinkForm): { spec?: LinkPolicySpec; errors: LinkFormErrors } {
  const errors: LinkFormErrors = {};
  if (!f.from) errors.from = "Choose the first server.";
  if (!f.to) errors.to = "Choose the second server.";
  if (f.from && f.from === f.to) errors.to = "Choose two different servers.";
  const fwd = parseMiBs(f.forward);
  const rev = parseMiBs(f.reverse);
  const maxBps = LINK_LIMITS.maxMiBs * 1024 * 1024;
  if (Number.isNaN(fwd) || fwd > maxBps) errors.forward = `Enter MiB/s from 0 to ${LINK_LIMITS.maxMiBs}; empty means no cap.`;
  if (Number.isNaN(rev) || rev > maxBps) errors.reverse = `Enter MiB/s from 0 to ${LINK_LIMITS.maxMiBs}; empty means no cap.`;
  const slow = intIn(f.slowMs, 1, LINK_LIMITS.maxSlowMs);
  if (Number.isNaN(slow)) errors.slowMs = `Enter whole milliseconds from 1 to ${LINK_LIMITS.maxSlowMs}, or leave empty.`;
  const attempts = intIn(f.attempts, 1, LINK_LIMITS.maxAttempts);
  if (Number.isNaN(attempts)) errors.attempts = `Enter 1 to ${LINK_LIMITS.maxAttempts}, or leave empty.`;
  if (f.note.length > 256) errors.note = "At most 256 characters.";
  if (Object.keys(errors).length) return { errors };
  return {
    errors,
    spec: {
      from_node_id: f.from,
      to_node_id: f.to,
      enabled: f.enabled,
      forward_bytes_per_second: fwd,
      reverse_bytes_per_second: rev,
      slow_ms: slow,
      max_attempts: attempts,
      ...(f.note.trim() ? { note: f.note.trim() } : {}),
    },
  };
}

/** Maps API field errors onto form fields. */
export const apiField: Record<string, keyof LinkForm> = {
  from_node_id: "from",
  to_node_id: "to",
  forward_bytes_per_second: "forward",
  reverse_bytes_per_second: "reverse",
  slow_ms: "slowMs",
  max_attempts: "attempts",
  note: "note",
};

/** Key of the unordered node pair. */
export function pairKey(a: string, b: string): string {
  return a < b ? `${a}|${b}` : `${b}|${a}`;
}

/** Does the spec differ from the built-in behavior at all? */
export function isDefault(s: LinkPolicySpec): boolean {
  return s.enabled && !s.forward_bytes_per_second && !s.reverse_bytes_per_second && !s.slow_ms && !s.max_attempts;
}

export function rateText(bps: number): string {
  return bps ? `${mibs(bps)} MiB/s` : "No cap";
}

/** One-line summary seen from `from` -> `to` (either order of the policy). */
export function summary(p: LinkPolicySpec, from = p.from_node_id): string {
  const forward = from === p.from_node_id;
  const out = [p.enabled ? "Enabled" : "Disabled"];
  const fw = forward ? p.forward_bytes_per_second : p.reverse_bytes_per_second;
  const rv = forward ? p.reverse_bytes_per_second : p.forward_bytes_per_second;
  if (fw || rv) out.push(`→ ${rateText(fw)} · ← ${rateText(rv)}`);
  if (p.slow_ms) out.push(`slow ≥ ${p.slow_ms} ms`);
  if (p.max_attempts) out.push(`${p.max_attempts} attempts`);
  return out.join(" · ");
}
