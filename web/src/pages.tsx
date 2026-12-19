import type { ReactNode, Ref } from "react";
import { can } from "./access";
import { api } from "./api/client";
import type { Session, VersionInfo } from "./api/types";
import { Empty, ErrorState, Loading } from "./components/States";
import { ops } from "./ops/api";
import { eventSummary, subjectHref } from "./ops/model";
import { useApi, type Connection } from "./hooks";
import type { Section } from "./nav";
import { Entry, EntryList, FleetOverview } from "./network/FleetOverview";
import { linkHandler } from "./router";
import { useLabels } from "./servers/common";
import { Card, PageHeader, StatusDot, utcClock, type Tone } from "./ui";

/** Page title row; the shared PageHeader (title, summary, back, actions). */
export const PageHeading = PageHeader;

/** Build facts of the controller. Wire schema names are internal and never listed. */
function VersionPanel({ v }: { v: VersionInfo }) {
  const built = Date.parse(v.build_date);
  const rows: [string, string][] = [
    ["Version", v.version],
    ["Commit", v.commit.slice(0, 12)],
    ["Built", Number.isNaN(built) ? v.build_date : new Date(built).toLocaleDateString()],
    ["Platform", `${v.platform.os}/${v.platform.arch}`],
    ["API", v.api_version],
  ];
  return (
    <dl className="kv compact">
      {rows.map(([k, val]) => (
        <div key={k}>
          <dt>{k}</dt>
          <dd>{val || "—"}</dd>
        </div>
      ))}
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
const connTone: Record<Connection["kind"], Tone> = {
  connecting: "muted",
  ok: "good",
  degraded: "warn",
  unreachable: "bad",
  offline: "bad",
};

/** Small card: controller health and the build it runs. */
function ControllerCard({ conn, recheck }: { conn: Connection; recheck: () => void }) {
  const [version, reload] = useApi((signal) => api.version(signal));
  return (
    <Card
      title="Controller"
      titleId="area-controller"
      actions={
        <StatusDot tone={connTone[conn.kind]}>
          {connLabel[conn.kind]}
          {conn.kind === "degraded" ? ` · ${conn.health.status}` : ""}
        </StatusDot>
      }
    >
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
    </Card>
  );
}

export function Overview({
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
  const fleet = can(session, "cluster.read");
  const edit = can(session, "cluster.edit");
  const controller = <ControllerCard conn={conn} recheck={recheck} />;
  const activity = can(session, "audit.read") ? <RecentActivity /> : null;
  return (
    <>
      <PageHeading
        ref={headingRef}
        title="Cluster overview"
        actions={
          edit ? (
            <>
              <a className="button" href="/servers#enrollment" onClick={linkHandler("/servers#enrollment")}>
                Add server
              </a>
              <a className="button primary" href="/shares#create" onClick={linkHandler("/shares#create")}>
                + Create share
              </a>
            </>
          ) : undefined
        }
      />
      {fleet ? (
        <FleetPanels session={session} controller={controller} activity={activity} />
      ) : (
        <div className="ov">
          <div className="ov-cols">
            <div className="ov-col">{activity}</div>
            <div className="ov-col">{controller}</div>
          </div>
        </div>
      )}
    </>
  );
}

/** Latest audit events with links to their subjects (design "Recent activity"). */
function RecentActivity() {
  const [events, reload] = useApi((signal) => ops.audit({}, undefined, signal));
  const href = "/operations#audit";
  return (
    <Card
      title="Recent activity"
      titleId="area-activity"
      flush
      actions={
        <a href={href} onClick={linkHandler(href)}>
          View audit log
        </a>
      }
    >
      {events.state === "loading" ? <Loading label="Loading activity" /> : null}
      {events.state === "error" ? <ErrorState error={events.error} onRetry={reload} /> : null}
      {events.state === "ready" && events.data.items.length === 0 ? <Empty title="No activity yet" /> : null}
      {events.state === "ready" && events.data.items.length ? (
        <EntryList label="Recent activity">
          {events.data.items.slice(0, 6).map((ev) => {
            const s = eventSummary(ev);
            // Job events read "Succeeded" on a job timeline; name the job here.
            const title = ev.type.startsWith("job.") ? `Job ${s.title.charAt(0).toLowerCase()}${s.title.slice(1)}` : s.title;
            const at = new Date(ev.time);
            return (
              <Entry
                key={ev.id}
                {...(subjectHref(ev.subject) ? { to: subjectHref(ev.subject) } : {})}
                tone={s.bad ? "bad" : "muted"}
                title={title}
                detail={
                  <>
                    <time dateTime={ev.time} title={at.toLocaleString()}>
                      {at.toISOString().slice(0, 10)} {utcClock(at)} UTC
                    </time>
                    {s.detail ? ` · ${s.detail}` : ""}
                  </>
                }
              />
            );
          })}
        </EntryList>
      ) : null}
    </Card>
  );
}

function FleetPanels({ session, controller, activity }: { session: Session; controller: ReactNode; activity: ReactNode }) {
  const labels = useLabels();
  return <FleetOverview labels={labels} session={session} controller={controller} activity={activity} />;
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