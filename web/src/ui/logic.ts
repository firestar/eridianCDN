// Pure helpers behind the interactive components (Dialog, Toast, ChoiceGroup,
// WorldMap, Meter). Kept free of React and the DOM so vitest covers them in
// the node environment.

import type { Tone } from "./components";

// ---- focus trap ----

/**
 * Tab inside a modal. count: focusable elements; index: the focused one
 * (-1 when focus is on none of them). Returns the index to focus when Tab
 * would leave the dialog, or null to let the browser move focus normally.
 */
export function trapTarget(count: number, index: number, shift: boolean): number | null {
  if (count <= 0) return null;
  if (index < 0 || index >= count) return shift ? count - 1 : 0;
  if (shift && index === 0) return count - 1;
  if (!shift && index === count - 1) return 0;
  return null;
}

// ---- roving focus (radio groups, map sites) ----

/**
 * Arrow-key target in a roving group. disabled[i] marks items to skip.
 * Arrows wrap; Home and End jump to the first and last enabled item.
 * Returns null for other keys or when no other enabled item exists.
 */
export function rovingIndex(key: string, index: number, disabled: readonly boolean[]): number | null {
  const n = disabled.length;
  if (n === 0) return null;
  const known = index >= 0 && index < n;
  let step: number;
  let from: number;
  let wrap = true;
  switch (key) {
    case "ArrowRight":
    case "ArrowDown":
      step = 1;
      from = known ? index : -1;
      break;
    case "ArrowLeft":
    case "ArrowUp":
      step = -1;
      from = known ? index : n;
      break;
    case "Home":
      step = 1;
      from = -1;
      wrap = false;
      break;
    case "End":
      step = -1;
      from = n;
      wrap = false;
      break;
    default:
      return null;
  }
  for (let i = 1; i <= n; i++) {
    let j = from + step * i;
    if (wrap) j = ((j % n) + n) % n;
    else if (j < 0 || j >= n) return null;
    if (!disabled[j]) return j === index ? null : j;
  }
  return null;
}

// ---- toasts ----

export interface ToastInput {
  tone?: Tone;
  title: string;
  detail?: string;
}

export interface ToastItem extends ToastInput {
  id: number;
}

export type ToastAction = { type: "push"; toast: ToastItem } | { type: "dismiss"; id: number };

/** Most toasts on screen; older ones drop off first. */
export const MAX_TOASTS = 4;

/** Newest last. Pushing a message already on screen replaces it instead of stacking a copy. */
export function toastReducer(state: readonly ToastItem[], action: ToastAction): readonly ToastItem[] {
  if (action.type === "dismiss") {
    return state.some((t) => t.id === action.id) ? state.filter((t) => t.id !== action.id) : state;
  }
  const t = action.toast;
  const rest = state.filter((x) => !(x.tone === t.tone && x.title === t.title && x.detail === t.detail));
  return [...rest, t].slice(-MAX_TOASTS);
}

/** Auto-dismiss delay: problems stay longer than confirmations. */
export function toastDuration(tone: Tone | undefined): number {
  return tone === "bad" || tone === "warn" ? 10_000 : 6_000;
}

// ---- meter ----

/** Fill percentage, clamped to 0–100; 0 when max is not positive. */
export function meterPercent(value: number, max: number): number {
  if (!Number.isFinite(value) || !Number.isFinite(max) || max <= 0) return 0;
  return Math.max(0, Math.min(100, (100 * value) / max));
}

// ---- world map ----

/** Equirectangular canvas: 1000 × 500 units for 360° × 180°. */
export const MAP_W = 1000;
export const MAP_H = 500;

export function hasCoords(s: { lat?: number | null; lon?: number | null }): s is { lat: number; lon: number } {
  return typeof s.lat === "number" && typeof s.lon === "number" && Number.isFinite(s.lat) && Number.isFinite(s.lon) && Math.abs(s.lat) <= 90 && Math.abs(s.lon) <= 180;
}

/** Latitude/longitude to map units: (-180°, 90°) is the top-left corner. */
export function project(lat: number, lon: number): { x: number; y: number } {
  return { x: ((lon + 180) / 360) * MAP_W, y: ((90 - lat) / 180) * MAP_H };
}

const r1 = (n: number) => Math.round(n * 10) / 10;

/** Closed SVG path through [lon, lat] points. */
export function outlinePath(points: readonly (readonly [number, number])[]): string {
  return (
    points
      .map(([lon, lat], i) => {
        const p = project(lat, lon);
        return `${i === 0 ? "M" : "L"}${r1(p.x)} ${r1(p.y)}`;
      })
      .join("") + "Z"
  );
}

/** Route arc between two projected points, bowed toward the top of the map. */
export function arcPath(a: { x: number; y: number }, b: { x: number; y: number }): string {
  const dx = b.x - a.x;
  const dy = b.y - a.y;
  const lift = Math.min(90, Math.hypot(dx, dy) * 0.22);
  const cx = (a.x + b.x) / 2;
  const cy = (a.y + b.y) / 2 - lift;
  return `M${r1(a.x)} ${r1(a.y)}Q${r1(cx)} ${r1(cy)} ${r1(b.x)} ${r1(b.y)}`;
}
