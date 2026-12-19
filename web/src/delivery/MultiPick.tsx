// Multi-choice picker for large option sets: a searchable Combobox adds
// an item (it stays empty and focused for the next), chosen items are
// listed as removable chips.

import { Combobox, type ComboOption } from "../components/Combobox";

export function MultiPick({
  id,
  label,
  values,
  options,
  onChange,
  placeholder,
  describedBy,
  invalid,
  max,
}: {
  id: string;
  label: string;
  values: string[];
  options: ComboOption[];
  onChange: (values: string[]) => void;
  placeholder?: string;
  describedBy?: string;
  invalid?: boolean;
  max?: number;
}) {
  const left = options.filter((o) => !values.includes(o.value));
  const name = (v: string) => options.find((o) => o.value === v)?.label ?? v;
  const full = max !== undefined && values.length >= max;
  return (
    <div className="multipick">
      <Combobox
        id={id}
        value=""
        options={left}
        disabled={full}
        placeholder={full ? `At most ${max}` : (placeholder ?? "Search to add…")}
        {...(describedBy ? { describedBy } : {})}
        {...(invalid ? { invalid } : {})}
        onChange={(v) => {
          if (v && !values.includes(v)) onChange([...values, v]);
        }}
      />
      {values.length ? (
        <ul className="chips chips-edit" aria-label={`Selected ${label}`}>
          {values.map((v) => (
            <li key={v}>
              <span>{name(v)}</span>
              <button type="button" className="chip-x" aria-label={`Remove ${name(v)}`} onClick={() => onChange(values.filter((x) => x !== v))}>
                ×
              </button>
            </li>
          ))}
        </ul>
      ) : null}
    </div>
  );
}
