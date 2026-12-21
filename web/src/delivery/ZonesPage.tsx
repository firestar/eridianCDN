// Zones section (design nav "Zones"): file placement, zone routing and
// end-to-end URL tests on their own page. Placement shows one share inline
// (the share's own Placement view, chosen with a selector); routing and URL
// tests reuse the Delivery zone views. /delivery#zones and /delivery#test
// redirect here with their query (?service=…, ?zone=…&path=…) intact.

import { useCallback, useEffect, useState, type Ref } from "react";
import type { ApiError } from "../api/client";
import { shares as sharesApi, type PlacementStatus, type ShareDoc } from "../api/shares";
import type { Session, ShareMember } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { linkHandler, navigate, useLocation } from "../router";
import { canEdit, useLabels, usePoll, type Labels } from "../servers/common";
import { Field, toApiError } from "../setup";
import { sharePath } from "../shares/model";
import { Placement } from "../shares/Placement";
import type { ShareCtx } from "../shares/ShareDetail";
import { Card, PageHeader, useToast } from "../ui";
import "./delivery.css";
import { useDelivery, type DeliveryData } from "./DeliveryPage";
import { ResilienceView } from "./Resilience";
import { RoutePreviewView } from "./RoutePreview";
import { RouteTestView } from "./RouteTest";
import { ZONES } from "./serviceModel";
import { ZonesView } from "./Zones";

const tabs = [
  { id: "placement", title: "File placement" },
  { id: "zones", title: "Zone routing" },
  { id: "test", title: "Test URL" },
  { id: "resilience", title: "Resilience" },
] as const;

export function ZonesPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const labels = useLabels();
  const data = useDelivery(true);
  const tab = tabs.find((t) => t.id === loc.hash)?.id ?? "zones";
  const q = new URLSearchParams(loc.search);
  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      <nav className="tabs" aria-label="Zone tools">
        {tabs.map((t) => {
          const href = `${ZONES}#${t.id}`;
          return (
            <a key={t.id} href={href} aria-current={tab === t.id ? "page" : undefined} onClick={linkHandler(href)}>
              {t.title}
            </a>
          );
        })}
      </nav>
      {data.error ? <ErrorState error={data.error} onRetry={data.reload} /> : null}
      {labels.error ? <ErrorState error={labels.error} onRetry={labels.reload} /> : null}
      {tab === "placement" ? <PlacementView session={session} labels={labels} data={data} shareId={q.get("share") ?? ""} /> : null}
      {tab === "zones" ? <ZonesView session={session} labels={labels} data={data} serviceId={q.get("service") ?? ""} dnsZoneId={q.get("dns") ?? ""} /> : null}
      {tab === "test" ? <RouteTestView labels={labels} data={data} initialZone={q.get("zone") ?? ""} initialPath={q.get("path") ?? ""} /> : null}
      {tab === "test" ? <RoutePreviewView labels={labels} data={data} initialZone={q.get("zone") ?? ""} /> : null}
      {tab === "resilience" ? <ResilienceView labels={labels} data={data} initialZone={q.get("zone") ?? ""} initialPath={q.get("path") ?? ""} /> : null}
    </>
  );
}

/** Placement of one share, chosen with ?share=… (default: the first published share, else the first share). */
function PlacementView({ session, labels, data, shareId }: { session: Session; labels: Labels; data: DeliveryData; shareId: string }) {
  const has = (sid: string | undefined) => !!sid && labels.shares.some((s) => s.id === sid);
  const published = data.services.find((s) => s.origin.kind !== "proxy" && has(s.origin.share_id))?.origin.share_id;
  // Wait for the service list before falling back, so the default does not flip after loading.
  const id = has(shareId) ? shareId : (published ?? (data.loaded ? (labels.shares[0]?.id ?? "") : ""));
  const to = id ? sharePath(id, "placement") : "";
  return (
    <div className="stack wide">
      {labels.shares.length ? (
        <div className="dl-bar">
          <Field label="Share">
            {(p) => (
              <Combobox
                id={p.id}
                value={id}
                options={labels.shares.map((s) => ({ value: s.id, label: s.name }))}
                placeholder="Find share"
                onChange={(v) => v && navigate(`${ZONES}?share=${encodeURIComponent(v)}#placement`, { replace: true })}
              />
            )}
          </Field>
          {to ? (
            <a className="button small-btn" href={to} onClick={linkHandler(to)}>
              Open share
            </a>
          ) : null}
          <small className="muted">Placement controls storage. Publish services separately in Delivery.</small>
        </div>
      ) : (
        <Card title="File placement" titleId="area-placement">
          <Empty title="No shares yet">Placement decides which sites and servers hold each share's files. Create a share to place it.</Empty>
        </Card>
      )}
      {id ? <SharePlacement key={id} id={id} session={session} labels={labels} /> : null}
    </div>
  );
}

/** Loads one share the way its own page does and renders the shares Placement view. */
function SharePlacement({ id, session, labels }: { id: string; session: Session; labels: Labels }) {
  const edit = canEdit(session);
  const toast = useToast();
  const [share, setShare] = useState<ShareDoc | null>(null);
  const [members, setMembers] = useState<ShareMember[]>([]);
  const [placement, setPlacement] = useState<PlacementStatus | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const [s, m, p] = await Promise.all([sharesApi.get(id, signal), sharesApi.members(id, signal), sharesApi.placement(id, signal)]);
        if (signal?.aborted) return;
        setShare(s);
        setMembers(m);
        setPlacement(p);
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [id],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), 10_000, !busy);

  const notify = useCallback((message: string) => toast({ tone: "good", title: message }), [toast]);
  const attempt: ShareCtx["attempt"] = useCallback(
    async (what, fn) => {
      setBusy(true);
      try {
        await fn();
        notify(what);
        await load();
        return null;
      } catch (e) {
        const err = toApiError(e);
        if (err.code === "revision_mismatch") await load();
        return err;
      } finally {
        setBusy(false);
      }
    },
    [load, notify],
  );
  const run: ShareCtx["run"] = useCallback(
    async (what, fn) => {
      const err = await attempt(what, fn);
      if (err) {
        setError(err);
        toast({ tone: "bad", title: "Change not applied", detail: err.message });
      }
      return !err;
    },
    [attempt, toast],
  );

  if (!share) return error ? <ErrorState error={error} onRetry={() => void load()} /> : <Loading label="Loading placement" />;
  const ctx: ShareCtx = { share, members, placement, edit, busy, run, attempt, notify, reload: () => load(), labels };
  return (
    <>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      <Placement ctx={ctx} />
    </>
  );
}
