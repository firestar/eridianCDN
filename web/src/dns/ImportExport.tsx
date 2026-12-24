// Import a zone file (pasted or from a file) or a provider's zone, preview
// first, then apply the change set the controller built.

import { useEffect, useMemo, useState } from "react";
import { Combobox, type ComboOption } from "../components/Combobox";
import { acmeDns, type DnsProvider } from "../delivery/acmeDns";
import { Dialog } from "../ui";
import { dnsApi } from "./api";
import type { DnsContext } from "./DnsPage";
import { kindName } from "./DomainView";
import { fullName, zoneFileLines } from "./model";
import { Note } from "./parts";
import { Warnings } from "./Review";
import { MAX_ZONE_FILE, type DnsChangePreview, type DnsDomain } from "./types";

export function ImportDialog({
  ctx,
  domain,
  revision,
  onClose,
  onApplied,
  initialSource,
}: {
  ctx: DnsContext;
  domain: DnsDomain;
  revision: number;
  onClose: () => void;
  onApplied: () => void;
  initialSource?: "zonefile" | "provider";
}) {
  const [source, setSource] = useState<"zonefile" | "provider">(initialSource ?? "zonefile");
  const [text, setText] = useState("");
  const [fileName, setFileName] = useState("");
  const [providerId, setProviderId] = useState("");
  const [mode, setMode] = useState<"merge" | "replace">("merge");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [preview, setPreview] = useState<DnsChangePreview | null>(null);
  const [done, setDone] = useState("");
  const providers = useProviders(domain.name);

  const run = async () => {
    setError("");
    setBusy(true);
    try {
      const p = await dnsApi.importPreview(domain.id, source === "zonefile" ? { source, content: text, mode } : { source, provider_id: providerId, mode });
      setPreview(p);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    if (!preview?.change_set) return;
    setBusy(true);
    setError("");
    try {
      const r = await dnsApi.apply(domain.id, { ...preview.change_set, expected_revision: preview.revision || revision });
      setDone(`Imported ${r.items.filter((i) => i.action !== "unchanged" && !i.error).length} record sets.`);
      onApplied();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const changes = preview?.items.filter((i) => i.action !== "unchanged") ?? [];
  const tooBig = new TextEncoder().encode(text).length > MAX_ZONE_FILE;
  const canPreview = source === "zonefile" ? text.trim() !== "" && !tooBig : providerId !== "";

  return (
    <Dialog
      open
      title={`Import into ${domain.name}`}
      size="lg"
      onClose={onClose}
      dismissible={!busy}
      footer={
        done ? (
          <button type="button" className="primary" onClick={onClose}>
            Done
          </button>
        ) : preview ? (
          <>
            <button type="button" onClick={() => setPreview(null)} disabled={busy}>
              Back
            </button>
            <button type="button" className="primary" onClick={apply} aria-disabled={busy || !changes.length || !!preview.problems?.length || undefined}>
              Apply import
            </button>
          </>
        ) : (
          <>
            <button type="button" onClick={onClose}>
              Cancel
            </button>
            <button type="button" className="primary" onClick={canPreview && !busy ? run : undefined} aria-disabled={!canPreview || busy || undefined}>
              Preview
            </button>
          </>
        )
      }
    >
      {done ? (
        <Note tone="good">{done}</Note>
      ) : preview ? (
        <>
          <p>
            {changes.length} record set{changes.length === 1 ? "" : "s"} change. Records kept by zones or certificates are never touched.
          </p>
          {preview.problems?.map((p, i) => (
            <Note key={i} tone="bad">
              {p.message}
            </Note>
          ))}
          <ul className="dns-diff-list dns-scroll-box">
            {changes.slice(0, 500).map((it, i) => (
              <li key={i} className={`dns-diff dns-diff-${it.action}`}>
                <b>{fullName(it.name, domain.name)}</b> <span className="dns-type">{it.type}</span>{" "}
                <span className="muted">{{ create: "add", update: "change", delete: "delete", unchanged: "" }[it.action]}</span>
                {it.before && it.action !== "create" ? <p className="dns-old mono">− {it.before.values.join(", ")}</p> : null}
                {it.after && it.action !== "delete" ? <p className="dns-new mono">+ {it.after.values.join(", ")}</p> : null}
              </li>
            ))}
          </ul>
          {changes.length > 500 ? <p className="muted">And {changes.length - 500} more.</p> : null}
          <Warnings list={preview.warnings} />
          <Warnings list={preview.skipped} title="Left out" />
        </>
      ) : (
        <div className="dns-form">
          <div className="field">
            <label htmlFor="dns-imp-src">Read records from</label>
            <select id="dns-imp-src" value={source} onChange={(e) => setSource(e.target.value as "zonefile" | "provider")}>
              <option value="zonefile">A zone file</option>
              <option value="provider">A DNS provider</option>
            </select>
          </div>
          {source === "zonefile" ? (
            <>
              <div className="field">
                <label htmlFor="dns-imp-file">Zone file</label>
                <input
                  id="dns-imp-file"
                  type="file"
                  accept=".zone,.txt,.db,text/plain,text/dns"
                  onChange={async (e) => {
                    const f = e.target.files?.[0];
                    if (!f) return;
                    setFileName(f.name);
                    setText(await f.text());
                  }}
                />
                <p className="field-hint">Or paste it below. Most providers can export one (BIND format).</p>
              </div>
              <div className="field">
                <label htmlFor="dns-imp-text">Zone file text{fileName ? ` (${fileName})` : ""}</label>
                <textarea id="dns-imp-text" rows={10} className="mono" value={text} onChange={(e) => setText(e.target.value)} spellCheck={false} placeholder={`$ORIGIN ${domain.name}.\n$TTL 3600\nwww  IN  A  192.0.2.10`} />
                <p className="field-hint">
                  {tooBig ? <span className="field-error">Larger than 4 MiB. </span> : null}
                  {text ? `${zoneFileLines(text)} lines with records.` : ""}
                </p>
              </div>
            </>
          ) : (
            <div className="field">
              <label htmlFor="dns-imp-prov">Provider</label>
              <Combobox id="dns-imp-prov" value={providerId} options={providers} onChange={setProviderId} placeholder="Search providers…" />
              <p className="field-hint">The provider's zone named {domain.name} is read. Its credential is never shown.</p>
            </div>
          )}
          <div className="field">
            <label htmlFor="dns-imp-mode">Records the source does not have</label>
            <select id="dns-imp-mode" value={mode} onChange={(e) => setMode(e.target.value as "merge" | "replace")}>
              <option value="merge">Keep them</option>
              <option value="replace">Delete them</option>
            </select>
          </div>
          {!ctx.canEdit ? <Note tone="warn">Your role cannot import.</Note> : null}
        </div>
      )}
      {error ? (
        <p className="form-error" role="alert">
          {error}
        </p>
      ) : null}
    </Dialog>
  );
}

/** DNS providers as combobox options; those holding the zone first, others disabled with the reason. */
export function useProviders(zone: string): ComboOption[] {
  const [list, setList] = useState<DnsProvider[]>([]);
  useEffect(() => {
    const ctl = new AbortController();
    acmeDns.providers(ctl.signal).then(
      (ps) => !ctl.signal.aborted && setList(ps),
      () => undefined,
    );
    return () => ctl.abort();
  }, []);
  return useMemo(
    () =>
      list
        .filter((p) => p.kind !== ("eridian" as string))
        .map((p) => {
          const has = !zone || p.zones.includes(zone);
          return {
            value: p.id,
            label: p.name,
            hint: `${kindName(p.kind)} · ${p.zones.join(", ")}`,
            ...(has ? {} : { disabled: true, reason: `does not hold ${zone}` }),
          };
        })
        .sort((a, b) => Number(!!a.disabled) - Number(!!b.disabled) || a.label.localeCompare(b.label)),
    [list, zone],
  );
}
