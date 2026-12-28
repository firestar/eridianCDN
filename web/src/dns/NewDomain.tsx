// Add a domain (hosted on your servers or at a DNS provider) and the
// domain settings dialog (default TTL, SOA, delete).

import { useState } from "react";
import { isApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { MultiPick } from "../delivery/MultiPick";
import { linkHandler, navigate } from "../router";
import { Dialog } from "../ui";
import { dnsApi } from "./api";
import { DNS, domainPath, type DnsContext } from "./DnsPage";
import { useProviders } from "./ImportExport";
import { fmtSeconds, isNameserverDomainRefusal, nameserverWarnings, unsupportedReason } from "./model";
import { Note } from "./parts";
import { UseForZones } from "./UseForZones";
import { MAX_TTL, MIN_TTL, type DnsBackend, type DnsDomain, type DnsSoa } from "./types";

const TTLS = [60, 300, 3600, 86400];

interface Errors {
  [field: string]: string;
}

function ttlField(v: string, custom: string): number {
  return v === "custom" ? Number(custom) : Number(v);
}

function apiErrors(e: unknown): Errors {
  if (!isApiError(e)) return { "": String(e) };
  const f = (e.field ?? "").replace(/\[\d+\]$/, "");
  return { [f || ""]: e.message };
}

export function NewDomainDialog({ ctx, onClose }: { ctx: DnsContext; onClose: () => void }) {
  const [name, setName] = useState("");
  const [backend, setBackend] = useState<DnsBackend>("eridian");
  const [providerId, setProviderId] = useState("");
  const [ids, setIds] = useState<string[]>([]);
  const [ttl, setTtl] = useState("0");
  const [ttlCustom, setTtlCustom] = useState("");
  const [soa, setSoa] = useState<DnsSoa>({});
  const [busy, setBusy] = useState(false);
  const [errors, setErrors] = useState<Errors>({});
  const zone = name.trim().toLowerCase().replace(/\.$/, "");
  const providers = useProviders(zone);
  const usable = ctx.nameservers.filter((s) => !unsupportedReason(s));
  const warnings = backend === "eridian" ? nameserverWarnings(ids, ctx.nameservers, ctx.siteOf) : [];

  const create = async () => {
    const e: Errors = {};
    if (!zone || !zone.includes(".")) e["name"] = "Enter a domain such as example.com.";
    if (backend === "provider" && !providerId) e["provider_id"] = "Choose the provider that holds this domain.";
    const t = ttlField(ttl, ttlCustom);
    if (!Number.isInteger(t) || (t !== 0 && (t < MIN_TTL || t > MAX_TTL))) e["default_ttl"] = `Between ${MIN_TTL} and ${MAX_TTL} seconds.`;
    setErrors(e);
    if (Object.keys(e).length) return;
    setBusy(true);
    try {
      const d = await dnsApi.create({
        name: zone,
        backend,
        ...(backend === "provider" ? { provider_id: providerId } : { nameserver_node_ids: ids }),
        ...(t ? { default_ttl: t } : {}),
        soa: backend === "eridian" ? cleanSoa(soa) : {},
      });
      ctx.reloadDomains();
      navigate(domainPath(d.id), { force: true });
    } catch (err) {
      setErrors(apiErrors(err));
    } finally {
      setBusy(false);
    }
  };
  const err = (f: string) =>
    errors[f] ? (
      <p className="field-error" id={`dns-new-${f}-e`}>
        {errors[f]}
      </p>
    ) : null;
  return (
    <Dialog
      open
      title="Add domain"
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose}>
            Cancel
          </button>
          <button type="button" className="primary" onClick={busy ? undefined : create} aria-disabled={busy || undefined}>
            Add domain
          </button>
        </>
      }
    >
      <div className="dns-form">
        <div className="field">
          <label htmlFor="dns-new-name">Domain</label>
          <input id="dns-new-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="example.com" spellCheck={false} autoComplete="off" aria-invalid={!!errors["name"]} aria-describedby={errors["name"] ? "dns-new-name-e" : undefined} />
          {err("name")}
        </div>
        <div className="field">
          <label htmlFor="dns-new-backend">Where its records live</label>
          <select id="dns-new-backend" value={backend} onChange={(e) => setBackend(e.target.value as DnsBackend)}>
            <option value="eridian">On your servers (they answer for it)</option>
            <option value="provider">At a DNS provider (edited from here)</option>
          </select>
          {err("backend")}
        </div>
        {backend === "provider" ? (
          <div className="field">
            <label htmlFor="dns-new-prov">Provider</label>
            <Combobox id="dns-new-prov" value={providerId} options={providers} onChange={setProviderId} placeholder="Search providers…" invalid={!!errors["provider_id"]} />
            <p className="field-hint">
              Only providers whose zones include this exact domain can be chosen. Add providers under{" "}
              <a href="/accounts#dns" target="_blank" rel="noopener">
                Accounts › DNS providers
              </a>
              .
            </p>
            {err("provider_id")}
          </div>
        ) : (
          <div className="field">
            <label htmlFor="dns-new-ns">Nameservers</label>
            <MultiPick
              id="dns-new-ns"
              label="nameservers"
              values={ids}
              options={usable.map((s) => ({ value: s.node_id, label: s.node_name, hint: `${s.public_name}${s.enabled ? "" : " · off"}` }))}
              onChange={setIds}
              max={13}
            />
            <p className="field-hint">Servers that answer for the domain. You can add them later.</p>
            {usable.length === 0 ? <Note tone="warn">No server can be a nameserver yet: turn the nameserver on and set a public name under Nameserver servers.</Note> : null}
            {ids.length ? warnings.map((w, i) => <Note key={i} tone={w.level}>{w.text}</Note>) : null}
            {err("nameserver_node_ids")}
          </div>
        )}
        <TtlField value={ttl} custom={ttlCustom} onValue={setTtl} onCustom={setTtlCustom} error={errors["default_ttl"]} />
        {backend === "eridian" ? <SoaFields soa={soa} onChange={setSoa} errors={errors} domain={zone || "example.com"} /> : null}
        {errors[""] ? (
          <p className="form-error" role="alert">
            {errors[""]}
          </p>
        ) : null}
      </div>
    </Dialog>
  );
}

function TtlField({ value, custom, onValue, onCustom, error }: { value: string; custom: string; onValue: (v: string) => void; onCustom: (v: string) => void; error?: string | undefined }) {
  return (
    <div className="field">
      <label htmlFor="dns-ttl">How long resolvers remember records (default)</label>
      <select id="dns-ttl" value={value} onChange={(e) => onValue(e.target.value)}>
        <option value="0">1 h (standard)</option>
        {TTLS.map((t) => (
          <option key={t} value={String(t)}>
            {fmtSeconds(t)}
          </option>
        ))}
        <option value="custom">Other…</option>
      </select>
      {value === "custom" ? <input aria-label="Seconds" inputMode="numeric" value={custom} onChange={(e) => onCustom(e.target.value)} placeholder="Seconds" /> : null}
      {error ? <p className="field-error">{error}</p> : null}
    </div>
  );
}

function cleanSoa(s: DnsSoa): DnsSoa {
  const out: DnsSoa = {};
  if (s.primary_ns?.trim()) out.primary_ns = s.primary_ns.trim();
  if (s.contact?.trim()) out.contact = s.contact.trim();
  for (const k of ["refresh", "retry", "expire", "negative_ttl"] as const) if (s[k]) out[k] = Number(s[k]);
  return out;
}

function SoaFields({ soa, onChange, errors, domain }: { soa: DnsSoa; onChange: (s: DnsSoa) => void; errors: Errors; domain: string }) {
  const num = (k: "refresh" | "retry" | "expire" | "negative_ttl", label: string, def: number) => (
    <div className="field">
      <label htmlFor={`dns-soa-${k}`}>{label}</label>
      <input id={`dns-soa-${k}`} inputMode="numeric" value={soa[k] ?? ""} placeholder={`${def} (default)`} onChange={(e) => onChange({ ...soa, [k]: e.target.value === "" ? undefined : Number(e.target.value) })} aria-invalid={!!errors[`soa.${k}`]} />
      {errors[`soa.${k}`] ? <p className="field-error">{errors[`soa.${k}`]}</p> : null}
    </div>
  );
  return (
    <details className="dns-adv">
      <summary>Advanced: SOA (zone settings for other nameservers)</summary>
      <div className="dns-form">
        <div className="field">
          <label htmlFor="dns-soa-primary">Primary nameserver</label>
          <input id="dns-soa-primary" value={soa.primary_ns ?? ""} onChange={(e) => onChange({ ...soa, primary_ns: e.target.value })} placeholder="the first nameserver (default)" />
          {errors["soa.primary_ns"] ? <p className="field-error">{errors["soa.primary_ns"]}</p> : null}
        </div>
        <div className="field">
          <label htmlFor="dns-soa-contact">Contact email</label>
          <input id="dns-soa-contact" type="email" value={soa.contact ?? ""} onChange={(e) => onChange({ ...soa, contact: e.target.value })} placeholder={`hostmaster@${domain} (default)`} />
          {errors["soa.contact"] ? <p className="field-error">{errors["soa.contact"]}</p> : null}
        </div>
        <div className="dns-two">
          {num("refresh", "Refresh (seconds)", 3600)}
          {num("retry", "Retry (seconds)", 600)}
          {num("expire", "Expire (seconds)", 1209600)}
          {num("negative_ttl", "Remember “no such name” (seconds)", 300)}
        </div>
      </div>
    </details>
  );
}

export function DomainSettingsDialog({ ctx, domain, onClose }: { ctx: DnsContext; domain: DnsDomain; onClose: () => void }) {
  const preset = !domain.default_ttl || TTLS.includes(domain.default_ttl);
  const [ttl, setTtl] = useState(preset ? String(domain.default_ttl ?? 0) : "custom");
  const [ttlCustom, setTtlCustom] = useState(preset ? "" : String(domain.default_ttl));
  const [soa, setSoa] = useState<DnsSoa>(domain.soa ?? {});
  const [busy, setBusy] = useState(false);
  const [errors, setErrors] = useState<Errors>({});
  const [del, setDel] = useState(false);
  const [sure, setSure] = useState(false);
  // The controller refused the delete because nameserver names are in this domain.
  const [refused, setRefused] = useState(false);
  const hosted = domain.backend === "eridian";
  // Automatic nameserver names live in this domain (v50): it cannot be deleted while it is chosen.
  const namesHere = refused || ctx.nameserverDomain?.id === domain.id;
  const nameservers = `${DNS}/servers`;
  const save = async () => {
    setBusy(true);
    setErrors({});
    try {
      const t = ttlField(ttl, ttlCustom);
      await dnsApi.update(domain, {
        name: domain.name,
        backend: domain.backend,
        ...(domain.provider_id ? { provider_id: domain.provider_id } : {}),
        ...(hosted ? { nameserver_node_ids: domain.nameserver_node_ids ?? [] } : {}),
        ...(t ? { default_ttl: t } : {}),
        soa: hosted ? cleanSoa(soa) : {},
      });
      ctx.reloadDomains();
      onClose();
    } catch (e) {
      setErrors(apiErrors(e));
    } finally {
      setBusy(false);
    }
  };
  const remove = async () => {
    setBusy(true);
    setErrors({});
    try {
      await dnsApi.remove(domain);
      ctx.reloadDomains();
      navigate(DNS, { force: true });
    } catch (e) {
      if (isApiError(e) && isNameserverDomainRefusal(e)) {
        setRefused(true);
        ctx.reloadNameservers();
      } else if (isApiError(e) && e.code === "revision_mismatch") {
        // Records or settings changed since the dialog opened: read the domain again so the next try names its current version.
        ctx.reloadDomains();
        ctx.reloadNameservers();
        setErrors({ "": `${domain.name} changed while this dialog was open. Try again.` });
      } else setErrors(apiErrors(e));
      setBusy(false);
    }
  };
  return (
    <Dialog
      open
      title={`Settings of ${domain.name}`}
      onClose={onClose}
      dismissible={!busy}
      footer={
        del ? (
          <>
            <button type="button" onClick={() => setDel(false)}>
              Back
            </button>
            {namesHere ? null : (
              <button type="button" className="danger" aria-disabled={!sure || busy || undefined} onClick={sure && !busy ? remove : undefined}>
                {hosted ? "Delete domain" : "Forget domain"}
              </button>
            )}
          </>
        ) : (
          <>
            <button type="button" className="danger" onClick={() => setDel(true)}>
              {hosted ? "Delete…" : "Forget…"}
            </button>
            <button type="button" onClick={onClose}>
              Cancel
            </button>
            <button type="button" className="primary" onClick={busy ? undefined : save} aria-disabled={busy || undefined}>
              Save
            </button>
          </>
        )
      }
    >
      {del && namesHere ? (
        <div className="dns-form">
          <Note tone="warn">
            <span role="alert">
              {domain.name} cannot be {hosted ? "deleted" : "forgotten"}: it is the nameserver domain, so Eridian names your nameservers in it (ns1.{domain.name}, ns2.
              {domain.name}, …). Choose another nameserver domain, or none, first.
            </span>{" "}
            <a
              href={nameservers}
              onClick={(e) => {
                onClose();
                linkHandler(nameservers)(e);
              }}
            >
              Open Nameservers
            </a>
          </Note>
        </div>
      ) : del ? (
        <div className="dns-form">
          <Note tone="bad">
            {hosted
              ? `Deleting removes every record and the history of ${domain.name}. Your nameservers stop answering for it, so it stops working if the registrar still points to them.`
              : `Eridian forgets ${domain.name}. Nothing changes at the provider.`}
          </Note>
          <label className="check">
            <input type="checkbox" checked={sure} onChange={(e) => setSure(e.target.checked)} /> I understand
          </label>
        </div>
      ) : (
        <div className="dns-form">
          <TtlField value={ttl} custom={ttlCustom} onValue={setTtl} onCustom={setTtlCustom} error={errors["default_ttl"]} />
          {hosted ? <SoaFields soa={soa} onChange={setSoa} errors={errors} domain={domain.name} /> : null}
          <UseForZones domain={domain} canEdit={ctx.canEdit} />
        </div>
      )}
      {errors[""] ? (
        <p className="form-error" role="alert">
          {errors[""]}
        </p>
      ) : null}
      {Object.entries(errors)
        .filter(([k]) => k && !["default_ttl"].includes(k) && !k.startsWith("soa."))
        .map(([k, v]) => (
          <p key={k} className="form-error" role="alert">
            {v}
          </p>
        ))}
    </Dialog>
  );
}
