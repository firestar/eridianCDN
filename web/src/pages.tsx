import { forwardRef, type Ref } from "react";
import { can } from "./access";
import { api } from "./api/client";
import type { Session, VersionInfo } from "./api/types";
import { Empty, ErrorState, Loading } from "./components/States";
import { ops } from "./ops/api";
import { eventSummary, subjectHref } from "./ops/model";
import { useApi, type Connection } from "./hooks";
import type { Section } from "./nav";
import { FleetOverview } from "./network/FleetOverview";
import { linkHandler } from "./router";
import { useLabels } from "./servers/common";

export const PageHeading = forwardRef<HTMLHeadingElement, { title: string; summary?: string }>(function PageHeading(
  { title, summary },
  ref,
) {
  return (
    <div className="page-head">
      <h1 ref={ref} tabIndex={-1}>
        {title}
      </h1>
      {summary ? <p className="muted">{summary}</p> : null}
    </div>
  );
});

function VersionPanel({ v }: { v: VersionInfo }) {
  const rows: [string, string][] = [
    ["Version", v.version],
    ["Commit", v.commit],
    ["Built", v.build_date],
    ["Platform", `${v.platform.os}/${v.platform.arch}`],
    ["Go", v.go_version],
    ["API", v.api_version],
  ];
  return (
    <dl className="kv">
      {rows.map(([k, val]) => (
        <div key={k}>
          <dt>{k}</dt>
          <dd>{val || "—"}</dd>
        </div>
      ))}
      <div>
        <dt>Schemas</dt>
        <dd>
          <ul className="chips" aria-label="Supported schemas">
            {v.schemas.map((s) => (
              <li key={s}>{s}</li>
            ))}
          </ul>
        </dd>
      </div>
    </dl>
  );
}

const connLabel: Record<Connection["kind"], string> = {
  connecting: "Checking…",
  ok: "Serving",
  degraded: "Not ready",
  unreachable: "Unreachable",
  offline: "Browser offline",
};

export function Overview({
  section,
  session,
  conn,
  recheck,
  headingRef,
}: {
  section: Section;
  session: Session;
  conn: Connection;
  recheck: () => void;
  headingRef: Ref<HTMLHeadingElement>;
}) {
  const [version, reload] = useApi((signal) => api.version(signal));
  const fleet = can(session, "cluster.read");
  const edit = can(session, "cluster.edit");
  return (
    <>
      <PageHeading ref={headingRef} title={section.title} summary={section.summary} />
      {edit ? (
        <div className="actions page-actions" aria-label="Quick actions" role="group">
          <a className="button" href="/servers#enrollment" onClick={linkHandler("/servers#enrollment")}>
            Add server
          </a>
          <a className="button primary" href="/shares#create" onClick={linkHandler("/shares#create")}>
            Create share
          </a>
        </div>
      ) : null}
      {fleet ? <FleetPanels /> : null}
      <div className="grid">
        <section className="panel" aria-labelledby="area-controller">
          <h2 id="area-controller" tabIndex={-1}>
            Controller status
          </h2>
          <p className="health-line">
            Health: <span className={`dot dot-${conn.kind}`} aria-hidden="true" />
            <strong>{connLabel[conn.kind]}</strong>
            {conn.kind === "ok" || conn.kind === "degraded" ? <span className="muted"> · {conn.health.status}</span> : null}
          </p>
          {version.state === "loading" ? <Loading label="Loading controller build" /> : null}
          {version.state === "error" ? (
            <ErrorState
              error={version.error}
              onRetry={() => {
                reload();
                recheck();
              }}
            />
          ) : null}
          {version.state === "ready" ? <VersionPanel v={version.data} /> : null}
        </section>
        {can(session, "audit.read") ? <RecentActivity /> : null}
      </div>
    </>
  );
}

/** Latest audit events with links to their subjects (preview "Recent activity"). */
function RecentActivity() {
  const [events, reload] = useApi((signal) => ops.audit({}, undefined, signal));
  const href = "/operations#audit";
  return (
    <section className="panel stack" aria-labelledby="area-activity">
      <h2 id="area-activity" tabIndex={-1}>
        Recent activity
      </h2>
      {events.state === "loading" ? <Loading label="Loading activity" /> : null}
      {events.state === "error" ? <ErrorState error={events.error} onRetry={reload} /> : null}
      {events.state === "ready" && events.data.items.length === 0 ? <Empty title="No activity yet" /> : null}
      {events.state === "ready" && events.data.items.length ? (
        <ul className="link-list">
          {events.data.items.slice(0, 6).map((ev) => {
            const s = eventSummary(ev);
            // Job events read "Succeeded" on a job timeline; name the job here.
            const title = ev.type.startsWith("job.") ? `Job ${s.title.charAt(0).toLowerCase()}${s.title.slice(1)}` : s.title;
            const to = subjectHref(ev.subject);
            return (
              <li key={ev.id}>
                {to ? (
                  <a href={to} onClick={linkHandler(to)}>
                    {title}
                  </a>
                ) : (
                  title
                )}{" "}
                <span className="muted small">
                  <time dateTime={ev.time}>{new Date(ev.time).toLocaleString()}</time>
                  {s.detail ? ` · ${s.detail}` : ""}
                </span>
              </li>
            );
          })}
        </ul>
      ) : null}
      <a href={href} onClick={linkHandler(href)}>
        View audit log
      </a>
    </section>
  );
}

function FleetPanels() {
  const labels = useLabels();
  return (
    <div className="stack wide overview-fleet">
      <FleetOverview labels={labels} />
    </div>
  );
}

export function SectionPage({ section, headingRef }: { section: Section; headingRef: Ref<HTMLHeadingElement> }) {
  return (
    <>
      <PageHeading ref={headingRef} title={section.title} summary={section.summary} />
      <div className="grid">
        {section.areas.map((a) => (
          <section key={a.id} className="panel" aria-labelledby={`area-${a.id}`}>
            <h2 id={`area-${a.id}`} tabIndex={-1}>
              {a.title}
            </h2>
            <Empty title="Not connected in this build">
              This view is not wired to the controller API yet. No simulated data is shown.
            </Empty>
          </section>
        ))}
      </div>
    </>
  );
}

export function NotFound({ path, headingRef }: { path: string; headingRef: Ref<HTMLHeadingElement> }) {
  return (
    <>
      <PageHeading ref={headingRef} title="Page not found" />
      <Empty
        title={`Nothing lives at ${path}`}
        action={
          <a className="button" href="/overview" onClick={linkHandler("/overview")}>
            Go to Overview
          </a>
        }
      />
    </>
  );
}

/** A section the session's role or customer scope does not reach. */
export function NoAccess({ section, headingRef }: { section: Section; headingRef: Ref<HTMLHeadingElement> }) {
  return (
    <>
      <PageHeading ref={headingRef} title={section.title} />
      <Empty
        title="Your access does not include this area"
        action={
          <a className="button" href="/overview" onClick={linkHandler("/overview")}>
            Go to Overview
          </a>
        }
      >
        Your role or customer scope does not cover {section.title}. Ask an owner to change your access.
      </Empty>
    </>
  );
}