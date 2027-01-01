// Services: publish a share folder or proxy origin on edges (cards 11,
// 26, 27). Replication alone never publishes; "Create service" is the
// explicit step. The list comes first; one service opens as a detail page
// (?service=…) with transport, origin, placement, target readiness, staged
// rollout, trace and purge. Changes to a published service go through a
// draft and a staged rollout (Rollouts tab).

import { useEffect, useMemo, useState, type Ref } from "react";
import { can, sectionAllowed } from "../access";
import { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { Empty, Loading } from "../components/States";
import { linkHandler, navigate } from "../router";
import { ConfirmButton, nodePath, usePoll, type Labels } from "../servers/common";
import { InlineError, toApiError } from "../setup";
import { Card, DataTable, Dialog, Kpi, KpiBand, PageHeader, ReviewDialog, Segmented, StatusBadge, Stepper, useToast, type Column, type ReviewChange } from "../ui";
import { delivery, splitList, targetStateText, type CacheSyncSummary, type Certificate, type DeliveryService, type ServiceRate, type ServiceResolution } from "./api";
import { shareLimitsText, shareOn, shareTotals } from "./cacheShare";
import { peerHitShare, syncOn, syncSummary, syncTotals, windowText } from "./cacheSync";
import type { DeliveryData } from "./DeliveryPage";
import { Purges } from "./Origins";
import { Facts, formatRate, formatRps } from "./parts";
import { RolloutCard } from "./Rollouts";
import { ServiceBasics, ServiceOriginFields, ServicePlacementFields, ServiceTlsFields, useEdges, useRevealError, type SectionProps } from "./ServiceForm";
import { EdgeSections } from "./edge/EdgeSections";
import { accessSummary, deliverySummary, logsSummary, rulesSummary, sectionOfField, unprotectFields } from "./edge/model";
import { EdgeCard, ProtectedBadge } from "./edge/ServiceTools";
import { edgeFeatureText } from "./edge/types";
import { UnprotectDialog } from "./edge/UnprotectDialog";
import {
  DELIVERY,
  edgeTargets,
  emptyForm,
  listenerText,
  missing,
  neverServes,
  nameServiceInMessage,
  originSummary,
  proxyCacheOff,
  readyEdges,
  rolloutsHref,
  serviceHref,
  serviceStatus,
  toRequest,
  ttlText,
  ZONES,
  zoneTestHref,
  type ServiceFormState,
} from "./serviceModel";
import { sharePath } from "../shares/model";
import { plainSiteError } from "./site/errors";
import { bodyText, isSite, modeLabel, modeOf, modeShort, SITE_REASONS, siteDnsText } from "./site/model";
import { SiteDnsCard } from "./site/SiteDns";
import { useDnsProviders } from "./ZoneDns";

/** Where each service is served (one request per service, four at a time). Failures leave the entry absent. */
export function useResolutions(ids: readonly string[], nonce: unknown = 0): Record<string, ServiceResolution> {
  const [map, setMap] = useState<Record<string, ServiceResolution>>({});
  const key = ids.join(",");
  useEffect(() => {
    const ctl = new AbortController();
    const list = key ? key.split(",") : [];
    let next = 0;
    const worker = async () => {
      while (next < list.length && !ctl.signal.aborted) {
        const id = list[next++]!;
        try {
          const r = await delivery.resolution(id, ctl.signal);
          if (!ctl.signal.aborted) setMap((m) => ({ ...m, [id]: r }));
        } catch {
          // The row shows "—"; opening the service reports the error.
        }
      }
    };
    void Promise.all(Array.from({ length: Math.min(4, list.length) }, worker));
    return () => ctl.abort();
  }, [key, nonce]);
  return map;
}

const serviceUrl = (s: Pick<DeliveryService, "domains" | "path_prefix">) => `${s.domains[0] ?? ""}${s.path_prefix}`;

function certName(s: DeliveryService, certs: Certificate[]): string {
  const id = s.tls?.certificate_id;
  return id ? (certs.find((c) => c.id === id)?.name ?? "Managed certificate") : "Edge-local certificate";
}

function Transport({ s }: { s: DeliveryService }) {
  const https = s.listeners.includes("https");
  return (
    <span className="dl-transport">
      <span>{listenerText(s)}</span>
      {https ? <StatusBadge tone="muted">TLS</StatusBadge> : null}
      {https && s.tls?.http2 ? <StatusBadge tone="muted">H2</StatusBadge> : null}
      {https && s.tls?.http3 ? <StatusBadge tone="muted">H3</StatusBadge> : null}
    </span>
  );
}

export function ServicesView({ session, labels, data, focusId = "" }: { session: Session; labels: Labels; data: DeliveryData; focusId?: string }) {
  const edit = !!can(session, "service.edit");
  const readsZones = !!can(session, "cluster.read");
  const [creating, setCreating] = useState(false);
  const [purging, setPurging] = useState<DeliveryService | null>(null);
  const [tick, setTick] = useState(0);
  // Rates cover the last minutes: refresh them and the ready counts while the list is open.
  usePoll(() => {
    data.reload();
    setTick((n) => n + 1);
  }, 30_000);
  // One targets request per service: only the first 200 are resolved in the list (the rest show "—" until opened).
  const res = useResolutions(
    data.services.slice(0, 200).map((s) => s.id),
    tick,
  );
  const rateOf = (s: DeliveryService): ServiceRate | undefined => data.rates[s.id] ?? res[s.id]?.rate;
  const hasRates = data.services.some((s) => rateOf(s));

  const columns: Column<DeliveryService>[] = [
    {
      id: "service",
      header: "Service",
      rowHeader: true,
      cell: (s) => {
        const to = serviceHref(s.id);
        const st = serviceStatus(res[s.id]);
        return (
          <div className="dl-svc">
            <a className="dl-svc-link" href={to} onClick={linkHandler(to)}>
              {serviceUrl(s)}
            </a>
            <small>
              {s.name} · r{s.revision} · {s.origin.kind === "proxy" ? "Proxy" : "Share"} · {modeShort(modeOf(s))}
              {s.domains.length > 1 ? ` · +${s.domains.length - 1} domain${s.domains.length === 2 ? "" : "s"}` : ""}
            </small>
            <ProtectedBadge s={s} />
            {/* Narrow screens drop the Status column (the pinned actions would cover it): the status sits here instead. */}
            <span className="dl-svc-status">
              <StatusBadge tone={st.tone}>{st.text}</StatusBadge>
            </span>
          </div>
        );
      },
    },
    { id: "transport", header: "Listener", optional: true, cell: (s) => <Transport s={s} /> },
    {
      id: "ready",
      header: "Ready edges",
      cell: (s) => {
        const r = res[s.id];
        if (!r) return <span className="muted">—</span>;
        // Edges only: lookups in a targeted site are selected but never serve.
        const { serving, total } = readyEdges(r);
        return <span className={serving < total || serving === 0 ? "tone-warn dl-strong" : "tone-good dl-strong"}>{`${serving}/${total}`}</span>;
      },
    },
    ...(hasRates
      ? ([
          {
            id: "rps",
            header: "RPS",
            num: true,
            cell: (s) => {
              const r = rateOf(s);
              return r ? <b>{formatRps(r.rps)}</b> : <span className="muted">—</span>;
            },
          },
          {
            id: "egress",
            header: "Egress",
            num: true,
            optional: true,
            cell: (s) => {
              const r = rateOf(s);
              return r ? formatRate(r.egress_bps) : <span className="muted">—</span>;
            },
          },
        ] satisfies Column<DeliveryService>[])
      : []),
    {
      id: "cache",
      header: "Cache TTL",
      optional: true,
      cell: (s) =>
        s.cache ? (
          // A whole site has no default cache time: the origin's cache headers decide.
          isSite(s) ? (
            "By origin headers"
          ) : (
            ttlText(s.cache.default_ttl_seconds)
          )
        ) : (
          <span className="muted">{s.origin.kind === "proxy" ? "Not cached" : "—"}</span>
        ),
    },
    {
      id: "status",
      header: "Status",
      optional: true,
      cell: (s) => {
        const st = serviceStatus(res[s.id]);
        return <StatusBadge tone={st.tone}>{st.text}</StatusBadge>;
      },
    },
    {
      id: "actions",
      header: <span className="dl-sr">Actions</span>,
      cell: (s) => {
        const zone = readsZones ? data.zones.find((z) => z.service_id === s.id) : undefined;
        const trace = zone ? zoneTestHref(zone.id) : "";
        return (
          <div className="actions dl-row-actions">
            {trace ? (
              <a className="button small-btn" href={trace} onClick={linkHandler(trace)} aria-label={`Trace a request to ${s.name}`}>
                Trace
              </a>
            ) : null}
            {edit && s.origin.kind === "proxy" ? (
              <button type="button" className="small-btn" onClick={() => setPurging(s)} aria-label={`Purge cache of ${s.name}`}>
                Purge
              </button>
            ) : null}
          </div>
        );
      },
    },
  ];

  const zonesHref = `${ZONES}#zones`;
  return (
    <div className="stack wide">
      {focusId && data.loaded && !data.services.some((s) => s.id === focusId) ? (
        <Empty title="Service not found">It was unpublished or you do not have access to it.</Empty>
      ) : null}
      <Card
        title="CDN services"
        titleId="area-services"
        meta={data.loaded ? data.services.length : undefined}
        flush
        actions={
          <>
            {readsZones ? (
              <a className="button" href={zonesHref} onClick={linkHandler(zonesHref)}>
                Zone routing
              </a>
            ) : null}
            {sectionAllowed(session, "provisioning") ? (
              <a className="button" href="/provisioning" onClick={linkHandler("/provisioning")}>
                Add capacity
              </a>
            ) : null}
            {edit ? (
              <button type="button" className="primary" onClick={() => setCreating(true)}>
                + Create service
              </button>
            ) : null}
          </>
        }
      >
        {!data.loaded ? (
          <div className="ui-card-body">
            <Loading label="Loading services" />
          </div>
        ) : (
          <DataTable
            caption="Published services"
            rows={data.services}
            rowKey={(s) => s.id}
            columns={columns}
            empty={
              <div className="ui-card-body">
                <Empty
                  title="Nothing is published yet"
                  action={
                    edit ? (
                      <button type="button" className="primary" onClick={() => setCreating(true)}>
                        Create service
                      </button>
                    ) : undefined
                  }
                >
                  A service publishes a share folder or proxy origin under your domains on the edges it targets. Replication alone never serves files.
                </Empty>
              </div>
            }
          />
        )}
      </Card>
      {edit ? (
        <PublishDialog
          open={creating}
          onClose={() => setCreating(false)}
          labels={labels}
          certificates={data.certificates}
          services={data.services}
          zones={readsZones ? data.zones : []}
          onDone={data.reload}
        />
      ) : null}
      <PurgeDialog service={purging} edit={edit} onClose={() => setPurging(null)} />
    </div>
  );
}

function PurgeDialog({ service, edit, onClose }: { service: DeliveryService | null; edit: boolean; onClose: () => void }) {
  return (
    <Dialog
      open={!!service}
      title={service ? `Purge cache · ${service.name}` : "Purge cache"}
      onClose={onClose}
      size="lg"
      footer={
        <button type="button" onClick={onClose}>
          Close
        </button>
      }
    >
      {service ? <Purges key={service.id} s={service} edit={edit} /> : null}
    </Dialog>
  );
}

// ---- publish: stepped dialog, then review ----

const steps = [
  { id: "route", label: "Route & transport" },
  { id: "origin", label: "Origin & cache" },
  { id: "placement", label: "Placement" },
] as const;
type StepId = (typeof steps)[number]["id"];

/** What a step still needs before moving on (the server validates the rest). */
function stepMissing(step: StepId, f: ServiceFormState): string[] {
  const all = missing(f);
  const route = ["a name", "a domain", "a listener"];
  const placement = ["a target"];
  // Everything else (origin, cache, and the delivery and access settings) is on the middle step.
  return all.filter((m) => (step === "route" ? route.includes(m) : step === "placement" ? placement.includes(m) : !route.includes(m) && !placement.includes(m)));
}

/** The step that owns a server field error. */
function stepOfField(field: string | undefined): StepId | null {
  if (!field) return null;
  const f = field.replace(/^spec\./, "");
  if (f.startsWith("targets")) return "placement";
  if (f.startsWith("origin") || f.startsWith("cache") || f.startsWith("delivery") || f === "index_document" || sectionOfField(f)) return "origin";
  return "route";
}

function PublishDialog({
  open,
  onClose,
  labels,
  certificates,
  services,
  zones,
  onDone,
}: {
  open: boolean;
  onClose: () => void;
  labels: Labels;
  certificates: Certificate[];
  /** The services this user may see: a refusal that names one of them shows its name. */
  services: readonly DeliveryService[];
  /** The zones this user may see, to name one a refusal points at. */
  zones: readonly { id: string; hostname: string }[];
  onDone: () => void;
}) {
  const toast = useToast();
  const edges = useEdges();
  const dnsProviders = useDnsProviders();
  const [f, setF] = useState(emptyForm);
  const [step, setStep] = useState<StepId>("route");
  const [review, setReview] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const up = (patch: Partial<ServiceFormState>) => setF((s) => ({ ...s, ...patch }));
  const at = steps.findIndex((s) => s.id === step);
  const lacking = stepMissing(step, f);
  const sp: SectionProps = { f, up, error, labels, certificates, edges: edges.nodes };
  // A refusal opens its step (fail below); then its field takes focus and scrolls into view.
  const body = useRevealError<HTMLDivElement>(error);

  const reset = () => {
    setF(emptyForm());
    setStep("route");
    setReview(false);
    setError(null);
  };
  const close = () => {
    if (busy) return;
    setReview(false);
    onClose();
  };
  const fail = (e: unknown) => {
    // Site-mode refusals (contract v51) in plain words, next to their field.
    const raw = plainSiteError(toApiError(e), {
      domains: splitList(f.domains),
      site: f.site.mode === "site",
      service: (id) => services.find((x) => x.id === id)?.name,
      zone: (id) => zones.find((z) => z.id === id)?.hostname,
    });
    // "… already bound by service svc_…": show the service's name when it is one of the user's.
    const message = nameServiceInMessage(raw.message, raw.details?.service_id, services);
    const err =
      message === raw.message
        ? raw
        : new ApiError(raw.code, message, raw.status, { ...(raw.field !== undefined ? { field: raw.field } : {}), ...(raw.details !== undefined ? { details: raw.details } : {}), cause: raw });
    setError(err);
    const s = stepOfField(err.field);
    if (s) {
      // A field error belongs on its step, next to the field.
      setStep(s);
      setReview(false);
    }
  };
  const publish = async () => {
    setBusy(true);
    setError(null);
    try {
      const s = await delivery.createService(toRequest(f));
      toast({
        tone: "good",
        title: `Published ${s.name}`,
        detail: isSite(s)
          ? s.delivery?.dns
            ? "Eridian points its domains at the serving edges."
            : "Point its domains at the edges that serve it."
          : "Add a zone route to send lookup traffic to it.",
      });
      reset();
      onClose();
      onDone();
      navigate(serviceHref(s.id));
    } catch (e) {
      fail(e);
    } finally {
      setBusy(false);
    }
  };
  // Staged publish: the same settings as a draft, released in stages from Rollouts.
  const stage = async () => {
    setBusy(true);
    setError(null);
    try {
      const d = await delivery.createDraft(undefined, toRequest(f));
      reset();
      onClose();
      navigate(rolloutsHref(d.id));
    } catch (e) {
      fail(e);
    } finally {
      setBusy(false);
    }
  };

  const req = toRequest(f);
  const site = f.site.mode === "site";
  const providerName = (id: string) => dnsProviders.providers?.find((p) => p.id === id)?.name ?? id;
  const targets = [
    ...f.sites.map((id) => `site ${labels.siteName(id)}`),
    ...f.groups.map((id) => `group ${labels.groupName(id)}`),
    ...(f.nodes.length ? [`${f.nodes.length} server${f.nodes.length === 1 ? "" : "s"}`] : []),
    ...(f.excludes.length ? [`minus ${f.excludes.length} excluded`] : []),
  ];
  const https = f.listeners.includes("https");
  const changes: ReviewChange[] = [
    { label: "Service", after: f.name.trim() },
    { label: "URL", after: <span className="mono">{splitList(f.domains).map((d) => `${d}${req.path_prefix ?? "/"}`).join(", ")}</span> },
    { label: "Listener", after: `${listenerText(req)}${https && f.tlsH2 ? " · HTTP/2" : ""}${https && f.tlsH3 ? " · HTTP/3" : ""}` },
    ...(https ? [{ label: "TLS certificate", after: f.tlsCert ? (certificates.find((c) => c.id === f.tlsCert)?.name ?? "Managed certificate") : "Edge-local certificate" }] : []),
    { label: "Delivery mode", after: modeLabel(f.site.mode) },
    ...(site
      ? [
          { label: "Largest request body", after: bodyText(req.delivery?.max_body_bytes) },
          {
            label: "Host name sent to the origin",
            after: (req.origin.endpoints ?? []).map((e) => `${e.name}: ${e.host_from_client ? "the visitor's host name" : e.host_header || "the URL's host"}`).join(" · ") || "—",
          },
          { label: "DNS for the domains", after: siteDnsText(req.delivery?.dns, providerName) },
        ]
      : []),
    { label: "Origin", after: originSummary(req, labels.shareName) },
    ...(f.originKind === "proxy"
      ? [
          {
            label: "Edge cache",
            after: req.cache ? (
              `${site ? "By the origin's cache headers; never for a request with a cookie" : `TTL ${ttlText(req.cache.default_ttl_seconds)}`}${
                syncOn(req.cache) ? " · synced to other edges on fill" : ""
              }${req.cache.share ? ` · saved to share ${labels.shareName(req.cache.share.share_id)}` : ""}`
            ) : (
              // Off is the default for a new proxy service: say so where it is confirmed, not in passing.
              <b className="tone-warn">Off: nothing is cached, every request goes to the origin</b>
            ),
          },
        ]
      : []),
    { label: "Delivery", after: deliverySummary(f.edge, f.originKind === "proxy", https) },
    { label: "Access", after: accessSummary(f.edge) },
    ...(f.edge.rules.length ? [{ label: "Path rules", after: rulesSummary(f.edge) }] : []),
    ...(f.edge.logOn ? [{ label: "Logs", after: logsSummary(f.edge) }] : []),
    { label: "Placement", after: targets.join(", ") || "none" },
  ];

  return (
    <>
      <Dialog
        open={open && !review}
        title="Publish a service"
        onClose={close}
        size="lg"
        dismissible={!busy}
        footer={
          <>
            <button type="button" onClick={close} disabled={busy}>
              Cancel
            </button>
            {at > 0 ? (
              <button type="button" onClick={() => setStep(steps[at - 1]!.id)} disabled={busy}>
                Back
              </button>
            ) : null}
            {at < steps.length - 1 ? (
              <button type="button" className="primary" disabled={lacking.length > 0} onClick={() => setStep(steps[at + 1]!.id)}>
                Continue
              </button>
            ) : (
              <>
                <button type="button" disabled={busy || missing(f).length > 0} onClick={() => void stage()}>
                  Save as draft for a staged rollout
                </button>
                <button type="button" className="primary" disabled={busy || missing(f).length > 0} onClick={() => setReview(true)}>
                  Review and publish
                </button>
              </>
            )}
          </>
        }
      >
        <div className="stack wide dl-publish" ref={body}>
          <Stepper steps={steps} current={step} onStep={(id) => setStep(id as StepId)} label="Publish steps" />
          <p className="muted small">
            Step {at + 1} of {steps.length} · Unpublished until you confirm
          </p>
          {step === "route" ? (
            <>
              <ServiceBasics {...sp} />
              <ServiceTlsFields {...sp} />
            </>
          ) : null}
          {step === "origin" ? (
            <>
              <ServiceOriginFields {...sp} />
              <div className="stack wide" role="group" aria-labelledby="publish-edge-h">
                <h4 id="publish-edge-h">Delivery and access</h4>
                <p className="muted small">
                  Optional. A new service compresses text{f.originKind === "proxy" ? " and passes on the origin's security headers" : ""}; everything else is off. Open a part to change
                  it.
                </p>
                <EdgeSections f={f} up={up} error={error} />
              </div>
            </>
          ) : null}
          {step === "placement" ? <ServicePlacementFields {...sp} /> : null}
          <InlineError error={error ?? edges.error} />
          {lacking.length ? <p className="muted small">Needs {lacking.join(", ")}.</p> : null}
        </div>
      </Dialog>
      <ReviewDialog
        open={open && review}
        title={`Publish ${f.name.trim() || "service"}`}
        changes={changes}
        impact={
          <>
            {site ? (
              <>
                <p>
                  Edges in the placement start serving the whole site on its own domains as soon as they receive it: every request method, cookies and sign-in headers pass to
                  the origin. {SITE_REASONS.zones}
                </p>
                <p>
                  {req.delivery?.dns
                    ? "Eridian writes the domains' address records with its next pass; records that already exist are " +
                      (req.delivery.dns.adopt ? "replaced." : "left alone and reported as conflicts.")
                    : "DNS is yours: point the domains at the edges that serve the site."}
                </p>
                {!req.rate_limit ? <p className="tone-warn">No rate limit is set: a flood of requests reaches your origin. You can add one under Access.</p> : null}
              </>
            ) : (
              <p>
                Edges in the placement start serving as soon as they receive the service. Shares keep replicating either way. Add a zone route afterwards to send lookup
                traffic to it.
              </p>
            )}
            {proxyCacheOff(req) ? (
              <p className="tone-warn">
                Edge caching is off, the default for a new proxy service: each edge forwards every request to the origin and keeps no copy. To cache responses, cancel,
                go back to Origin &amp; cache and turn on “Cache responses on edges”. You can also turn it on later through a draft.
              </p>
            ) : null}
          </>
        }
        confirmLabel="Publish"
        busy={busy}
        error={error?.message}
        onConfirm={() => void publish()}
        onClose={() => {
          if (!busy) setReview(false);
        }}
        size="lg"
      />
    </>
  );
}

// ---- detail ----

type TargetFilter = "all" | "serving" | "blocked";

export function ServiceDetail({
  s,
  session,
  labels,
  data,
  headingRef,
}: {
  s: DeliveryService;
  session: Session;
  labels: Labels;
  data: DeliveryData;
  headingRef: Ref<HTMLHeadingElement>;
}) {
  const edit = !!can(session, "service.edit");
  const readsZones = !!can(session, "cluster.read");
  const toast = useToast();
  const [res, setRes] = useState<ServiceResolution | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [purging, setPurging] = useState(false);
  // Protections a refused unpublish would remove (v47): asked for in a dialog that names what becomes public.
  const [unprotect, setUnprotect] = useState<string[] | null>(null);
  const load = () =>
    delivery.resolution(s.id).then(
      (r) => {
        setRes(r);
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  useEffect(() => {
    setRes(null);
    void load();
  }, [s.id, s.revision]); // eslint-disable-line react-hooks/exhaustive-deps
  usePoll(() => void load(), 15_000);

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
  const del = (allow = false) =>
    run(async () => {
      try {
        await delivery.deleteService(s.id, s.revision, allow);
      } catch (e) {
        const lost = allow ? null : unprotectFields(toApiError(e));
        if (!lost) throw e;
        setUnprotect(lost);
        return;
      }
      setUnprotect(null);
      toast({ tone: "good", title: `Unpublished ${s.name}` });
      data.reload();
      navigate(`${DELIVERY}#services`);
    });
  // Edits go through a draft (preview, staged rollout, rollback).
  const change = () =>
    run(async () => {
      const existing = (await delivery.drafts(s.id)).find((d) => d.service_id === s.id);
      const d = existing ?? (await delivery.createDraft(s.id));
      navigate(rolloutsHref(d.id));
    });

  const zones = readsZones ? data.zones.filter((z) => z.service_id === s.id) : [];
  const trace = zones[0] ? zoneTestHref(zones[0].id) : "";
  const zonesHref = serviceHref(s.id, "zones");
  const rate = data.rates[s.id] ?? res?.rate;
  const st = serviceStatus(res ?? undefined);
  const ready = res ? readyEdges(res) : null;
  const https = s.listeners.includes("https");
  const site = isSite(s);
  const o = s.origin;
  const hc = o.health_check;
  const c = s.cache;
  const names = (ids: string[] | undefined, name: (id: string) => string) => (ids?.length ? ids.map(name).join(", ") : "None");

  return (
    <>
      <PageHeader
        ref={headingRef}
        title={serviceUrl(s)}
        summary={
          <>
            {s.name} · r{s.revision}
            {s.description ? ` · ${s.description}` : ""}
          </>
        }
        back={{ to: `${DELIVERY}#services`, label: "All services" }}
        actions={
          <>
            {trace ? (
              <a className="button" href={trace} onClick={linkHandler(trace)}>
                Trace request
              </a>
            ) : null}
            {edit && o.kind === "proxy" ? (
              <button type="button" onClick={() => setPurging(true)}>
                Purge cache
              </button>
            ) : null}
            {edit ? (
              <>
                <ConfirmButton label="Unpublish" name={`Unpublish ${s.name}`} message={`Stop serving ${s.name}? Shares keep replicating.`} disabled={busy} onConfirm={() => del()} />
                <button type="button" className="primary" disabled={busy} onClick={change} aria-label={`Edit ${s.name} through a rollout`}>
                  Edit service
                </button>
              </>
            ) : null}
          </>
        }
      />
      <div className="stack wide">
        <InlineError error={error} />
        <KpiBand label={`${s.name} at a glance`}>
          <Kpi label="Status" value={st.text} tone={st.tone} sub={res?.suspended ? `Customer suspended (${res.suspended})` : `Revision ${s.revision}`} />
          <Kpi
            label="Ready edges"
            value={ready ? `${ready.serving} / ${ready.total}` : "—"}
            tone={ready && ready.serving < ready.total ? "warn" : undefined}
            sub={ready ? `${ready.total - ready.serving} not serving` : "Resolving targets"}
          />
          <Kpi label="Requests" value={rate ? `${formatRps(rate.rps)} RPS` : "—"} sub={rate ? `Last ${Math.round(rate.window_seconds / 60)} min` : "No usage reported"} />
          <Kpi label="Egress" value={rate ? formatRate(rate.egress_bps) : "—"} sub={rate ? `Last ${Math.round(rate.window_seconds / 60)} min` : "No usage reported"} />
        </KpiBand>

        <div className="dl-grid">
          <Card title="Route & transport" level={3}>
            <Facts
              rows={[
                { label: "Domains", value: s.domains.join(", "), mono: true },
                { label: "Path prefix", value: s.path_prefix, mono: true },
                { label: "Listener", value: listenerText(s) },
                https && { label: "TLS certificate", value: certName(s, data.certificates) },
                https && { label: "HTTP/2", value: s.tls?.http2 ? "On" : "Off" },
                https && { label: "HTTP/3", value: s.tls?.http3 ? "On" : "Off" },
                { label: "Delivery mode", value: modeLabel(modeOf(s)) },
                site && { label: "Largest request body", value: bodyText(s.delivery?.max_body_bytes) },
                { label: "Policy lifetime", value: ttlText(s.policy_ttl_seconds) },
              ]}
            />
          </Card>
          <Card title="Origin & cache" level={3}>
            <Facts
              rows={
                o.kind === "proxy"
                  ? [
                      { label: "Origin", value: "Proxy" },
                      ...(o.endpoints ?? []).map((e, i) => ({
                        label: i === 0 ? `Primary · ${e.name}` : `Fallback ${i} · ${e.name}`,
                        value:
                          e.kind === "object"
                            ? `bucket ${e.bucket ?? ""}`
                            : // A whole site: which Host the upstream gets.
                              `${e.url}${site ? (e.host_from_client ? " · gets the visitor's host name" : e.host_header ? ` · Host ${e.host_header}` : "") : ""}`,
                        mono: true,
                      })),
                      { label: "Health check", value: hc?.path ? `GET ${hc.path} every ${hc.interval_seconds ?? 10} s` : "Passive" },
                      {
                        label: site ? "Cache" : "Cache TTL",
                        value: c
                          ? site
                            ? `By the origin's cache headers${c.max_ttl_seconds ? ` (max ${ttlText(c.max_ttl_seconds)})` : ""}; never for a request with a cookie`
                            : `${ttlText(c.default_ttl_seconds)}${c.max_ttl_seconds ? ` (max ${ttlText(c.max_ttl_seconds)})` : ""}`
                          : "Not cached",
                      },
                      c && { label: "Cache key", value: `query ${c.query}${c.key_headers?.length ? ` · ${c.key_headers.join(", ")}` : ""}` },
                      c && { label: "Cache sync", value: syncSummary(c) },
                      c && {
                        label: "Cache to share",
                        value: c.share?.share_id ? (
                          <>
                            Saved to share{" "}
                            <a href={sharePath(c.share.share_id)} onClick={linkHandler(sharePath(c.share.share_id))}>
                              {labels.shareName(c.share.share_id)}
                            </a>
                            {shareLimitsText(c) ? ` · ${shareLimitsText(c)}` : ""}
                          </>
                        ) : (
                          "Off"
                        ),
                      },
                    ]
                  : [
                      { label: "Origin", value: "Share folder" },
                      { label: "Share", value: o.share_id ? labels.shareName(o.share_id) : "—" },
                      { label: "Subfolder", value: o.path || "Whole share", mono: !!o.path },
                      { label: "Index document", value: s.index_document || "None (directories are 404)", mono: !!s.index_document },
                    ]
              }
            />
          </Card>
        </div>
        {o.kind === "proxy" && syncOn(c) ? <CacheSyncCard s={s} res={res} canRead={readsZones} /> : null}
        {o.kind === "proxy" && shareOn(c) ? <CacheShareCard s={s} res={res} canRead={readsZones} /> : null}

        <Card title="Placement" level={3} meta="Match any chosen site, group or server. Exclusions always win.">
          <Facts
            rows={[
              { label: "Sites", value: names(s.targets.site_ids, (id) => labels.siteName(id)) },
              { label: "Groups", value: names(s.targets.group_ids, labels.groupName) },
              { label: "Include servers", value: s.targets.node_ids?.length ? `${s.targets.node_ids.length} server${s.targets.node_ids.length === 1 ? "" : "s"}` : "None" },
              { label: "Exclude servers", value: s.targets.exclude_node_ids?.length ? `${s.targets.exclude_node_ids.length} server${s.targets.exclude_node_ids.length === 1 ? "" : "s"}` : "None" },
            ]}
          />
        </Card>

        {site ? <SiteDnsCard s={s} edit={edit} /> : null}
        <EdgeCard s={s} session={session} zones={data.zones} />
        <Readiness s={s} res={res} failed={!!error && !res} />

        <Card title="Staged rollout" level={3} actions={<RolloutsLink id={s.id} />}>
          <RolloutCard key={`${s.id}-${s.revision}`} serviceId={s.id} data={data} edit={edit} />
        </Card>

        {site ? (
          <Card title="Zone routes" level={3} meta="Not for a whole site">
            <p className="muted">{SITE_REASONS.zones}</p>
          </Card>
        ) : readsZones ? (
          <Card
            title="Zone routes"
            level={3}
            meta={zones.length}
            actions={
              <a className="button small-btn" href={zonesHref} onClick={linkHandler(zonesHref)}>
                Zone routing
              </a>
            }
          >
            {zones.length ? (
              <Facts
                rows={zones.map((z) => ({
                  // A global zone (contract v44) has no site.
                  label: z.scope === "global" ? "Global" : labels.siteName(z.site_id),
                  value: (
                    <a href={zoneTestHref(z.id)} onClick={linkHandler(zoneTestHref(z.id))}>
                      {z.hostname}
                    </a>
                  ),
                  mono: true,
                }))}
              />
            ) : (
              <p className="muted">No zone routes this service yet. Lookup hosts answer a zone hostname and redirect to its ready edges.</p>
            )}
          </Card>
        ) : null}
      </div>
      <PurgeDialog service={purging ? s : null} edit={edit} onClose={() => setPurging(false)} />
      <UnprotectDialog
        fields={unprotect}
        service={s.name}
        action="Unpublish"
        busy={busy}
        error={unprotect && error ? error.message : undefined}
        onConfirm={() => void del(true)}
        onClose={() => {
          if (!busy) setUnprotect(null);
        }}
      />
    </>
  );
}

/**
 * Cache sync figures of a syncing service (v42): its edges' counters over
 * the last hour. Edges report them for all their services together.
 */
function CacheSyncCard({ s, res, canRead }: { s: DeliveryService; res: ServiceResolution | null; canRead: boolean }) {
  // undefined: not loaded yet; null: no edge reported cache activity in the window.
  const [sum, setSum] = useState<CacheSyncSummary | null | undefined>(undefined);
  const [failed, setFailed] = useState(false);
  const load = () =>
    delivery.cacheSync().then(
      (v) => {
        setSum(v);
        setFailed(false);
      },
      () => setFailed(true),
    );
  useEffect(() => {
    if (canRead) void load();
  }, [s.id, canRead]);
  usePoll(() => void load(), 30_000, canRead);

  // Lookups in a targeted site and excluded servers never serve.
  const edges = edgeTargets(res?.targets ?? []);
  const t = syncTotals(
    sum,
    edges.map((x) => x.node_id),
  );
  const known = !!t && t.reporting > 0;
  const num = (v: number) => (known ? v.toLocaleString() : "—");
  const share = t ? peerHitShare(t.peerHits, t.cacheHits) : null;
  const span = windowText(t?.windowSeconds ?? 3600);
  return (
    <Card
      title="Cache sync"
      level={3}
      meta={known ? `${span} · ${t.reporting} of ${edges.length} edge${edges.length === 1 ? "" : "s"} with cache activity` : span}
      actions={<StatusBadge tone="good">Push on fill</StatusBadge>}
    >
      <div className="dl-sync-card">
        {!canRead ? (
          <p className="muted">Sync counters come from fleet telemetry, which your role cannot read.</p>
        ) : sum === undefined || !res ? (
          failed ? (
            <p className="muted">Sync counters could not be loaded.</p>
          ) : (
            <Loading label="Loading sync counters" />
          )
        ) : (
          <>
            <KpiBand label={`Cache sync of ${s.name}, ${span.toLowerCase()}`}>
              <Kpi label="Synced out" value={num(t?.out ?? 0)} sub="Fills pushed to other edges" />
              <Kpi label="Synced in" value={num(t?.in ?? 0)} sub="Objects received from other edges" />
              <Kpi label="Dropped" value={num(t?.dropped ?? 0)} tone={known && t.dropped > 0 ? "warn" : undefined} sub="Pushes and pulls that were lost" />
              <Kpi
                label="Peer hits"
                value={num(t?.peerHits ?? 0)}
                sub={known ? (share ? `${share} of ${t.cacheHits.toLocaleString()} cache hits` : "No cache hits yet") : "Hits served from synced objects"}
              />
            </KpiBand>
            <p className="muted small">
              {known
                ? "Summed over this service's edges. An edge counts sync for all its services together, so other syncing services on the same edges are included."
                : "No edge of this service reported cache activity in this window."}
            </p>
          </>
        )}
      </div>
    </Card>
  );
}

/**
 * Cache to share figures of a service that saves its fills to a share
 * (v43): its edges' counters over the last hour. Edges report them for all
 * their services together.
 */
function CacheShareCard({ s, res, canRead }: { s: DeliveryService; res: ServiceResolution | null; canRead: boolean }) {
  // undefined: not loaded yet; null: no edge reported cache activity in the window.
  const [sum, setSum] = useState<CacheSyncSummary | null | undefined>(undefined);
  const [failed, setFailed] = useState(false);
  const load = () =>
    delivery.cacheSync().then(
      (v) => {
        setSum(v);
        setFailed(false);
      },
      () => setFailed(true),
    );
  useEffect(() => {
    if (canRead) void load();
  }, [s.id, canRead]);
  usePoll(() => void load(), 30_000, canRead);

  // Lookups in a targeted site and excluded servers never serve.
  const edges = edgeTargets(res?.targets ?? []);
  const t = shareTotals(
    sum,
    edges.map((x) => x.node_id),
  );
  const known = !!t && t.reporting > 0;
  const num = (v: number) => (known ? v.toLocaleString() : "—");
  const part = t ? peerHitShare(t.hits, t.cacheHits) : null;
  const span = windowText(t?.windowSeconds ?? 3600);
  return (
    <Card
      title="Cache to share"
      level={3}
      meta={known ? `${span} · ${t.reporting} of ${edges.length} edge${edges.length === 1 ? "" : "s"} with cache activity` : span}
      actions={<StatusBadge tone="good">Saved to share</StatusBadge>}
    >
      <div className="dl-sync-card">
        {!canRead ? (
          <p className="muted">Share counters come from fleet telemetry, which your role cannot read.</p>
        ) : sum === undefined || !res ? (
          failed ? (
            <p className="muted">Share counters could not be loaded.</p>
          ) : (
            <Loading label="Loading share counters" />
          )
        ) : (
          <>
            <KpiBand label={`Cache to share of ${s.name}, ${span.toLowerCase()}`}>
              <Kpi label="Written" value={num(t?.written ?? 0)} sub="Fills saved to the share" />
              <Kpi
                label="Share hits"
                value={num(t?.hits ?? 0)}
                sub={known ? (part ? `${part} of ${t.cacheHits.toLocaleString()} cache hits` : "No cache hits yet") : "Hits served from share copies"}
              />
              <Kpi label="Dropped" value={num(t?.dropped ?? 0)} tone={known && t.dropped > 0 ? "warn" : undefined} sub="Fills that could not be saved" />
              <Kpi label="Evicted" value={num(t?.evicted ?? 0)} sub="Files deleted to stay under the cap" />
            </KpiBand>
            <p className="muted small">
              {known
                ? "Summed over this service's edges. An edge counts cache to share for all its services together, so other services on the same edges that save to a share are included."
                : "No edge of this service reported cache activity in this window."}
            </p>
          </>
        )}
      </div>
    </Card>
  );
}
function RolloutsLink({ id }: { id: string }) {
  const to = `/delivery?service=${encodeURIComponent(id)}#rollouts`;
  return (
    <a className="button small-btn" href={to} onClick={linkHandler(to)}>
      Drafts and rollouts
    </a>
  );
}

const filterOptions = [
  { value: "all", label: "All" },
  { value: "serving", label: "Serving" },
  { value: "blocked", label: "Blocked" },
] as const;

function Readiness({ s, res, failed }: { s: DeliveryService; res: ServiceResolution | null; failed: boolean }) {
  const [filter, setFilter] = useState<TargetFilter>("all");
  const [q, setQ] = useState("");
  const rows = useMemo(() => {
    const needle = q.trim().toLowerCase();
    return (res?.targets ?? [])
      .filter((t) => filter === "all" || (filter === "serving" ? t.state === "serving" : t.state !== "serving" && !neverServes(t.state)))
      .filter((t) => !needle || t.name.toLowerCase().includes(needle) || (targetStateText[t.state] ?? t.state).toLowerCase().includes(needle))
      .sort((a, b) => Number(a.state === "serving") - Number(b.state === "serving") || a.name.localeCompare(b.name));
  }, [res, filter, q]);
  const total = res?.targets.length ?? 0;
  // Blocked counts edges meant to serve: a lookup or an excluded server is listed, but it was never going to serve.
  const edges = edgeTargets(res?.targets ?? []).length;
  const blocked = edges - (res?.serving ?? 0);
  const shown = rows.slice(0, 200);
  return (
    <Card
      title="Target readiness"
      level={3}
      meta={res ? `${edges} edge${edges === 1 ? "" : "s"}${total > edges ? ` · ${total - edges} not counted (excluded or no edge role)` : ""}` : undefined}
      flush
      actions={
        res ? (
          <>
            <b className="tone-good">{res.serving} serving</b>
            <b className={blocked ? "tone-warn" : "tone-muted"}>{blocked} blocked</b>
          </>
        ) : undefined
      }
    >
      {!res ? (
        <div className="ui-card-body">{failed ? <p className="muted">Targets could not be resolved.</p> : <Loading label="Resolving targets" />}</div>
      ) : total === 0 ? (
        <div className="ui-card-body">
          <p className="tone-warn">No servers match the placement.</p>
        </div>
      ) : (
        <>
          <div className="dl-toolbar">
            <input type="search" value={q} placeholder="Find server or reason" aria-label={`Find a target of ${s.name}`} onChange={(e) => setQ(e.target.value)} />
            <Segmented label="Show targets" options={filterOptions} value={filter} onChange={setFilter} />
          </div>
          <DataTable
            caption={`Servers selected for ${s.name}`}
            compact
            rows={shown}
            rowKey={(t) => t.node_id}
            empty={
              <div className="ui-card-body">
                <p className="muted">No matching servers.</p>
              </div>
            }
            columns={[
              {
                id: "server",
                header: "Server",
                rowHeader: true,
                cell: (t) => (
                  <a href={nodePath(t.node_id)} onClick={linkHandler(nodePath(t.node_id))}>
                    {t.name}
                  </a>
                ),
              },
              {
                id: "state",
                header: "Readiness",
                cell: (t) => (
                  <>
                    <StatusBadge tone={t.state === "serving" ? "good" : neverServes(t.state) ? "muted" : "warn"}>{targetStateText[t.state] ?? t.state}</StatusBadge>
                    {t.state === "unsupported" ? (
                      <span className="eg-unsupported">
                        {t.message ?? `This server runs a version without ${(t.missing ?? []).map((m) => edgeFeatureText[m] ?? m).join(", ") || "a feature this service needs"}; upgrade it.`}{" "}
                        <a href={nodePath(t.node_id)} onClick={linkHandler(nodePath(t.node_id))}>
                          Open {t.name}
                        </a>
                      </span>
                    ) : null}
                  </>
                ),
              },
              { id: "delivered", header: "Delivered", optional: true, cell: (t) => (t.delivered ? "Yes" : "No") },
              { id: "path", header: s.origin.kind === "proxy" ? "Origin" : "Share folder", optional: true, cell: (t) => <span className="mono small">{t.path ?? "—"}</span> },
            ]}
          />
          {rows.length > shown.length ? <p className="muted small dl-more">{rows.length - shown.length} more · refine the search.</p> : null}
        </>
      )}
    </Card>
  );
}
