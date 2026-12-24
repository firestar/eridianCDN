// useApi that keeps the last loaded data while it reloads, so a refresh
// after an apply never swaps the page for a spinner (which would drop open
// dialogs, focus and scroll positions).

import { useRef } from "react";
import type { ApiError } from "../api/client";
import { useApi } from "../hooks";

export interface Sticky<T> {
  data: T | undefined;
  /** The first load is running (no data yet). */
  loading: boolean;
  /** The last load failed (data may still hold an older result). */
  error: ApiError | null;
  reload: () => void;
}

export function useSticky<T>(fn: (signal: AbortSignal) => Promise<T>, deps: readonly unknown[]): Sticky<T> {
  const [load, reload] = useApi(fn, deps);
  const last = useRef<{ deps: readonly unknown[]; data: T } | null>(null);
  const same = last.current !== null && last.current.deps.length === deps.length && last.current.deps.every((d, i) => Object.is(d, deps[i]));
  if (load.state === "ready") last.current = { deps, data: load.data };
  const data = load.state === "ready" ? load.data : same ? last.current?.data : undefined;
  return { data, loading: load.state === "loading" && data === undefined, error: load.state === "error" ? load.error : null, reload };
}
