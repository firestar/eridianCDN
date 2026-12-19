import { useEffect, useId, useMemo, useRef, useState, type KeyboardEvent } from "react";
import type { Section } from "../nav";
import { navigate } from "../router";
import { navEntries, search } from "../search";

/**
 * Modal search (Ctrl/⌘+K or "/"). Native <dialog> gives the focus trap and
 * Escape handling; the input follows the ARIA 1.2 combobox pattern. allowed
 * hides sections the session cannot open.
 */
export function SearchDialog({ open, onClose, allowed }: { open: boolean; onClose: () => void; allowed?: (s: Section) => boolean }) {
  const ref = useRef<HTMLDialogElement>(null);
  const input = useRef<HTMLInputElement>(null);
  const returnFocus = useRef<Element | null>(null);
  const [query, setQuery] = useState("");
  const [active, setActive] = useState(0);
  const listId = useId();
  const entries = useMemo(() => navEntries(allowed), [allowed]);
  const hits = useMemo(() => search(query, entries, 12), [query, entries]);

  useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) {
      returnFocus.current = document.activeElement;
      setQuery("");
      setActive(0);
      d.showModal();
      input.current?.focus();
    } else if (!open && d.open) {
      d.close();
    }
  }, [open]);

  useEffect(() => setActive(0), [query]);

  const restore = () => {
    const el = returnFocus.current;
    if (el instanceof HTMLElement && el.isConnected) el.focus();
    returnFocus.current = null;
  };

  const go = (i: number) => {
    const hit = hits[i];
    if (!hit) return;
    returnFocus.current = null; // the route change moves focus to the new heading
    // Close synchronously so the browser's dialog focus restoration happens
    // before the route change focuses its target, not after.
    ref.current?.close();
    onClose();
    navigate(hit.entry.path);
  };

  const onKey = (e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === "ArrowDown") {
      e.preventDefault();
      setActive((a) => (hits.length ? (a + 1) % hits.length : 0));
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      setActive((a) => (hits.length ? (a - 1 + hits.length) % hits.length : 0));
    } else if (e.key === "Home" && hits.length) {
      setActive(0);
    } else if (e.key === "End" && hits.length) {
      setActive(hits.length - 1);
    } else if (e.key === "Enter") {
      e.preventDefault();
      go(active);
    }
  };

  const optionId = (i: number) => `${listId}-opt-${i}`;
  const expanded = query.trim() !== "";

  return (
    <dialog
      ref={ref}
      className="search-dialog"
      aria-label="Search console"
      onClose={() => {
        onClose();
        restore();
      }}
      onClick={(e) => {
        if (e.target === ref.current) onClose(); // backdrop click
      }}
    >
      <div className="search-box">
        <label htmlFor={`${listId}-input`} className="visually-hidden">
          Search sections and settings
        </label>
        <input
          ref={input}
          id={`${listId}-input`}
          type="search"
          role="combobox"
          aria-expanded={expanded}
          aria-controls={listId}
          aria-autocomplete="list"
          aria-activedescendant={expanded && hits.length ? optionId(active) : undefined}
          autoComplete="off"
          spellCheck={false}
          placeholder="Search sections, servers, shares…"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          onKeyDown={onKey}
        />
        <button type="button" className="ghost" onClick={onClose}>
          Close
        </button>
      </div>
      <ul id={listId} role="listbox" aria-label="Results" className="search-results" hidden={!expanded}>
        {hits.map((h, i) => (
          <li
            key={h.entry.id}
            id={optionId(i)}
            role="option"
            aria-selected={i === active}
            className={i === active ? "active" : undefined}
            onMouseMove={() => setActive(i)}
            onClick={() => go(i)}
          >
            <span className="hit-title">{h.entry.title}</span>
            <span className="hit-context">{h.entry.context}</span>
          </li>
        ))}
      </ul>
      <p className="search-status" role="status" aria-live="polite">
        {expanded ? (hits.length ? `${hits.length} result${hits.length === 1 ? "" : "s"}` : "No matches") : "Type to search. ↑↓ to choose, Enter to open, Esc to close."}
      </p>
    </dialog>
  );
}
