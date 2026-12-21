// What the Settings rail list shows next to each section (unsaved edits,
// "Off", rollout still pending). The settings page writes it; the rail
// (App.tsx) reads it. Kept outside React state so the rail, which lives
// outside the page, re-renders without lifting the page's data up.

import { useSyncExternalStore } from "react";
import type { SettingSection } from "./api";

export interface SettingsNavState {
  /** Catalog sections once loaded (null: not loaded yet). */
  sections: SettingSection[] | null;
  /** Unsaved changed keys per section id. */
  unsaved: Record<string, number>;
  /** Sections whose feature is off (SMTP without host, ...). */
  off: string[];
  /** Servers not yet on the current revision (pending + failed). */
  pending: number;
}

let state: SettingsNavState = { sections: null, unsaved: {}, off: [], pending: 0 };
const subs = new Set<() => void>();

export function setSettingsNav(patch: Partial<SettingsNavState>): void {
  const next = { ...state, ...patch };
  if (JSON.stringify(next) === JSON.stringify(state)) return;
  state = next;
  subs.forEach((f) => f());
}

export function useSettingsNav(): SettingsNavState {
  return useSyncExternalStore(
    (cb) => {
      subs.add(cb);
      return () => subs.delete(cb);
    },
    () => state,
  );
}
