import { useCallback, useEffect, useRef, useState } from "react";
import { api, ApiError, isApiError } from "./api/client";
import type { Health } from "./api/types";

export type Load<T> =
  | { state: "loading" }
  | { state: "ready"; data: T }
  | { state: "error"; error: ApiError };

function toApiError(e: unknown): ApiError {
  return isApiError(e) ? e : new ApiError("internal", e instanceof Error ? e.message : String(e), 0);
}

/** Runs fn on mount and on reload(); aborts in-flight work on unmount. */
export function useApi<T>(fn: (signal: AbortSignal) => Promise<T>, deps: readonly unknown[] = []) {
  const [load, setLoad] = useState<Load<T>>({ state: "loading" });
  const [nonce, setNonce] = useState(0);
  const fnRef = useRef(fn);
  fnRef.current = fn;

  useEffect(() => {
    const ctl = new AbortController();
    setLoad({ state: "loading" });
    fnRef.current(ctl.signal).then(
      (data) => !ctl.signal.aborted && setLoad({ state: "ready", data }),
      (e: unknown) => !ctl.signal.aborted && setLoad({ state: "error", error: toApiError(e) }),
    );
    return () => ctl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nonce, ...deps]);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  return [load, reload] as const;
}

export type Connection =
  | { kind: "connecting" }
  | { kind: "ok"; health: Health }
  | { kind: "degraded"; health: Health }
  | { kind: "unreachable"; error: ApiError; retryAt: number }
  | { kind: "offline" };

const POLL_MS = 15_000;
const BACKOFF_MS = [2_000, 5_000, 10_000];

/**
 * Polls /healthz. Backs off while unreachable, pauses while the browser
 * reports offline and rechecks immediately when it comes back or the tab
 * becomes visible.
 */
export function useConnection(): [Connection, () => void] {
  const [conn, setConn] = useState<Connection>(() =>
    typeof navigator !== "undefined" && navigator.onLine === false ? { kind: "offline" } : { kind: "connecting" },
  );
  const [tick, setTick] = useState(0);
  const failures = useRef(0);
  const check = useCallback(() => setTick((t) => t + 1), []);

  useEffect(() => {
    const ctl = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    if (!navigator.onLine) {
      setConn({ kind: "offline" });
      return () => ctl.abort();
    }
    api.health(ctl.signal).then(
      (health) => {
        if (ctl.signal.aborted) return;
        failures.current = 0;
        setConn(health.status === "ok" ? { kind: "ok", health } : { kind: "degraded", health });
        timer = setTimeout(check, health.status === "ok" ? POLL_MS : BACKOFF_MS[0]);
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        const wait = BACKOFF_MS[Math.min(failures.current, BACKOFF_MS.length - 1)] ?? POLL_MS;
        failures.current++;
        setConn({ kind: "unreachable", error: toApiError(e), retryAt: Date.now() + wait });
        timer = setTimeout(check, wait);
      },
    );
    return () => {
      ctl.abort();
      clearTimeout(timer);
    };
  }, [tick, check]);

  useEffect(() => {
    const online = () => check();
    const offline = () => setConn({ kind: "offline" });
    const visible = () => document.visibilityState === "visible" && check();
    window.addEventListener("online", online);
    window.addEventListener("offline", offline);
    document.addEventListener("visibilitychange", visible);
    return () => {
      window.removeEventListener("online", online);
      window.removeEventListener("offline", offline);
      document.removeEventListener("visibilitychange", visible);
    };
  }, [check]);

  return [conn, check];
}

/** True while the viewport is at or below the mobile breakpoint. */
export function useMedia(query: string): boolean {
  const [match, setMatch] = useState(() => window.matchMedia(query).matches);
  useEffect(() => {
    const mql = window.matchMedia(query);
    const on = () => setMatch(mql.matches);
    on();
    mql.addEventListener("change", on);
    return () => mql.removeEventListener("change", on);
  }, [query]);
  return match;
}
