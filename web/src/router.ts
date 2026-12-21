// Minimal history router. The Go console handler answers every non-asset
// path with index.html, so deep links and reloads work.

import { useSyncExternalStore, type MouseEvent } from "react";

const NAV_EVENT = "eridian:navigate";

export interface Location {
  path: string;
  hash: string;
  /** Query string without "?" (feature filters, e.g. /servers?site=…). */
  search: string;
}

let cached: Location | null = null;

function read(): Location {
  const path = window.location.pathname;
  const hash = window.location.hash.replace(/^#/, "");
  const search = window.location.search.replace(/^\?/, "");
  if (!cached || cached.path !== path || cached.hash !== hash || cached.search !== search) cached = { path, hash, search };
  return cached;
}

function subscribe(cb: () => void): () => void {
  window.addEventListener("popstate", cb);
  window.addEventListener(NAV_EVENT, cb);
  return () => {
    window.removeEventListener("popstate", cb);
    window.removeEventListener(NAV_EVENT, cb);
  };
}

export function useLocation(): Location {
  return useSyncExternalStore(subscribe, read);
}

/**
 * Leave guard: a page with unsaved edits returns false to stop an in-console
 * navigation (it then asks the user and calls navigate(to, { force: true })).
 * Back/forward and reloads are not stopped here; the page uses beforeunload.
 */
type LeaveGuard = (to: string) => boolean;
let guard: LeaveGuard | null = null;

export function setLeaveGuard(g: LeaveGuard | null): void {
  guard = g;
}

export function navigate(to: string, opts: { replace?: boolean; force?: boolean } = {}): void {
  const cur = window.location.pathname + window.location.search + window.location.hash;
  if (to === cur) return;
  if (!opts.force && !opts.replace && guard && !guard(to)) return;
  if (opts.replace) window.history.replaceState(null, "", to);
  else window.history.pushState(null, "", to);
  window.dispatchEvent(new Event(NAV_EVENT));
}

/** onClick for <a href>: client-side navigation for plain left clicks only. */
export function linkHandler(to: string, after?: () => void) {
  return (e: MouseEvent<HTMLAnchorElement>) => {
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    navigate(to);
    after?.();
  };
}
