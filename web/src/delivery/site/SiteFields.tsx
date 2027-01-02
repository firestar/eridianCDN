// Delivery mode in the service editor (contract v51 section 10): the mode
// select with what it changes, and for a whole site the request body limit,
// the rate limit hint and DNS for the domains with its per-domain status.
// The host name sent to each upstream is chosen at the endpoint (HostChoice).

import { useId } from "react";
import type { ApiError } from "../../api/client";
import { Combobox, type ComboOption } from "../../components/Combobox";
import { Field, fieldError } from "../../setup";
import { splitList, type DeliveryService, type ValidationProblem } from "../api";
import type { EndpointRow, ServiceFormState } from "../serviceModel";
import { withMode } from "../serviceModel";
import { useDnsProviders } from "../ZoneDns";
import { FAMILIES, providerLabel, ttlOptions, type ZoneDnsFamilies } from "../zoneDns";
import { bodyProblem, bodyUnits, MODE_HELP, modeLabel, modeOf, MODES, siteProviderChoices, SUGGESTED_RATE, suggestRateLimit, type BodyUnit, type SiteFormState } from "./model";
import { SiteDnsList } from "./SiteDns";
import "./site.css";

const errAt = (e: ApiError | null, f: string) => fieldError(e, f) ?? fieldError(e, `spec.${f}`);
/** A preview error of the saved draft for exactly this field. */
const probAt = (problems: readonly ValidationProblem[] | undefined, field: string) =>
  (problems ?? []).find((p) => p.severity === "error" && p.field?.replace(/^spec\./, "") === field)?.message;

const kindTitle: Record<string, string> = {
  cloudflare: "Cloudflare",
  route53: "Route 53",
  azure_dns: "Azure DNS",
  google_dns: "Google Cloud DNS",
  rfc2136: "RFC 2136",
  eridian: "Eridian nameservers",
};

export interface SiteFieldsProps {
  f: ServiceFormState;
  up: (patch: Partial<ServiceFormState>) => void;
  error: ApiError | null;
  /** The saved draft's preview problems; undefined: no preview (a new service). */
  problems?: readonly ValidationProblem[] | undefined;
  /** The published service this draft changes; undefined: a new service. */
  live?: DeliveryService | undefined;
  /** May adopt a conflicting record from the status list. */
  edit?: boolean;
}

/** The mode select, and the whole-site settings when that mode is chosen. */
export function DeliveryModeFields({ f, up, error, problems, live, edit = true }: SiteFieldsProps) {
  const s = f.site;
  const set = (patch: Partial<SiteFormState>) => up({ site: { ...f.site, ...patch } });
  const site = s.mode === "site";
  const options = MODES.some((m) => m.value === s.mode) ? MODES : [...MODES, { value: s.mode, label: `${s.mode} (set outside the console)` }];
  const liveMode = live ? modeOf(live) : "";
  const switching = !!live && liveMode !== s.mode;
  return (
    <div className="st-mode">
      {/* The mode takes the whole row: its help says everything that changes and needs the width. */}
      <div className="form-grid st-mode-grid">
        <Field
          label="Delivery mode"
          hint={MODE_HELP[s.mode as "files" | "site"] ?? "This mode was set outside the console and is kept as it is."}
          error={errAt(error, "delivery.mode") ?? probAt(problems, "delivery.mode")}
        >
          {(p) => (
            <select {...p} value={s.mode} onChange={(e) => up(withMode(f, e.target.value))}>
              {options.map((m) => (
                <option key={m.value} value={m.value}>
                  {m.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        {site ? (
          <Field
            label="Largest request body"
            hint="Uploads and form posts above this are refused with 413 before the origin is asked. 1 KiB to 1 GiB; empty: 32 MiB."
            error={errAt(error, "delivery.max_body_bytes") ?? bodyProblem(s)}
          >
            {(p) => (
              <div className="st-size">
                <input {...p} type="number" inputMode="decimal" min={1} step="any" value={s.bodyValue} placeholder="32" onChange={(e) => set({ bodyValue: e.target.value })} />
                <select aria-label="Unit of the largest request body" value={s.bodyUnit} onChange={(e) => set({ bodyUnit: e.target.value as BodyUnit })}>
                  {bodyUnits(s.bodyUnit).map((u) => (
                    <option key={u.value} value={u.value}>
                      {u.label}
                    </option>
                  ))}
                </select>
              </div>
            )}
          </Field>
        ) : null}
      </div>
      {switching ? (
        <p className="notice st-switch" role="note">
          This changes the live service from <b>{modeLabel(liveMode)}</b> to <b>{modeLabel(s.mode)}</b>. Nothing changes while it is a draft: starting the rollout shows what the
          switch does to requests, the cache, DNS records and servers, and asks you to confirm.
        </p>
      ) : null}
      {site && suggestRateLimit(s, f.edge) ? (
        <div className="notice st-hint" role="note">
          <p>
            <b>Consider a rate limit.</b> In Whole site mode every request reaches your origin, POST included, so a flood is no longer absorbed by the cache. None is set.
          </p>
          <button type="button" className="small-btn" onClick={() => up({ edge: { ...f.edge, rateOn: true, rateRequests: f.edge.rateRequests || SUGGESTED_RATE.requests, rateWindow: SUGGESTED_RATE.window } })}>
            Add a limit of {SUGGESTED_RATE.requests} requests per minute per visitor
          </button>
          <span className="muted small">You can change or remove it under Access.</span>
        </div>
      ) : null}
      {site ? <SiteDnsFields f={f} set={set} error={error} problems={problems} live={live} edit={edit} /> : null}
    </div>
  );
}

function SiteDnsFields({
  f,
  set,
  error,
  problems,
  live,
  edit,
}: {
  f: ServiceFormState;
  set: (patch: Partial<SiteFormState>) => void;
  error: ApiError | null;
  problems: readonly ValidationProblem[] | undefined;
  live: DeliveryService | undefined;
  edit: boolean;
}) {
  const s = f.site;
  const { providers, error: providersError } = useDnsProviders();
  const domains = splitList(f.domains);
  const choices = siteProviderChoices(providers ?? [], domains);
  const chosen = choices.find((c) => c.provider.id === s.dnsProvider);
  const on = s.dnsProvider !== "";
  const adoptId = useId();
  const options: ComboOption[] = [
    { value: "", label: "Not kept by Eridian", hint: "I edit the DNS records myself" },
    ...choices.map((c) => ({
      value: c.provider.id,
      label: providerLabel(c.provider),
      hint: `${kindTitle[c.provider.kind] ?? c.provider.kind} · ${c.provider.id}`,
      // The stored provider stays selectable even when it no longer covers the domains.
      ...(c.covers || c.provider.id === s.dnsProvider ? {} : { disabled: true, reason: c.reason ?? "" }),
    })),
    ...(on && providers !== null && !chosen ? [{ value: s.dnsProvider, label: `${s.dnsProvider} (deleted)`, hint: "This DNS provider no longer exists" }] : []),
    ...(on && providers === null ? [{ value: s.dnsProvider, label: s.dnsProvider }] : []),
  ];
  const providerError =
    errAt(error, "delivery.dns.provider_id") ??
    errAt(error, "delivery.dns") ??
    probAt(problems, "delivery.dns.provider_id") ??
    (chosen && !chosen.covers ? `${chosen.provider.name} ${chosen.reason}. Choose a provider whose zones contain every domain.` : undefined) ??
    (providersError?.message || undefined);
  const liveDns = live && modeOf(live) === "site" && live.delivery?.dns ? live : undefined;
  return (
    <fieldset className="field st-group">
      <legend>DNS for the domains</legend>
      <p className="muted small">
        Let Eridian keep the address records of {domains.length ? <span className="mono">{domains.join(", ")}</span> : "the service's domains"} through a DNS provider. Each domain
        lists the edges that serve the site now. An edge that goes offline, is held or drains leaves the record, and comes back when it serves again.
      </p>
      <div className="form-grid">
        <Field
          label="DNS provider"
          hint={
            <>
              {providers === null ? "Loading DNS providers… " : providers.length === 0 ? "No DNS provider yet. " : "Type to search. Only providers whose zones contain every domain can be chosen. "}
              <a href="/accounts#dns" target="_blank" rel="noopener">
                Add DNS provider
              </a>
            </>
          }
          error={providerError}
        >
          {(p) => (
            <Combobox
              id={p.id}
              value={s.dnsProvider}
              onChange={(v) => set({ dnsProvider: v })}
              placeholder="Search DNS providers…"
              options={options}
              {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
              {...(p["aria-invalid"] ? { invalid: true } : {})}
            />
          )}
        </Field>
        {on ? (
          <>
            <Field label="TTL" hint="How long resolvers keep an answer. Lower: visitors leave an edge that was taken out sooner." error={errAt(error, "delivery.dns.ttl")}>
              {(p) => (
                <select {...p} value={s.dnsTtl} onChange={(e) => set({ dnsTtl: Number(e.target.value) })}>
                  {ttlOptions(s.dnsTtl).map((t) => (
                    <option key={t.value} value={t.value}>
                      {t.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Addresses" error={errAt(error, "delivery.dns.families")}>
              {(p) => (
                <select {...p} value={s.dnsFamilies} onChange={(e) => set({ dnsFamilies: e.target.value as ZoneDnsFamilies })}>
                  {FAMILIES.map((x) => (
                    <option key={x.value} value={x.value}>
                      {x.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          </>
        ) : null}
      </div>
      {on ? (
        <>
          <div className="st-adopt">
            <label className="check">
              <input type="checkbox" checked={s.dnsAdopt} aria-describedby={adoptId} onChange={(e) => set({ dnsAdopt: e.target.checked })} />
              Adopt existing records
            </label>
            <p id={adoptId} className="field-hint">
              Records already in DNS for these domains are replaced by Eridian's. Off: they are left alone and shown as a conflict, which you can adopt one by one.
            </p>
          </div>
          <h5 className="st-h">Status per domain</h5>
          {liveDns ? (
            <SiteDnsList s={liveDns} edit={edit} />
          ) : (
            <p className="muted small">
              {live ? "Shown here once the rollout of this draft is complete." : "Shown here and on the service page once the service is published."} Each domain is then in sync, in
              conflict (with an Adopt action) or in error.
            </p>
          )}
          <p className="muted small">Nothing outside these domains is touched. The records are removed when the service is unpublished, leaves Whole site mode or stops using a DNS provider.</p>
        </>
      ) : (
        <p className="muted small">
          {liveDns
            ? "Saving this stops Eridian keeping the records: the ones it created are removed and the domains are yours to point."
            : "DNS is yours: point the domains at the edges that serve the site, and take an edge out of DNS before you stop it."}
        </p>
      )}
    </fieldset>
  );
}

const HOST_CHOICES = [
  { value: "fixed", label: "A fixed name" },
  { value: "client", label: "The visitor's host name" },
] as const;

/**
 * Which Host an upstream gets, for one endpoint of a whole site: a fixed
 * name (the Host header field, empty for the URL's host) or the name the
 * visitor asked for. Files mode has only the fixed name.
 */
export function HostChoice({ r, domains, error, onChange }: { r: EndpointRow; domains: readonly string[]; error: string | undefined; onChange: (patch: Partial<EndpointRow>) => void }) {
  const client = r.hostFromClient;
  return (
    <Field
      label="Host name sent to the origin"
      hint={
        client
          ? `The origin sees the name the visitor asked for${domains.length ? ` (${domains.join(", ")})` : ""}. Its certificate is still checked against the URL's host.`
          : "The origin sees the name under Host header, or the URL's host when that is empty."
      }
      error={error}
    >
      {(p) => (
        <select {...p} value={client ? "client" : "fixed"} onChange={(e) => onChange({ hostFromClient: e.target.value === "client" })}>
          {HOST_CHOICES.map((c) => (
            <option key={c.value} value={c.value}>
              {c.label}
            </option>
          ))}
        </select>
      )}
    </Field>
  );
}
