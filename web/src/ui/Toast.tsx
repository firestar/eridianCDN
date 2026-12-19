// Toasts: short confirmations and failures that do not need a decision.

import { createContext, useCallback, useContext, useEffect, useReducer, useRef, useState, type ReactNode } from "react";
import { toastDuration, toastReducer, type ToastInput, type ToastItem } from "./logic";

export type { ToastInput } from "./logic";

type ToastFn = (t: ToastInput) => void;

// Outside a provider (a component rendered on its own) toasts are dropped.
const ToastContext = createContext<ToastFn>(() => undefined);

/** `const toast = useToast(); toast({ tone: "good", title: "Saved" })`. */
export function useToast(): ToastFn {
  return useContext(ToastContext);
}

function Toast({ item, onDismiss }: { item: ToastItem; onDismiss: (id: number) => void }) {
  // Hover or focus holds the toast so it can be read or dismissed by hand.
  const [held, setHeld] = useState(false);
  useEffect(() => {
    if (held) return;
    const t = setTimeout(() => onDismiss(item.id), toastDuration(item.tone));
    return () => clearTimeout(t);
  }, [held, item.id, item.tone, onDismiss]);
  return (
    <li
      className={`ui-toast ui-toast-${item.tone ?? "accent"}`}
      onMouseEnter={() => setHeld(true)}
      onMouseLeave={() => setHeld(false)}
      onFocus={() => setHeld(true)}
      onBlur={() => setHeld(false)}
    >
      <span className={`dot dot-${item.tone ?? "accent"}`} aria-hidden="true" />
      <div className="ui-toast-text">
        <b>{item.title}</b>
        {item.detail ? <span>{item.detail}</span> : null}
      </div>
      <button type="button" className="ghost icon-button" aria-label={`Dismiss: ${item.title}`} onClick={() => onDismiss(item.id)}>
        <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" aria-hidden="true" focusable="false">
          <path d="M6 6l12 12M18 6L6 18" />
        </svg>
      </button>
    </li>
  );
}

/** Mount once around the app. Renders the polite live region toasts appear in. */
export function ToastProvider({ children }: { children: ReactNode }) {
  const [items, dispatch] = useReducer(toastReducer, []);
  const nextId = useRef(1);
  const toast = useCallback<ToastFn>((t) => dispatch({ type: "push", toast: { ...t, id: nextId.current++ } }), []);
  const dismiss = useCallback((id: number) => dispatch({ type: "dismiss", id }), []);
  return (
    <ToastContext.Provider value={toast}>
      {children}
      <div className="ui-toasts" role="region" aria-label="Notifications">
        <ol aria-live="polite" aria-relevant="additions text">
          {items.map((t) => (
            <Toast key={t.id} item={t} onDismiss={dismiss} />
          ))}
        </ol>
      </div>
    </ToastContext.Provider>
  );
}
