// Delivery section (cards 17, 29): publish a share or proxy origin as a
// service, manage origins, domains and certificates, roll out changes in
// stages, route services through zone lookups and test URLs end to end
// (with failure simulations). Tabs are addressed by hash like the Servers
// views, so console search lands on them.

import { useCallback, useEffect, useState, type Ref } from "react";
import { can } from "../access";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { ErrorState } from "../components/States";
import type { Section } from "../nav";
import { PageHeading } from "../pages";
import { linkHandler, useLocation } from "../router";
import { useLabels } from "../servers/common";
import { toApiError } from "../setup";
import { delivery, type Certificate, type DeliveryService, type ZoneRoute } from "./api";
import { DomainsView } from "./Domains";
import { OriginsView } from "./Origins";
import { RolloutsView } from "./Rollouts";
import { RouteTestView } from "./RouteTest";
import { ServicesView } from "./Services";
import { ZonesView } from "./Zones";

export const DELIVERY = "/delivery";

const tabs = [
  { id: "services", title: "Services" },
  { id: "origins", title: "Origins" },
  { id: "domains", title: "Domains" },
  { id: "rollouts", title: "Rollouts" },
  { id: "zones", title: "Zones" },
  { id: "test", title: "Test a URL" },
] as const;

export interface DeliveryData {
  services: DeliveryService[];
  zones: ZoneRoute[];
  certificates: Certificate[];
  error: ApiError | null;
  loaded: boolean;
  reload: () => void;
  serviceName: (id: string) => string;
}

function useDelivery(readsZones: boolean): DeliveryData {
  const [data, setData] = useState<{ services: DeliveryService[]; zones: ZoneRoute[]; certificates: Certificate[] }>({ services: [], zones: [], certificates: [] });
  const [error, setError] = useState<ApiError | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    // Zones are infrastructure (cluster.read); customer-scoped members see services only.
    Promise.all([
      delivery.services(ctl.signal),
      readsZones ? delivery.zones(ctl.signal) : Promise.resolve([]),
      delivery.certificates(ctl.signal),
    ]).then(
      ([services, zones, certificates]) => {
        if (ctl.signal.aborted) return;
        setData({
          services: services.sort((a, b) => a.name.localeCompare(b.name)),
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
  const shown = tabs.filter((t) => readsZones || (t.id !== "zones" && t.id !== "test"));
  const tab = shown.find((t) => t.id === loc.hash)?.id ?? "services";
  const q = new URLSearchParams(loc.search);
  return (
    <>
      <PageHeading ref={headingRef} title={section.title} summary={section.summary} />
      <nav className="tabs" aria-label="Delivery views">
        {shown.map((t) => {
          const href = `${DELIVERY}#${t.id}`;
          return (
            <a key={t.id} href={href} aria-current={tab === t.id ? "page" : undefined} onClick={linkHandler(href)}>
              {t.title}
            </a>
          );
        })}
      </nav>
      {data.error ? <ErrorState error={data.error} onRetry={data.reload} /> : null}
      {labels.error ? <ErrorState error={labels.error} onRetry={labels.reload} /> : null}
      {tab === "services" ? <ServicesView session={session} labels={labels} data={data} focusId={q.get("service") ?? ""} /> : null}
      {tab === "origins" ? <OriginsView session={session} labels={labels} data={data} /> : null}
      {tab === "domains" ? <DomainsView session={session} data={data} /> : null}
      {tab === "rollouts" ? <RolloutsView session={session} labels={labels} data={data} draftId={q.get("draft") ?? ""} serviceId={q.get("service") ?? ""} /> : null}
      {tab === "zones" ? <ZonesView session={session} labels={labels} data={data} serviceId={q.get("service") ?? ""} /> : null}
      {tab === "test" ? <RouteTestView labels={labels} data={data} initialZone={q.get("zone") ?? ""} initialPath={q.get("path") ?? ""} /> : null}
    </>
  );
}
