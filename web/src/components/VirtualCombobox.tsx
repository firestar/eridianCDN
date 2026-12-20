import { useEffect, useId, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { moveActive, needsMore, scrollToShow, windowRange, type NavKey } from "./virtual";

export interface VirtualOption {
  value: string;
  label: string;
  /** Secondary line (specs, IDs). */
  hint?: string;
  /** Right-aligned value, e.g. a price or "price loading". */
  badge?: string;
  /** Listed but not selectable; reason stays visible. */
  disabled?: boolean;
  reason?: string;
}

const NAV: NavKey[] = ["ArrowDown", "ArrowUp", "Home", "End", "PageDown", "PageUp"];

/**
 * Searchable, virtualized single-choice combobox (ARIA 1.2 combobox +
 * listbox) for option sets far too large to render at once: thousands of
 * instance sizes or images. Searching and paging happen on the server:
 * typing calls onQuery (debounced), scrolling near the end calls
 * onLoadMore. Only the rows in view are rendered; each carries
 * aria-setsize/aria-posinset so assistive technology announces the full
 * count. Disabled options can be reached and read (their reason is shown)
 * but not picked.
 */
export function VirtualCombobox({
  id,
  value,
  selectedLabel,
  options,
  total,
  hasMore,
  loading,
  onQuery,
  onLoadMore,
  onOpen,
  onChange,
  placeholder = "Search…",
  label = "Options",
  disabled,
  describedBy,
  invalid,
  rowHeight = 60,
  maxHeight = 320,
  empty = "No matches",
  footer,
}: {
  id?: string;
  value: string;
  /** Text shown in the closed input for the current value. */
  selectedLabel?: string;
  options: VirtualOption[];
  /** Matches on the server (may exceed options.length while paging). */
  total: number;
  hasMore: boolean;
  loading?: boolean;
  onQuery: (text: string) => void;
  onLoadMore: () => void;
  /** Called the first time the list opens (lazy loading). */
  onOpen?: () => void;
  onChange: (value: string, option: VirtualOption) => void;
  placeholder?: string;
  /** Accessible name of the listbox. */
  label?: string;
  disabled?: boolean;
  describedBy?: string;
  invalid?: boolean;
  rowHeight?: number;
  maxHeight?: number;
  empty?: string;
  footer?: ReactNode;
}) {
  const auto = useId();
  const inputId = id ?? `${auto}-input`;
  const listId = `${auto}-list`;
  const statusId = `${auto}-status`;
  const [open, setOpen] = useState(false);
  const [text, setText] = useState("");
  const [active, setActive] = useState(-1);
  const [scrollTop, setScrollTop] = useState(0);
  const list = useRef<HTMLUListElement>(null);
  const opened = useRef(false);
  const typed = useRef(false);

  const viewport = Math.min(maxHeight, Math.max(rowHeight, options.length * rowHeight));
  const win = windowRange(scrollTop, viewport, rowHeight, options.length);
  const page = Math.max(1, Math.floor(viewport / rowHeight) - 1);

  // Debounced server search while the user types.
  useEffect(() => {
    if (!typed.current) return;
    const t = setTimeout(() => onQuery(text.trim()), 250);
    return () => clearTimeout(t);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [text]);

  // New results start at the top.
  useEffect(() => {
    setActive(options.length ? Math.min(Math.max(active, -1), options.length - 1) : -1);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [options.length]);

  // Fetch the next page when the rendered window nears the loaded end.
  useEffect(() => {
    if (open && !loading && needsMore(win.end, options.length, hasMore)) onLoadMore();
  }, [open, loading, win.end, options.length, hasMore, onLoadMore]);

  const show = (i: number) => {
    const el = list.current;
    if (!el) return;
    const next = scrollToShow(i, el.scrollTop, viewport, rowHeight);
    if (next !== el.scrollTop) {
      el.scrollTop = next;
      setScrollTop(next);
    }
  };

  const openList = () => {
    if (disabled) return;
    if (!opened.current) {
      opened.current = true;
      onOpen?.();
    }
    setOpen(true);
  };
  const close = () => {
    setOpen(false);
    if (text) {
      setText("");
      typed.current = false;
      onQuery("");
    }
  };
  const pick = (o: VirtualOption | undefined) => {
    if (!o || o.disabled) return;
    onChange(o.value, o);
    close();
  };
  const onKey = (e: KeyboardEvent<HTMLInputElement>) => {
    if ((NAV as string[]).includes(e.key)) {
      if (!open && (e.key === "Home" || e.key === "End")) return; // caret movement in the closed input
      e.preventDefault();
      if (!open) {
        openList();
        return;
      }
      const next = moveActive(active, e.key as NavKey, options.length, page);
      setActive(next);
      show(next);
    } else if (e.key === "Enter") {
      if (open) {
        e.preventDefault();
        pick(options[active]);
      }
    } else if (e.key === "Escape") {
      if (open) {
        e.preventDefault();
        e.stopPropagation();
        close();
      }
    } else if (e.key === "Tab") {
      if (open) close();
    }
  };
  const optId = (i: number) => `${auto}-opt-${i}`;
  const status = loading
    ? "Loading…"
    : options.length === 0
      ? empty
      : `${total.toLocaleString("en-US")} match${total === 1 ? "" : "es"}${hasMore ? " · scroll for more" : ""}`;

  return (
    <div className="combo vcombo">
      <input
        id={inputId}
        type="text"
        role="combobox"
        aria-expanded={open}
        aria-controls={listId}
        aria-autocomplete="list"
        aria-activedescendant={open && active >= 0 && active < options.length ? optId(active) : undefined}
        aria-describedby={[describedBy, open ? statusId : ""].filter(Boolean).join(" ") || undefined}
        aria-invalid={invalid || undefined}
        autoComplete="off"
        spellCheck={false}
        disabled={disabled}
        placeholder={selectedLabel || placeholder}
        value={open ? text : (selectedLabel ?? "")}
        onFocus={openList}
        onClick={openList}
        onBlur={close}
        onChange={(e) => {
          typed.current = true;
          setText(e.target.value);
          setActive(0);
          if (list.current) list.current.scrollTop = 0;
          setScrollTop(0);
          openList();
        }}
        onKeyDown={onKey}
      />
      <div className="combo-pop" hidden={!open} onMouseDown={(e) => e.preventDefault()}>
        <ul
          id={listId}
          ref={list}
          role="listbox"
          aria-label={label}
          aria-busy={loading || undefined}
          className="combo-list vcombo-list"
          style={{ height: options.length ? viewport : undefined, maxHeight }}
          onScroll={(e) => setScrollTop(e.currentTarget.scrollTop)}
        >
          {win.top ? <li role="presentation" aria-hidden="true" style={{ height: win.top, padding: 0 }} /> : null}
          {options.slice(win.start, win.end).map((o, k) => {
            const i = win.start + k;
            return (
              <li
                key={o.value}
                id={optId(i)}
                role="option"
                aria-selected={o.value === value}
                aria-disabled={o.disabled || undefined}
                aria-setsize={Math.max(total, options.length)}
                aria-posinset={i + 1}
                className={[i === active ? "active" : "", o.disabled ? "disabled" : ""].filter(Boolean).join(" ") || undefined}
                style={{ height: rowHeight }}
                onMouseMove={() => setActive(i)}
                onClick={() => pick(o)}
              >
                <span className="vcombo-main">
                  <span className="vcombo-label">{o.label}</span>
                  {o.badge ? <span className="vcombo-badge">{o.badge}</span> : null}
                </span>
                {o.disabled && o.reason ? (
                  <span className="combo-hint vcombo-reason" title={o.reason}>
                    Unavailable: {o.reason}
                  </span>
                ) : o.hint ? (
                  <span className="combo-hint">{o.hint}</span>
                ) : null}
              </li>
            );
          })}
          {win.bottom ? <li role="presentation" aria-hidden="true" style={{ height: win.bottom, padding: 0 }} /> : null}
        </ul>
        <p className="combo-note" id={statusId} role="status" aria-live="polite">
          {status}
        </p>
        {footer}
      </div>
    </div>
  );
}
