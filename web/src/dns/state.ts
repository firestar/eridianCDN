// Per-domain editor state kept while the DNS page is open (and across
// reloads in sessionStorage): staged changes, text typed into record
// forms, the selected record, filters and the list's scroll position.
// Switching record, domain or phone pane never loses any of it.

import { useCallback, useSyncExternalStore } from "react";
import type { RecordForm, StagedMap } from "./model";

export interface Workspace {
  staged: StagedMap;
  /** Form text by record key ("+new" for a record being added). */
  forms: Record<string, RecordForm>;
  /** Revision the staged changes were made against. */
  revision: number;
  q: string;
  type: string;
  scroll: number;
  /** Controller problems of the last preview, by staged key (shown in the record panel). */
  problems?: Record<string, string[]>;
}

export const emptyWorkspace = (): Workspace => ({ staged: {}, forms: {}, revision: 0, q: "", type: "", scroll: 0, problems: {} });

const KEY = "eridian.dns.workspaces";
let all: Record<string, Workspace> = load();
const listeners = new Set<() => void>();

function load(): Record<string, Workspace> {
  try {
    const raw = globalThis.sessionStorage?.getItem(KEY);
    return raw ? (JSON.parse(raw) as Record<string, Workspace>) : {};
  } catch {
    return {};
  }
}

function save() {
  try {
    // Only what is worth keeping: domains with edits.
    const keep: Record<string, Workspace> = {};
    for (const [id, w] of Object.entries(all)) if (dirty(w)) keep[id] = { ...w, scroll: 0 };
    globalThis.sessionStorage?.setItem(KEY, JSON.stringify(keep));
  } catch {
    // storage full or blocked: edits stay in memory
  }
}

export function dirty(w: Workspace | undefined): boolean {
  return !!w && (Object.keys(w.staged).length > 0 || Object.keys(w.forms).length > 0);
}

export function getWorkspace(id: string): Workspace {
  return all[id] ?? emptyWorkspace();
}

export function updateWorkspace(id: string, fn: (w: Workspace) => Workspace): void {
  all = { ...all, [id]: fn(getWorkspace(id)) };
  save();
  listeners.forEach((l) => l());
}

export function dirtyDomains(): string[] {
  return Object.entries(all)
    .filter(([, w]) => dirty(w))
    .map(([id]) => id);
}

function subscribe(cb: () => void) {
  listeners.add(cb);
  return () => listeners.delete(cb);
}

/** The workspace of domain id and an updater. */
export function useWorkspace(id: string): [Workspace, (fn: (w: Workspace) => Workspace) => void] {
  const ws = useSyncExternalStore(subscribe, () => all[id] ?? EMPTY);
  const set = useCallback((fn: (w: Workspace) => Workspace) => updateWorkspace(id, fn), [id]);
  return [ws, set];
}

/** Ids of domains with unsaved edits (re-renders on change). */
export function useDirtyDomains(): string[] {
  const snap = useSyncExternalStore(subscribe, () => all);
  return Object.entries(snap)
    .filter(([, w]) => dirty(w))
    .map(([id]) => id);
}

const EMPTY = emptyWorkspace();
