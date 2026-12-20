import { useEffect, useId, useMemo, useRef, useState, type KeyboardEvent } from "react";

export interface ComboOption {
  value: string;
  label: string;
  /** Secondary text, also searched (e.g. an ID). */
  hint?: string;
  /** Listed but not selectable; reason stays visible (e.g. an opt-in region not enabled). */
  disabled?: boolean;
  reason?: string;
}

const SHOWN = 50;

/**
 * Searchable single-choice dropdown (ARIA 1.2 combobox + listbox) for option
 * sets that can grow large: sites, groups, shares, remote targets. Typing
 * filters by label and hint; arrows move, Enter picks, Escape restores.
 */
export function Combobox({
  id,
  value,
  options,
  onChange,
  placeholder = "Search…",
  disabled,
  describedBy,
  invalid,
}: {
  id?: string;
  value: string;
  options: ComboOption[];
  onChange: (value: string) => void;
  placeholder?: string;
  disabled?: boolean;
  describedBy?: string;
  invalid?: boolean;
}) {
  const auto = useId();
  const inputId = id ?? `${auto}-input`;
  const listId = `${auto}-list`;
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [active, setActive] = useState(0);
  const list = useRef<HTMLUListElement>(null);
  const selected = options.find((o) => o.value === value);

  const hits = useMemo(() => {
    const q = query.trim().toLowerCase();
    return q ? options.filter((o) => o.label.toLowerCase().includes(q) || (o.hint ?? "").toLowerCase().includes(q)) : options;
  }, [options, query]);
  const shown = hits.slice(0, SHOWN);

  useEffect(() => setActive(0), [query, open]);
  useEffect(() => {
    if (!open) return;
    list.current?.querySelector<HTMLElement>(`[data-i="${active}"]`)?.scrollIntoView({ block: "nearest" });
  }, [active, open]);

  const pick = (o: ComboOption | undefined) => {
    if (!o || o.disabled) return;
    onChange(o.value);
    setOpen(false);
    setQuery("");
  };
  const onKey = (e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === "ArrowDown") {
      e.preventDefault();
      if (!open) setOpen(true);
      else setActive((a) => (shown.length ? (a + 1) % shown.length : 0));
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      if (open) setActive((a) => (shown.length ? (a - 1 + shown.length) % shown.length : 0));
    } else if (e.key === "Home" && open) {
      setActive(0);
    } else if (e.key === "End" && open) {
      setActive(Math.max(0, shown.length - 1));
    } else if (e.key === "Enter") {
      if (open) {
        e.preventDefault();
        pick(shown[active]);
      }
    } else if (e.key === "Escape") {
      if (open) {
        e.preventDefault();
        e.stopPropagation();
        setOpen(false);
        setQuery("");
      }
    }
  };
  const optId = (i: number) => `${auto}-opt-${i}`;

  return (
    <div className="combo">
      <input
        id={inputId}
        type="text"
        role="combobox"
        aria-expanded={open}
        aria-controls={listId}
        aria-autocomplete="list"
        aria-activedescendant={open && shown.length ? optId(active) : undefined}
        aria-describedby={describedBy}
        aria-invalid={invalid || undefined}
        autoComplete="off"
        spellCheck={false}
        disabled={disabled}
        placeholder={selected ? selected.label : placeholder}
        value={open ? query : (selected?.label ?? "")}
        onFocus={() => setOpen(true)}
        onClick={() => setOpen(true)}
        onBlur={() => {
          setOpen(false);
          setQuery("");
        }}
        onChange={(e) => {
          setQuery(e.target.value);
          setOpen(true);
        }}
        onKeyDown={onKey}
      />
      <div className="combo-pop" hidden={!open} onMouseDown={(e) => e.preventDefault()}>
        <ul id={listId} ref={list} role="listbox" aria-label="Options" className="combo-list">
          {shown.map((o, i) => (
            <li
              key={o.value || "__empty"}
              id={optId(i)}
              data-i={i}
              role="option"
              aria-selected={o.value === value}
              aria-disabled={o.disabled || undefined}
              className={[i === active ? "active" : "", o.disabled ? "disabled" : ""].filter(Boolean).join(" ") || undefined}
              onMouseMove={() => setActive(i)}
              onClick={() => pick(o)}
            >
              <span>{o.label}</span>
              {o.disabled && o.reason ? (
                <span className="combo-hint vcombo-reason">Unavailable: {o.reason}</span>
              ) : o.hint ? (
                <span className="combo-hint">{o.hint}</span>
              ) : null}
            </li>
          ))}
        </ul>
        {shown.length === 0 || hits.length > SHOWN ? (
          <p className="combo-note" role="status">
            {shown.length === 0 ? "No matches" : `${hits.length - SHOWN} more · keep typing to narrow`}
          </p>
        ) : null}
      </div>
    </div>
  );
}
