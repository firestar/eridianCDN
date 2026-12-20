// Modal dialog and the design's "review before apply" step.

import { useEffect, useId, useRef, type KeyboardEvent, type ReactNode } from "react";
import { trapTarget } from "./logic";

const FOCUSABLE =
  'a[href],button:not([disabled]),input:not([disabled]):not([type="hidden"]),select:not([disabled]),textarea:not([disabled]),[tabindex]:not([tabindex="-1"])';

function focusables(root: HTMLElement): HTMLElement[] {
  return Array.from(root.querySelectorAll<HTMLElement>(FOCUSABLE)).filter((el) => el.getClientRects().length > 0);
}

export interface DialogProps {
  open: boolean;
  title: string;
  /** Escape, the close button and a backdrop click all call this. */
  onClose: () => void;
  children?: ReactNode;
  /** Button row: secondary first, the primary action last. */
  footer?: ReactNode;
  /** md 630px (default), lg 880px. Full screen at phone width. */
  size?: "md" | "lg";
  /** false while a request is in flight: Escape, backdrop and close do nothing. */
  dismissible?: boolean;
}

/**
 * Modal over the console. Focus moves in on open (to [data-autofocus], else
 * the first control in the body, else the footer), Tab stays inside, Escape
 * closes, and focus returns to the element that opened it.
 */
export function Dialog({ open, title, onClose, children, footer, size = "md", dismissible = true }: DialogProps) {
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  const close = useRef(onClose);
  close.current = onClose;
  const canClose = useRef(dismissible);
  canClose.current = dismissible;

  useEffect(() => {
    const d = ref.current;
    if (!open || !d) return;
    const opener = document.activeElement;
    if (!d.open) d.showModal();
    const first =
      d.querySelector<HTMLElement>("[data-autofocus]") ??
      focusables(d.querySelector<HTMLElement>(".ui-dialog-body") ?? d)[0] ??
      focusables(d.querySelector<HTMLElement>(".ui-dialog-foot") ?? d)[0] ??
      d;
    first.focus();
    return () => {
      if (d.open) d.close();
      if (opener instanceof HTMLElement && opener.isConnected) opener.focus();
    };
  }, [open]);

  const requestClose = () => {
    if (canClose.current) close.current();
  };

  const onKeyDown = (e: KeyboardEvent<HTMLDialogElement>) => {
    const d = ref.current;
    if (e.key !== "Tab" || !d) return;
    const list = focusables(d);
    if (list.length === 0) {
      e.preventDefault();
      return;
    }
    const target = trapTarget(list.length, list.indexOf(document.activeElement as HTMLElement), e.shiftKey);
    if (target === null) return;
    e.preventDefault();
    list[target]?.focus();
  };

  return (
    <dialog
      ref={ref}
      className={`ui-dialog ui-dialog-${size}`}
      aria-modal="true"
      aria-labelledby={titleId}
      tabIndex={-1}
      onKeyDown={onKeyDown}
      onCancel={(e) => {
        // Escape: the parent owns `open`, so stop the native close and ask it.
        e.preventDefault();
        requestClose();
      }}
      onMouseDown={(e) => {
        if (e.target === ref.current) requestClose(); // backdrop
      }}
    >
      {open ? (
        <div className="ui-dialog-frame">
          <header className="ui-dialog-head">
            <h2 id={titleId}>{title}</h2>
            <button type="button" className="ghost icon-button" aria-label="Close" disabled={!dismissible} onClick={requestClose}>
              <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" aria-hidden="true" focusable="false">
                <path d="M6 6l12 12M18 6L6 18" />
              </svg>
            </button>
          </header>
          <div className="ui-dialog-body">{children}</div>
          {footer ? <footer className="ui-dialog-foot">{footer}</footer> : null}
        </div>
      ) : null}
    </dialog>
  );
}

export interface ReviewChange {
  label: string;
  /** Current value; omit for something being added. */
  before?: ReactNode;
  after: ReactNode;
}

export interface ReviewDialogProps {
  open: boolean;
  title: string;
  /** What will change, one row per setting. */
  changes: readonly ReviewChange[];
  /** Consequences: affected servers, traffic, anything that cannot be undone. */
  impact?: ReactNode;
  confirmLabel: string;
  /** Destructive action: the confirm button uses the danger style. */
  danger?: boolean;
  /** Request in flight: buttons disabled, dialog cannot be dismissed. */
  busy?: boolean;
  /** Failure from the last attempt, shown above the buttons. */
  error?: ReactNode;
  onConfirm: () => void;
  onClose: () => void;
  size?: "md" | "lg";
  /** Confirm is not allowed yet (e.g. an acknowledgement in impact is unticked): the button stays focusable but does nothing. */
  blocked?: boolean;
}

/** Review step before a change is applied: before → after per setting, impact, then confirm. */
export function ReviewDialog({ open, title, changes, impact, confirmLabel, danger, busy, error, onConfirm, onClose, size, blocked }: ReviewDialogProps) {
  const inert = busy || blocked;
  return (
    <Dialog
      open={open}
      title={title}
      onClose={onClose}
      size={size}
      dismissible={!busy}
      footer={
        // aria-disabled, not disabled: a disabled button drops keyboard focus
        // out of the dialog while the request runs.
        <>
          <button type="button" onClick={busy ? undefined : onClose} aria-disabled={busy || undefined}>
            Cancel
          </button>
          <button type="button" className={danger ? "danger" : "primary"} onClick={inert ? undefined : onConfirm} aria-disabled={inert || undefined} aria-busy={busy || undefined}>
            {busy ? <span className="spinner" aria-hidden="true" /> : null}
            {confirmLabel}
          </button>
        </>
      }
    >
      {changes.length > 0 ? (
        <dl className="ui-review">
          {changes.map((c, i) => (
            <div key={`${c.label}-${i}`} className="ui-review-row">
              <dt>{c.label}</dt>
              <dd>
                {c.before !== undefined && c.before !== null ? (
                  <>
                    <del>{c.before}</del>
                    <span className="ui-review-arrow" aria-hidden="true">
                      →
                    </span>
                    <span className="visually-hidden"> changes to </span>
                  </>
                ) : null}
                <ins>{c.after}</ins>
              </dd>
            </div>
          ))}
        </dl>
      ) : (
        <p className="muted">No settings change.</p>
      )}
      {impact ? (
        <div className={`ui-review-impact${danger ? " ui-review-impact-danger" : ""}`}>
          <p className="eyebrow">Impact</p>
          <div>{impact}</div>
        </div>
      ) : null}
      {error ? (
        <p className="form-error" role="alert">
          {error}
        </p>
      ) : null}
    </Dialog>
  );
}
