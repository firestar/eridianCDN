// Editors for the ST2 setting types (card ST2): durations, PEM text,
// string lists and object lists (cloud packages, remote targets, MCP
// clients, origin credential owners). Object lists edit one fieldset per
// entry; enums are selects, credentials searchable dropdowns.

import { useEffect, useMemo, useState } from "react";
import { api } from "../api/client";
import { Combobox, type ComboOption } from "../components/Combobox";
import { MultiPick } from "../delivery/MultiPick";
import { Field } from "../setup";
import type { JsonValue, SettingField, SettingKey } from "./api";

type Row = Record<string, JsonValue>;

function parseRows(text: string): Row[] {
  try {
    const v = JSON.parse(text || "[]") as unknown;
    return Array.isArray(v) ? (v.filter((x) => x && typeof x === "object" && !Array.isArray(x)) as Row[]) : [];
  } catch {
    return [];
  }
}

/** Stored credentials of kinds plus deprecated file credential names. */
export function useCredentialOptions(kinds: string[] | undefined, fileSource?: string): ComboOption[] {
  const [opts, setOpts] = useState<ComboOption[]>([]);
  const key = (kinds ?? []).join(",");
  useEffect(() => {
    if (!key) return;
    const ctl = new AbortController();
    const stored = Promise.all(
      key.split(",").map((kind) =>
        api
          .get<{ items: { id: string; name: string; kind: string }[] }>("/api/v1/credentials", { query: { kind }, signal: ctl.signal })
          .then((p) => p.items ?? [])
          .catch(() => []),
      ),
    );
    const files = fileSource
      ? api
          .get<{ items: { source: string; name: string; kind: string }[] }>("/api/v1/settings/file-credentials", { signal: ctl.signal })
          .then((p) => (p.items ?? []).filter((x) => x.source === fileSource))
          .catch(() => [])
      : Promise.resolve([]);
    Promise.all([stored, files]).then(([s, f]) => {
      if (ctl.signal.aborted) return;
      setOpts([
        ...s.flat().map((c) => ({ value: c.id, label: `${c.name} (stored, ${c.kind})`, hint: c.id })),
        ...f.map((c) => ({ value: c.name, label: `${c.name} (file, deprecated)`, hint: c.kind })),
      ]);
    });
    return () => ctl.abort();
  }, [key, fileSource]);
  return opts;
}

/** Customers as options (null when not wanted). */
function useCustomerOptions(want: boolean): ComboOption[] | null {
  const [opts, setOpts] = useState<ComboOption[]>([]);
  useEffect(() => {
    if (!want) return;
    const ctl = new AbortController();
    api
      .customers(ctl.signal)
      .then((cs) => !ctl.signal.aborted && setOpts(cs.map((c) => ({ value: c.id, label: c.name, hint: c.id }))))
      .catch(() => undefined);
    return () => ctl.abort();
  }, [want]);
  return want ? opts : null;
}

function FieldEditor({ k, f, value, onChange, error }: { k: SettingKey; f: SettingField; value: JsonValue | undefined; onChange: (v: JsonValue | undefined) => void; error?: string }) {
  const credOpts = useCredentialOptions(f.secret_kinds, k.key === "remote.targets" ? "remote" : undefined);
  const customers = useCustomerOptions(k.key === "origins.credentials" && f.name === "customers");
  const roles = k.key === "remote.targets" && f.name === "roles";
  const label = `${f.title}${f.required ? "" : " (optional)"}`;
  const hint = f.help ?? (customers || roles ? undefined : f.type === "string_list" ? "One per line." : undefined);
  return (
    <Field label={label} hint={hint} error={error}>
      {(p) => {
        if (f.secret_kinds?.length) {
          return <Combobox id={p.id} value={String(value ?? "")} options={[...(f.required ? [] : [{ value: "", label: "None" }]), ...credOpts]} onChange={(v) => onChange(v || undefined)} placeholder="Search credentials…" />;
        }
        if (customers || roles) {
          const vals = Array.isArray(value) ? value.map(String) : [];
          const opts = customers ?? ["agent", "lookup", "edge"].map((r) => ({ value: r, label: r }));
          return <MultiPick id={p.id ?? ""} label={f.title} values={vals} options={opts} onChange={(v) => onChange(v.length ? v : undefined)} placeholder={customers ? "Search customers…" : "Add a role…"} />;
        }
        switch (f.type) {
          case "enum":
            return (
              <select {...p} value={String(value ?? "")} onChange={(e) => onChange(e.target.value || undefined)}>
                {f.required ? (
                  <option value="" disabled>
                    Choose…
                  </option>
                ) : (
                  <option value="">Not set</option>
                )}
                {(f.options ?? []).map((o) => (
                  <option key={o} value={o}>
                    {o}
                  </option>
                ))}
              </select>
            );
          case "bool":
            return (
              <select {...p} value={value === true ? "true" : "false"} onChange={(e) => onChange(e.target.value === "true")}>
                <option value="true">On</option>
                <option value="false">Off</option>
              </select>
            );
          case "int":
            return <input {...p} type="number" inputMode="numeric" step={1} min={f.min} max={f.max} value={value === undefined ? "" : String(value)} onChange={(e) => onChange(e.target.value === "" ? undefined : Number(e.target.value))} />;
          case "string_list":
            return (
              <textarea
                {...p}
                rows={3}
                spellCheck={false}
                value={Array.isArray(value) ? value.join("\n") : ""}
                onChange={(e) => {
                  const items = e.target.value.split("\n");
                  onChange(items.length === 1 && items[0] === "" ? undefined : items);
                }}
              />
            );
          default:
            return <input {...p} type="text" spellCheck={false} maxLength={f.max_len ?? 256} value={String(value ?? "")} onChange={(e) => onChange(e.target.value === "" ? undefined : e.target.value)} />;
        }
      }}
    </Field>
  );
}

/** One fieldset per entry; text is the JSON list. errors by "[i].field". */
export function ObjectListEditor({ k, text, onChange, errors }: { k: SettingKey; text: string; onChange: (t: string) => void; errors: Record<string, string> }) {
  const rows = useMemo(() => parseRows(text), [text]);
  const fields = k.fields ?? [];
  const write = (next: Row[]) => {
    // Drop empty string-list lines before serializing.
    const clean = next.map((r) => {
      const o: Row = {};
      for (const [n, v] of Object.entries(r)) {
        if (v === undefined) continue;
        o[n] = Array.isArray(v) ? v.filter((x) => typeof x !== "string" || x.trim() !== "") : v;
      }
      return o;
    });
    onChange(JSON.stringify(clean));
  };
  const nameOf = (r: Row, i: number) => String(r.name ?? r.id ?? (r.os ? `${String(r.os)} ${String(r.arch ?? "")}` : "")) || `Entry ${i + 1}`;
  return (
    <div className="set-objlist">
      {rows.length === 0 ? <p className="muted small">No entries.</p> : null}
      {rows.map((r, i) => (
        <fieldset key={i} className="set-objrow">
          <legend>
            {nameOf(r, i)} <span className="muted small">(entry {i + 1})</span>
          </legend>
          {errors[`[${i}]`] ? (
            <p className="field-error" role="alert">
              {errors[`[${i}]`]}
            </p>
          ) : null}
          <div className="set-objfields">
            {fields.map((f) => (
              <FieldEditor
                key={f.name}
                k={k}
                f={f}
                value={r[f.name]}
                error={errors[`[${i}].${f.name}`]}
                onChange={(v) => write(rows.map((x, j) => (j === i ? { ...x, [f.name]: v as JsonValue } : x)))}
              />
            ))}
          </div>
          <div className="set-key-actions">
            <button type="button" onClick={() => write(rows.filter((_, j) => j !== i))} aria-label={`Remove ${nameOf(r, i)}`}>
              Remove
            </button>
          </div>
        </fieldset>
      ))}
      <button type="button" disabled={k.max_items !== undefined && rows.length >= k.max_items} onClick={() => write([...rows, {}])}>
        Add {k.title.toLowerCase().replace(/s$/, "")}
      </button>
    </div>
  );
}
