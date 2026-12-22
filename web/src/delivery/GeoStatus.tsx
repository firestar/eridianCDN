// IP geolocation database status (contract v44): shown on the Zones page
// while a global zone exists. Lookups of global zones locate clients with
// this database; the licence (CC BY 4.0) requires the visible attribution.

import { useCallback, useEffect, useState } from "react";
import type { ApiError } from "../api/client";
import { ago, usePoll } from "../servers/common";
import { InlineError, toApiError } from "../setup";
import { Card, StatusBadge, useToast } from "../ui";
import { delivery, type GeoIPStatus } from "./api";
import { Facts } from "./parts";
import { GEO_ATTRIBUTION, geoAgeText, geoCanRefresh, geoStateInfo } from "./zoneModel";

/** The attribution the DB-IP licence requires, as a visible link. */
export function GeoAttribution() {
  return (
    <a className="geo-attr" href={GEO_ATTRIBUTION.href} target="_blank" rel="noopener noreferrer">
      {GEO_ATTRIBUTION.text}
    </a>
  );
}

const when = (iso?: string) => (iso ? `${ago(iso)} · ${new Date(iso).toLocaleString()}` : "—");

export function GeoStatusCard({ edit }: { edit: boolean }) {
  const toast = useToast();
  const [status, setStatus] = useState<GeoIPStatus | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  /** A refresh runs in the background: poll faster until its check time moves. */
  const [waiting, setWaiting] = useState<string | null>(null);

  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const s = await delivery.geoip(signal);
      if (signal?.aborted) return;
      setStatus(s);
      setError(null);
      setWaiting((w) => (w !== null && (s.checked_at ?? "") !== w ? null : w));
    } catch (e) {
      if (!signal?.aborted) setError(toApiError(e));
    }
  }, []);
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), waiting !== null ? 2_000 : 30_000);
  // A refresh that changes nothing visible must not poll fast forever.
  useEffect(() => {
    if (waiting === null) return;
    const t = setTimeout(() => setWaiting(null), 60_000);
    return () => clearTimeout(t);
  }, [waiting]);

  const refresh = async () => {
    setBusy(true);
    setError(null);
    try {
      const s = await delivery.geoipRefresh();
      setStatus(s);
      setWaiting(s.checked_at ?? "");
      toast({ tone: "good", title: "Refresh started", detail: "The database downloads in the background." });
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };

  const info = status ? geoStateInfo(status.state) : null;
  return (
    <Card
      title="IP geolocation"
      titleId="area-geoip"
      level={3}
      actions={
        <>
          {info ? <StatusBadge tone={info.tone}>{info.label}</StatusBadge> : null}
          {edit && status ? (
            <button type="button" className="small-btn" onClick={() => void refresh()} disabled={busy || waiting !== null || !geoCanRefresh(status)} aria-busy={busy || waiting !== null || undefined}>
              {waiting !== null ? "Refreshing…" : "Refresh now"}
            </button>
          ) : null}
        </>
      }
    >
      <p className="muted geo-lede">
        Lookups of global zones locate each client by IP address in this database and send it to the nearest site. {info?.hint}
      </p>
      {status ? (
        <Facts
          rows={[
            { label: "State", value: info?.label ?? status.state, tone: info?.tone === "muted" ? undefined : info?.tone },
            { label: "Version", value: status.version || "—", mono: !!status.version },
            { label: "Age", value: geoAgeText(status) },
            { label: "Downloaded", value: when(status.downloaded_at) },
            { label: "Last check", value: when(status.checked_at) },
            status.next_check ? { label: "Next check", value: new Date(status.next_check).toLocaleString() } : null,
            { label: "Last error", value: status.error || "None", tone: status.error ? "bad" : undefined },
          ]}
        />
      ) : error ? null : (
        <p className="muted">Loading database status…</p>
      )}
      <InlineError error={error} />
      <p className="small geo-attr-line">
        <GeoAttribution /> <span className="muted">· CC BY 4.0</span>
      </p>
    </Card>
  );
}
