// Confirmation before a live service changes delivery mode (contract v51
// section 10): what the switch does to requests and the cache, the DNS
// records that change, the servers too old to serve a site, and the
// preview's warnings. Shown when a rollout of such a draft is started.

import { useEffect, useState } from "react";
import { StatusBadge, ReviewDialog } from "../../ui";
import type { DeliveryService, ServicePreview, ServiceRequest } from "../api";
import { siteDns } from "./api";
import { dnsChangeInfo, dnsChanges, isSite, modeLabel, switchProblems, type ModeSwitch, type ServiceDnsStatus } from "./model";
import "./site.css";

export function ModeSwitchDialog({
  open,
  sw,
  current,
  next,
  pv,
  busy,
  error,
  onConfirm,
  onClose,
}: {
  open: boolean;
  sw: ModeSwitch | null;
  /** The live service. */
  current: DeliveryService | undefined;
  /** The draft's settings. */
  next: ServiceRequest;
  /** The draft's preview, its problems already in plain words (site/model siteProblemText). */
  pv: ServicePreview | null;
  busy: boolean;
  error?: string | undefined;
  onConfirm: () => void;
  onClose: () => void;
}) {
  // The live service's records, to say which are removed or replaced. Without them the list is what the settings alone tell.
  const [st, setSt] = useState<ServiceDnsStatus | null>(null);
  const liveDnsId = current && isSite(current) && current.delivery?.dns ? current.id : "";
  useEffect(() => {
    if (!open || !liveDnsId) return;
    const ctl = new AbortController();
    siteDns.status(liveDnsId, ctl.signal).then(
      (s) => !ctl.signal.aborted && setSt(s),
      () => undefined,
    );
    return () => ctl.abort();
  }, [open, liveDnsId]);
  if (!sw) return null;
  const toSite = sw.to === "site";
  const records = dnsChanges(current, next, st);
  const old = (pv?.targets ?? []).filter((t) => t.after === "unsupported");
  const serving = pv?.summary.serving_after;
  const problems = switchProblems(pv?.problems ?? []);
  const name = next.name || current?.name || "this service";
  return (
    <ReviewDialog
      open={open}
      title={`Switch ${name} to ${toSite ? "Whole site" : "Files"}`}
      changes={[{ label: "Delivery mode", before: modeLabel(sw.from), after: modeLabel(sw.to) }]}
      impact={
        <div className="st-impact">
          <section aria-label="Requests">
            <h3>Requests</h3>
            <ul>
              {sw.requests.map((t) => (
                <li key={t}>{t}</li>
              ))}
            </ul>
          </section>
          <section aria-label="Cache">
            <h3>Cache</h3>
            <ul>
              {sw.cache.map((t) => (
                <li key={t}>{t}</li>
              ))}
            </ul>
          </section>
          <section aria-label="DNS records">
            <h3>DNS records</h3>
            <ul>
              {sw.dns.map((t) => (
                <li key={t}>{t}</li>
              ))}
            </ul>
            {records.length ? (
              <ul className="st-changes" aria-label="DNS records that change">
                {records.map((r) => (
                  <li key={`${r.name} ${r.type} ${r.change}`}>
                    <StatusBadge tone={dnsChangeInfo[r.change].tone}>{dnsChangeInfo[r.change].label}</StatusBadge>{" "}
                    <span className="mono">
                      {r.name} {r.type}
                    </span>{" "}
                    <span className="muted">{r.detail}</span>
                  </li>
                ))}
              </ul>
            ) : null}
          </section>
          {toSite ? (
            <section aria-label="Servers">
              <h3>Servers</h3>
              {!pv ? (
                <p className="muted">The preview is still loading: which servers can serve a whole site is not known yet.</p>
              ) : old.length ? (
                <>
                  <p className="tone-warn">
                    <b>
                      {old.length} server{old.length === 1 ? " is" : "s are"} too old to serve a whole site
                    </b>{" "}
                    and will answer 503 for it until upgraded: {old.map((t) => t.name).join(", ")}.
                    {serving !== undefined ? ` ${serving} server${serving === 1 ? "" : "s"} will serve it.` : ""}
                  </p>
                  <p className="muted">Upgrade them first, or leave them out of the placement. Eridian keeps them out of the site's DNS records.</p>
                </>
              ) : (
                <p>Every server in the placement can serve a whole site.</p>
              )}
            </section>
          ) : null}
          {problems.length ? (
            <section aria-label="From the preview">
              <h3>From the preview</h3>
              <ul className="st-problems">
                {problems.map((p, i) => (
                  <li key={i}>
                    <StatusBadge tone={p.severity === "error" ? "bad" : "warn"}>{p.severity === "error" ? "Problem" : "Warning"}</StatusBadge> {p.message}
                  </li>
                ))}
              </ul>
            </section>
          ) : null}
          {sw.notes.length ? (
            <section aria-label="Before you switch">
              <h3>Before you switch</h3>
              <ul>
                {sw.notes.map((t) => (
                  <li key={t}>{t}</li>
                ))}
              </ul>
            </section>
          ) : null}
          <p className="muted">Servers of later rollout stages keep the old mode until their stage is released. Rolling back restores it everywhere at once.</p>
        </div>
      }
      confirmLabel={`Switch to ${toSite ? "Whole site" : "Files"} and start rollout`}
      danger={!toSite}
      busy={busy}
      error={error}
      onConfirm={onConfirm}
      onClose={onClose}
      size="lg"
    />
  );
}
