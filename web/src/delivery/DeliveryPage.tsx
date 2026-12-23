// Delivery section (cards 17, 29): publish a share or proxy origin as a
// service, manage origins, domains and certificates and roll out changes in
// stages. The service list comes first; ?service=… on the Services tab opens
// one service as a detail page. Tabs are addressed by hash like the Servers
// views, so console search lands on them. Zone routing and URL tests live on
// the Zones page (ZonesPage.tsx); old /delivery#zones and #test links
// redirect there.

import { useCallback, useEffect, useState, type Ref } from "react";
import { can } from "../access";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { ErrorState } from "../components/States";
import type { Section } from "../nav";
import { linkHandler, navigate, useLocation } from "../router";
import { useLabels } from "../servers/common";
import { toApiError } from "../setup";
import { PageHeader } from "../ui";
import { delivery, type Certificate, type DeliveryService, type ServiceRate, type ZoneRoute } from "./api";
import "./delivery.css";
import { DomainsView } from "./Domains";
import { OriginsView } from "./Origins";
import { RolloutsView } from "./Rollouts";
import { ServiceDetail, ServicesView } from "./Services";
import { DELIVERY, ZONES } from "./serviceModel";

export { DELIVERY, ZONES };

/** Delivery hashes that moved to the Zones page. */
const MOVED = ["zones", "test"];

const tabs = [
  { id: "services", title: "Services" },
  { id: "origins", title: "Origins" },
  { id: "domains", title: "Domains" },
  { id: "rollouts", title: "Rollouts" },
] as const;

export interface DeliveryData {
  services: DeliveryService[];
  /** Request rate and egress per service ID; absent for services with no reported usage. */
  rates: Record<string, ServiceRate>;
  /** Latest rollout ID per service ID; a listed service missing here was never rolled out. undefined: the controller does not say. */
  rollouts: Record<string, string> | undefined;
  zones: ZoneRoute[];
  certificates: Certificate[];
  error: ApiError | null;
  loaded: boolean;
  reload: () => void;
  serviceName: (id: string) => string;
}

interface Loaded {
  services: DeliveryService[];
  rates: Record<string, ServiceRate>;
  rollouts: Record<string, string> | undefined;
  zones: ZoneRoute[];
  certificates: Certificate[];
}

export function useDelivery(readsZones: boolean): DeliveryData {
  const [data, setData] = useState<Loaded>({ services: [], rates: {}, rollouts: undefined, zones: [], certificates: [] });
  const [error, setError] = useState<ApiError | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    // Zones are infrastructure (cluster.read); customer-scoped members see services only.
    Promise.all([
      delivery.servicesWithRates(ctl.signal),
      readsZones ? delivery.zones(ctl.signal) : Promise.resolve([]),
      delivery.certificates(ctl.signal),
    ]).then(
      ([{ services, rates, rollouts }, zones, certificates]) => {
        if (ctl.signal.aborted) return;
        setData({
          services: services.sort((a, b) => a.name.localeCompare(b.name)),
          rates,
          rollouts,
          zones: zones.sort((a, b) => a.hostname.localeCompare(b.hostname)),
          certificates: certificates.sort((a, b) => a.name.localeCompare(b.name)),
        });
        setError(null);
        setLoaded(true);
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        setError(toApiError(e));
        setLoaded(true);
      },
    );
    return () => ctl.abort();
  }, [nonce, readsZones]);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  return { ...data, error, loaded, reload, serviceName: (id) => data.services.find((s) => s.id === id)?.name ?? id };
}

export function DeliveryPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const labels = useLabels();
  const readsZones = can(session, "cluster.read");
  const data = useDelivery(readsZones);
  const moved = readsZones && MOVED.includes(loc.hash);
  useEffect(() => {
    if (moved) navigate(`${ZONES}${loc.search ? `?${loc.search}` : ""}#${loc.hash}`, { replace: true });
  }, [moved, loc.search, loc.hash]);
  const tab = tabs.find((t) => t.id === loc.hash)?.id ?? "services";
  const q = new URLSearchParams(loc.search);
  if (moved) return null;
  const serviceId = q.get("service") ?? "";
  // Deep links (?service=…) from servers, shares and audit open the service itself.
  const detail = tab === "services" && serviceId ? data.services.find((s) => s.id === serviceId) : undefined;
  const errors = (
    <>
      {data.error ? <ErrorState error={data.error} onRetry={data.reload} /> : null}
      {labels.error ? <ErrorState error={labels.error} onRetry={labels.reload} /> : null}
    </>
  );
  if (detail) {
    return (
      <>
        {errors}
        <ServiceDetail key={detail.id} s={detail} session={session} labels={labels} data={data} headingRef={headingRef} />
      </>
    );
  }
  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      <nav className="tabs" aria-label="Delivery views">
        {tabs.map((t) => {
          const href = `${DELIVERY}#${t.id}`;
          return (
            <a key={t.id} href={href} aria-current={tab === t.id ? "page" : undefined} onClick={linkHandler(href)}>
              {t.title}
            </a>
          );
        })}
      </nav>
      {errors}
      {tab === "services" ? <ServicesView session={session} labels={labels} data={data} focusId={serviceId} /> : null}
      {tab === "origins" ? <OriginsView session={session} labels={labels} data={data} /> : null}
      {tab === "domains" ? <DomainsView session={session} data={data} /> : null}
      {tab === "rollouts" ? <RolloutsView session={session} labels={labels} data={data} draftId={q.get("draft") ?? ""} serviceId={serviceId} /> : null}
    </>
  );
}
