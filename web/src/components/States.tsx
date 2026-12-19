import type { ReactNode } from "react";
import type { ApiError } from "../api/client";

export function Icon({ d, size = 18 }: { d: string; size?: number }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.7"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      <path d={d} />
    </svg>
  );
}

export function Loading({ label = "Loading" }: { label?: string }) {
  return (
    <div className="state state-loading" role="status" aria-live="polite">
      <span className="spinner" aria-hidden="true" />
      <span>{label}…</span>
    </div>
  );
}

export function Empty({ title, children, action }: { title: string; children?: ReactNode; action?: ReactNode }) {
  return (
    <div className="state state-empty">
      <p className="state-title">{title}</p>
      {children ? <div className="state-body">{children}</div> : null}
      {action ? <div className="state-action">{action}</div> : null}
    </div>
  );
}

const titles: Record<string, string> = {
  unauthenticated: "Sign-in required",
  permission_denied: "You do not have access",
  not_found: "Not found",
  unavailable: "Controller unavailable",
  deadline_exceeded: "Request timed out",
  resource_exhausted: "Too many requests",
  revision_mismatch: "Changed by someone else",
  unsupported_schema: "Console and controller versions differ",
  not_implemented: "Not available in this build",
  canceled: "Request canceled",
};

export function errorTitle(e: ApiError): string {
  if (e.offline) return "Cannot reach the controller";
  return titles[e.code] ?? "Something went wrong";
}

export function ErrorState({ error, onRetry }: { error: ApiError; onRetry?: () => void }) {
  return (
    <div className="state state-error" role="alert">
      <p className="state-title">{errorTitle(error)}</p>
      <p className="state-body">
        {error.message}
        {error.field ? <> (field <code>{error.field}</code>)</> : null}
      </p>
      <p className="state-meta">
        <code>{error.code}</code>
        {error.status ? <> · HTTP {error.status}</> : null}
      </p>
      {onRetry && (error.retryable || error.offline || error.code === "internal") ? (
        <div className="state-action">
          <button type="button" onClick={onRetry}>
            Retry
          </button>
        </div>
      ) : null}
    </div>
  );
}
