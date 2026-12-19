// Services: publish a share folder or proxy origin on edges (cards 11,
// 26, 27). Replication alone never publishes; this form is the explicit
// step. Changes to a published service go through a draft and a staged
// rollout (Rollouts tab).

import { useEffect, useRef, useState } from "react";
import { can } from "../access";
import type { ApiError } from "../api/client";
import type { FleetNode, Session } from "../api/types";
import { Empty, Loading } from "../components/States";
import { linkHandler, navigate } from "../router";
import { ConfirmButton, type Labels } from "../servers/common";
import { InlineError, toApiError } from "../setup";
import { delivery, targetStateText, type Certificate, type DeliveryService, type ServiceResolution } from "./api";
import type { DeliveryData } from "./DeliveryPage";
import { ServiceForm, useEdges } from "./ServiceForm";
import { emptyForm, originSummary, serviceHref, toRequest } from "./serviceModel";

export const rolloutsHref = (draftId: string) => `/delivery?draft=${encodeURIComponent(draftId)}#rollouts`;

export function ServicesView({ session, labels, data, focusId = "" }: { session: Session; labels: Labels; data: DeliveryData; focusId?: string }) {
  const edit = can(session, "service.edit");
  const edges = useEdges();
  return (
    <div className="stack wide">
      <h2 id="area-services" tabIndex={-1}>
        Services
      </h2>
      <p className="muted">
        A service publishes a share folder or proxy origin under domains and a path prefix on the edges it targets. Share services are
        served only by edges holding a membership of the share; every target must be released for delivery.
      </p>
      {edit ? <PublishForm labels={labels} certificates={data.certificates} edges={edges.nodes} onDone={data.reload} /> : null}
      <InlineError error={edges.error} />
      <section className="panel stack wide" aria-labelledby="services-list-h">
        <h3 id="services-list-h">
          Published services <span className="muted small">({data.services.length})</span>
        </h3>
        {!data.loaded ? <Loading label="Loading services" /> : null}
        {data.loaded && data.services.length === 0 ? <Empty title="Nothing is published yet">Publish a share or origin above to serve it from edges.</Empty> : null}
        {data.services.length ? (
          <ul className="service-list">
            {data.services.map((s) => {
              const zones = data.zones.filter((z) => z.service_id === s.id);
              return (
                <ServiceRow
                  key={s.id}
                  s={s}
                  labels={labels}
                  edit={!!edit}
                  zones={zones.length}
                  testZone={zones[0]?.id ?? ""}
                  focused={s.id === focusId}
                  certificates={data.certificates}
                  onChanged={data.reload}
                />
              );
            })}
          </ul>
        ) : null}
      </section>
    </div>
  );
}

function tlsSummary(s: DeliveryService, certs: Certificate[]): string {
  if (!s.listeners.includes("https")) return "";
  const t = s.tls;
  const cert = t?.certificate_id ? (certs.find((c) => c.id === t.certificate_id)?.name ?? t.certificate_id) : "edge-local certificate";
  return [cert, t?.redirect_http ? "HTTP→HTTPS" : "", t?.http2 ? "h2" : "", t?.http3 ? "h3" : ""].filter(Boolean).join(" · ");
}

function ServiceRow({
  s,
  labels,
  edit,
  zones,
  testZone,
  focused,
  certificates,
  onChanged,
}: {
  s: DeliveryService;
  labels: Labels;
  edit: boolean;
  zones: number;
  testZone: string;
  focused: boolean;
  certificates: Certificate[];
  onChanged: () => void;
}) {
  // Deep links (?service=…) from servers, shares and audit land on this row.
  const row = useRef<HTMLLIElement>(null);
  useEffect(() => {
    if (!focused || !row.current) return;
    row.current.scrollIntoView?.({ block: "center" });
    row.current.focus({ preventScroll: true });
  }, [focused]);
  const [res, setRes] = useState<ServiceResolution | null>(null);
  const [open, setOpen] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const toggle = async () => {
    if (open) return setOpen(false);
    setOpen(true);
    setError(null);
    try {
      setRes(await delivery.resolution(s.id));
    } catch (e) {
      setError(toApiError(e));
    }
  };
  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const del = () =>
    run(async () => {
      await delivery.deleteService(s.id, s.revision);
      onChanged();
    });
  // Edits go through a draft (preview, staged rollout, rollback).
  const change = () =>
    run(async () => {
      const existing = (await delivery.drafts(s.id)).find((d) => d.service_id === s.id);
      const d = existing ?? (await delivery.createDraft(s.id));
      navigate(rolloutsHref(d.id));
    });
  const targets = [
    ...(s.targets.site_ids ?? []).map((id) => `site ${labels.siteName(id)}`),
    ...(s.targets.group_ids ?? []).map((id) => `group ${labels.groupName(id)}`),
    ...((s.targets.node_ids ?? []).length ? [`${s.targets.node_ids!.length} servers`] : []),
    ...((s.targets.exclude_node_ids ?? []).length ? [`minus ${s.targets.exclude_node_ids!.length} excluded`] : []),
  ];
  const tls = tlsSummary(s, certificates);
  const zonesHref = serviceHref(s.id, "zones");
  const testHref = testZone ? `/delivery?zone=${encodeURIComponent(testZone)}#test` : "";
  return (
    <li className={`service-row${focused ? " focused" : ""}`} id={`service-${s.id}`} ref={row} tabIndex={focused ? -1 : undefined} aria-current={focused ? "true" : undefined}>
      <div className="service-main">
        <div>
          <strong>{s.name}</strong> <span className="muted small">rev {s.revision}</span>
          <div className="mono small">
            {s.domains.join(", ")}
            {s.path_prefix}
          </div>
          <div className="muted small">
            {originSummary(s, labels.shareName)} · {s.listeners.map((l) => l.toUpperCase()).join(" + ")} · targets {targets.join(", ") || "none"}
            {s.index_document ? ` · index ${s.index_document}` : ""}
            {s.cache ? ` · cached (TTL ${s.cache.default_ttl_seconds}s)` : ""}
          </div>
          {tls ? <div className="muted small">TLS {tls}</div> : null}
        </div>
        <div className="actions">
          <a className="button" href={zonesHref} onClick={linkHandler(zonesHref)} aria-label={`Zones of ${s.name}`}>
            Zones ({zones})
          </a>
          {testHref ? (
            <a className="button" href={testHref} onClick={linkHandler(testHref)} aria-label={`Test a URL of ${s.name}`}>
              Test a URL
            </a>
          ) : null}
          <button type="button" aria-expanded={open} onClick={toggle} aria-label={`Where ${s.name} is served`}>
            {open ? "Hide targets" : "Targets"}
          </button>
          {edit ? (
            <>
              <button type="button" disabled={busy} onClick={change} aria-label={`Change ${s.name} through a rollout`}>
                Change…
              </button>
              <ConfirmButton label="Unpublish" name={`Unpublish ${s.name}`} message={`Stop serving ${s.name}? Shares keep replicating.`} disabled={busy} onConfirm={del} />
            </>
          ) : null}
        </div>
      </div>
      <InlineError error={error} />
      {open && !res && !error ? <Loading label="Resolving targets" /> : null}
      {open && res ? <ResolutionTable s={s} res={res} /> : null}
    </li>
  );
}

function ResolutionTable({ s, res }: { s: DeliveryService; res: ServiceResolution }) {
  return (
    <div className="table-wrap">
      <table className="table">
        <caption className="muted small">
          {res.serving} of {res.targets.length} selected servers serve {s.name}
          {res.suspended ? ` · customer suspended (${res.suspended})` : ""}
        </caption>
        <thead>
          <tr>
            <th scope="col">Server</th>
            <th scope="col">State</th>
            <th scope="col">Delivered</th>
            <th scope="col">Share folder</th>
          </tr>
        </thead>
        <tbody>
          {res.targets.map((t) => (
            <tr key={t.node_id}>
              <td>{t.name}</td>
              <td>
                <span className={`badge badge-${t.state === "serving" ? "good" : t.state === "excluded" ? "muted" : "warn"}`}>{targetStateText[t.state] ?? t.state}</span>
              </td>
              <td>{t.delivered ? "Yes" : "No"}</td>
              <td className="mono small">{t.path ?? "—"}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function PublishForm({ labels, certificates, edges, onDone }: { labels: Labels; certificates: Certificate[]; edges: FleetNode[]; onDone: () => void }) {
  const [done, setDone] = useState("");
  const [initial, setInitial] = useState(emptyForm);
  return (
    <section className="panel stack" aria-labelledby="publish-h">
      <h3 id="publish-h">Publish a service</h3>
      <ServiceForm
        idPrefix="publish"
        labels={labels}
        certificates={certificates}
        edges={edges}
        initial={initial}
        submitLabel="Publish"
        busyLabel="Publishing…"
        onSubmit={async (f) => {
          setDone("");
          const s = await delivery.createService(toRequest(f));
          setDone(`Published ${s.name}. Add a zone to route it through lookups.`);
          setInitial(emptyForm());
          onDone();
        }}
      />
      {done ? (
        <p className="form-ok" role="status">
          {done}{" "}
          <a href="/delivery#zones" onClick={linkHandler("/delivery#zones")}>
            Add a zone
          </a>
        </p>
      ) : null}
    </section>
  );
}
