// Move a domain from a DNS provider to your servers: import, assign
// nameservers, compare answers, change at the registrar, done. Progress is
// saved in this browser, so the wizard can be left and resumed.

import { useEffect, useState } from "react";
import { Combobox } from "../components/Combobox";
import { MultiPick } from "../delivery/MultiPick";
import { linkHandler } from "../router";
import { StatusBadge, Stepper } from "../ui";
import { dnsApi } from "./api";
import { domainPath, type DnsContext } from "./DnsPage";
import { useProviders } from "./ImportExport";
import { fullName, nameserverWarnings, unsupportedReason } from "./model";
import { Note } from "./parts";
import { RegistrarPanel } from "./Registrar";
import { Warnings } from "./Review";
import type { DnsChangePreview, DnsDelegation, DnsDomain, DnsMoveCheck, DnsWarning } from "./types";

const STEPS = [
  { id: "import", label: "Import" },
  { id: "assign", label: "Nameservers" },
  { id: "compare", label: "Compare" },
  { id: "registrar", label: "Registrar" },
  { id: "done", label: "Done" },
] as const;
type StepId = (typeof STEPS)[number]["id"];

interface Saved {
  name: string;
  domainId?: string;
  providerId?: string;
  step: StepId;
  /** Records that lose Cloudflare proxying, kept for the last steps. */
  proxied?: DnsWarning[];
}

const KEY = "eridian.dns.move";
const load = (): Saved | null => {
  try {
    const s = localStorage.getItem(KEY);
    return s ? (JSON.parse(s) as Saved) : null;
  } catch {
    return null;
  }
};
const store = (s: Saved | null) => {
  try {
    if (s) localStorage.setItem(KEY, JSON.stringify(s));
    else localStorage.removeItem(KEY);
  } catch {
    // private mode: progress is not kept
  }
};

export function MoveWizard({ ctx }: { ctx: DnsContext }) {
  const [saved, setSaved] = useState<Saved | null>(load);
  const [resume, setResume] = useState(saved !== null);
  const update = (s: Saved | null) => {
    setSaved(s);
    store(s);
  };
  if (!ctx.canEdit) return <Note tone="warn">Your role can read DNS but not move domains.</Note>;
  if (resume && saved) {
    return (
      <section className="ui-card dns-pad dns-move">
        <h2>Continue moving {saved.name}?</h2>
        <p className="muted">You were at step “{STEPS.find((s) => s.id === saved.step)?.label}”. Nothing changed at the registrar unless you did it there.</p>
        <div className="actions">
          <button type="button" onClick={() => (update(null), setResume(false))}>
            Start over
          </button>
          <button type="button" className="primary" onClick={() => setResume(false)}>
            Continue
          </button>
        </div>
      </section>
    );
  }
  const s = saved ?? { name: "", step: "import" as StepId };
  const domain = s.domainId ? ctx.domains.find((d) => d.id === s.domainId) : undefined;
  const go = (step: StepId, patch: Partial<Saved> = {}) => update({ ...s, ...patch, step });
  return (
    <div className="dns-move dns-stack">
      <Stepper steps={STEPS} current={s.step} onStep={(id) => go(id as StepId)} label="Move steps" />
      {s.proxied?.length && s.step !== "import" && s.step !== "done" ? <ProxyLoss list={s.proxied} domain={s.name} /> : null}
      {s.step === "import" ? (
        <ImportStep ctx={ctx} saved={s} onDone={(patch) => go("assign", patch)} />
      ) : !domain ? (
        <Note tone="warn">The domain of this move is gone. Start over.</Note>
      ) : s.step === "assign" ? (
        <AssignStep ctx={ctx} domain={domain} onDone={() => go("compare")} />
      ) : s.step === "compare" ? (
        <CompareStep domain={domain} onDone={() => go("registrar")} />
      ) : s.step === "registrar" ? (
        <RegistrarStep ctx={ctx} domain={domain} onDone={() => go("done")} />
      ) : (
        <section className="ui-card dns-pad">
          <h2>{domain.name} is on your servers</h2>
          <p>The registrar points to your nameservers and they answer for the domain. You can cancel the old DNS provider's zone once a day or two has passed.</p>
          <div className="actions">
            <a className="button primary" href={domainPath(domain.id)} onClick={linkHandler(domainPath(domain.id))}>
              Open {domain.name}
            </a>
            <button type="button" onClick={() => update(null)}>
              Move another domain
            </button>
          </div>
        </section>
      )}
    </div>
  );
}

function ProxyLoss({ list, domain }: { list: DnsWarning[]; domain: string }) {
  return (
    <Note tone="warn">
      <b>
        {list.length} record{list.length === 1 ? "" : "s"} lose Cloudflare proxying.
      </b>{" "}
      Their real server address becomes public and traffic no longer passes through Cloudflare:
      <ul className="dns-plain-list">
        {list.map((w, i) => (
          <li key={i} className="mono">
            {w.name ? fullName(w.name, domain) : domain} {w.type}
          </li>
        ))}
      </ul>
    </Note>
  );
}

function ImportStep({ ctx, saved, onDone }: { ctx: DnsContext; saved: Saved; onDone: (patch: Partial<Saved>) => void }) {
  const [name, setName] = useState(saved.name);
  const [providerId, setProviderId] = useState(saved.providerId ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [preview, setPreview] = useState<{ p: DnsChangePreview; d: DnsDomain } | null>(null);
  const zone = name.trim().toLowerCase().replace(/\.$/, "");
  const providers = useProviders(zone);
  const existing = ctx.domains.find((d) => d.name === zone);
  const read = async () => {
    setError("");
    if (!zone.includes(".")) return setError("Enter a domain such as example.com.");
    if (!providerId) return setError("Choose the provider that holds it now.");
    if (existing && existing.backend !== "eridian")
      return setError(`${zone} is already listed here as a provider domain. Forget it first (Domain settings), then move it.`);
    setBusy(true);
    try {
      const d = existing ?? (await dnsApi.create({ name: zone, backend: "eridian", soa: {} }));
      ctx.reloadDomains();
      const p = await dnsApi.importPreview(d.id, { source: "provider", provider_id: providerId, mode: "merge" });
      setPreview({ p, d });
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    if (!preview) return;
    const proxied = [...(preview.p.warnings ?? []), ...preview.p.items.flatMap((i) => i.warnings ?? [])].filter((w) => w.code === "proxied_exposes_address");
    setBusy(true);
    setError("");
    try {
      if (preview.p.change_set && preview.p.items.some((i) => i.action !== "unchanged")) {
        await dnsApi.apply(preview.d.id, { ...preview.p.change_set, expected_revision: preview.p.revision });
      }
      ctx.reloadDomains();
      onDone({ name: zone, domainId: preview.d.id, providerId, proxied });
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  if (preview) {
    const changes = preview.p.items.filter((i) => i.action !== "unchanged");
    const proxied = [...(preview.p.warnings ?? []), ...preview.p.items.flatMap((i) => i.warnings ?? [])].filter((w) => w.code === "proxied_exposes_address");
    // Too few nameservers is expected here: they are chosen in the next step.
    const other = (preview.p.warnings ?? []).filter((w) => w.code !== "proxied_exposes_address" && w.code !== "few_nameservers");
    return (
      <section className="ui-card dns-pad">
        <h2>Records found at the provider</h2>
        <p className="muted">
          {changes.length} record set{changes.length === 1 ? "" : "s"} will be copied to {zone} on your servers. Nothing changes at the provider or for
          visitors yet.
        </p>
        {proxied.length ? <ProxyLoss list={proxied} domain={zone} /> : null}
        <ul className="dns-diff-list dns-scroll-box">
          {changes.map((it, i) => (
            <li key={i} className="dns-diff">
              <b>{fullName(it.name, zone)}</b> <span className="dns-type">{it.type}</span> <span className="mono">{it.after?.values.join(", ")}</span>
            </li>
          ))}
        </ul>
        <Warnings list={other} />
        <Warnings list={preview.p.skipped} title="Left out" />
        {preview.p.problems?.map((p, i) => (
          <Note key={i} tone="bad">
            {p.message}
          </Note>
        ))}
        <div className="actions dns-foot">
          <button type="button" onClick={() => setPreview(null)}>
            Back
          </button>
          <button type="button" className="primary" aria-disabled={busy || !!preview.p.problems?.length || undefined} onClick={busy || preview.p.problems?.length ? undefined : apply}>
            Copy the records
          </button>
        </div>
        {error ? (
          <p className="form-error" role="alert">
            {error}
          </p>
        ) : null}
      </section>
    );
  }
  return (
    <section className="ui-card dns-pad">
      <h2>Which domain, and where is it now?</h2>
      <p className="muted">Eridian reads the domain's records from your current DNS provider and copies them. Visitors notice nothing until the last step.</p>
      <div className="dns-form">
        <div className="field">
          <label htmlFor="dns-move-name">Domain</label>
          <input id="dns-move-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="example.com" spellCheck={false} autoComplete="off" />
        </div>
        <div className="field">
          <label htmlFor="dns-move-prov">Current DNS provider</label>
          <Combobox id="dns-move-prov" value={providerId} options={providers} onChange={setProviderId} placeholder="Search providers…" />
          <p className="field-hint">
            Only providers holding this exact domain can be chosen. If it is missing, add it under{" "}
            <a href="/accounts#dns" target="_blank" rel="noopener">
              Accounts › DNS providers
            </a>
            .
          </p>
        </div>
      </div>
      <div className="actions dns-foot">
        <button type="button" className="primary" aria-disabled={busy || undefined} onClick={busy ? undefined : read}>
          Read records
        </button>
      </div>
      {error ? (
        <p className="form-error" role="alert">
          {error}
        </p>
      ) : null}
    </section>
  );
}

function AssignStep({ ctx, domain, onDone }: { ctx: DnsContext; domain: DnsDomain; onDone: () => void }) {
  const [ids, setIds] = useState<string[]>(domain.nameserver_node_ids ?? []);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const usable = ctx.nameservers.filter((s) => !unsupportedReason(s));
  const warnings = nameserverWarnings(ids, ctx.nameservers, ctx.siteOf);
  const save = async () => {
    setBusy(true);
    setError("");
    try {
      if (JSON.stringify(ids) !== JSON.stringify(domain.nameserver_node_ids ?? [])) {
        await dnsApi.update(domain, { name: domain.name, backend: "eridian", nameserver_node_ids: ids, ...(domain.default_ttl ? { default_ttl: domain.default_ttl } : {}), soa: domain.soa ?? {} });
        ctx.reloadDomains();
      }
      onDone();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="ui-card dns-pad">
      <h2>Choose the servers that answer for {domain.name}</h2>
      <p className="muted">These become the domain's nameservers. Pick at least two, in different sites.</p>
      <div className="field">
        <label htmlFor="dns-move-ns">Nameservers</label>
        <MultiPick
          id="dns-move-ns"
          label="nameservers"
          values={ids}
          options={usable.map((s) => ({ value: s.node_id, label: s.node_name, hint: `${s.public_name} · ${(s.addresses ?? []).join(", ")}` }))}
          onChange={setIds}
          max={13}
        />
      </div>
      {warnings.map((w, i) => (
        <Note key={i} tone={w.level}>
          {w.text}
        </Note>
      ))}
      <div className="actions dns-foot">
        <button type="button" className="primary" aria-disabled={busy || ids.length === 0 || undefined} onClick={busy || !ids.length ? undefined : save}>
          Continue
        </button>
      </div>
      {error ? (
        <p className="form-error" role="alert">
          {error}
        </p>
      ) : null}
    </section>
  );
}

const moveText: Record<string, { tone: "good" | "warn" | "bad"; text: string }> = {
  same: { tone: "good", text: "Same" },
  different: { tone: "warn", text: "Different" },
  only_current: { tone: "warn", text: "Only at the provider" },
  only_eridian: { tone: "warn", text: "Only on your servers" },
  error: { tone: "bad", text: "No answer" },
};

function CompareStep({ domain, onDone }: { domain: DnsDomain; onDone: () => void }) {
  const [c, setC] = useState<DnsMoveCheck | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const run = async () => {
    setBusy(true);
    setError("");
    try {
      setC(await dnsApi.moveCheck(domain.id));
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  useEffect(() => {
    void run();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [domain.id]);
  const diff = c?.records.filter((r) => r.state !== "same") ?? [];
  return (
    <section className="ui-card dns-pad">
      <h2>Do your servers answer the same?</h2>
      <p className="muted">Eridian asks the current nameservers and yours for every record and compares the answers.</p>
      {busy ? <p aria-live="polite">Comparing…</p> : null}
      {c ? (
        <>
          <p aria-live="polite">
            <StatusBadge tone={c.ready ? "good" : "warn"}>{c.ready ? "Ready to move" : `${c.differing} difference${c.differing === 1 ? "" : "s"}`}</StatusBadge>{" "}
            <span className="muted small">
              {c.same} same · asked {c.current_ns.join(", ")} and {c.eridian_ns}
            </span>
          </p>
          {c.message ? <Note>{c.message}</Note> : null}
          {diff.length ? (
            <table className="dns-table">
              <caption className="visually-hidden">Differences</caption>
              <thead>
                <tr>
                  <th scope="col">Record</th>
                  <th scope="col">Now</th>
                  <th scope="col">Your servers</th>
                  <th scope="col">Result</th>
                </tr>
              </thead>
              <tbody>
                {diff.map((r, i) => (
                  <tr key={i}>
                    <td>
                      <span className="mono">{fullName(r.name, domain.name)}</span> <span className="dns-type">{r.type}</span>
                    </td>
                    <td className="mono">{r.current?.join(", ") || "—"}</td>
                    <td className="mono">{r.eridian?.join(", ") || "—"}</td>
                    <td>
                      <StatusBadge tone={moveText[r.state]?.tone ?? "warn"}>{moveText[r.state]?.text ?? r.state}</StatusBadge>
                      {r.error ? <span className="muted small"> {r.error}</span> : null}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : null}
          {diff.length ? (
            <p className="muted">
              Proxied Cloudflare records always differ (Cloudflare answers its own addresses). Fix other differences in{" "}
              <a href={domainPath(domain.id)} onClick={linkHandler(domainPath(domain.id))}>
                the records
              </a>{" "}
              and compare again, or continue if they are expected.
            </p>
          ) : null}
        </>
      ) : null}
      {error ? (
        <p className="form-error" role="alert">
          {error}
        </p>
      ) : null}
      <div className="actions dns-foot">
        <button type="button" onClick={busy ? undefined : run} aria-disabled={busy || undefined}>
          Compare again
        </button>
        <button type="button" className="primary" onClick={onDone}>
          Continue
        </button>
      </div>
    </section>
  );
}

function RegistrarStep({ ctx, domain, onDone }: { ctx: DnsContext; domain: DnsDomain; onDone: () => void }) {
  const [d, setD] = useState<DnsDelegation | null>(null);
  const [checking, setChecking] = useState(false);
  const [error, setError] = useState("");
  useEffect(() => {
    dnsApi.delegation(domain.id).then(setD, (e: unknown) => setError(e instanceof Error ? e.message : String(e)));
  }, [domain.id]);
  const check = async () => {
    setChecking(true);
    setError("");
    try {
      const r = await dnsApi.checkDelegation(domain.id);
      setD(r);
      ctx.reloadDomains();
      if (r.check?.state === "ok") onDone();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setChecking(false);
    }
  };
  if (!d) return error ? <Note tone="bad">{error}</Note> : <p className="muted">Loading…</p>;
  return (
    <>
      <RegistrarPanel domain={domain} data={d} canCheck={ctx.canEdit} checking={checking} onCheck={check} error={error} />
      <p className="muted">When the check says Working, the move is done. You can leave this page; the wizard remembers where you are.</p>
    </>
  );
}
