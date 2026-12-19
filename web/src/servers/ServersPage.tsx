// Servers section (card 23): inventory, enrollment and sites/groups as
// tabs addressed by hash (so console search lands on them), plus server
// detail pages at /servers/nodes/{id}.

import type { Ref } from "react";
import type { Session } from "../api/types";
import type { Section } from "../nav";
import { PageHeading } from "../pages";
import { linkHandler, useLocation } from "../router";
import { SERVERS, useLabels } from "./common";
import { Enrollment } from "./Enrollment";
import { Inventory } from "./Inventory";
import { LabelsView } from "./Labels";
import { NodeDetail } from "./NodeDetail";

const tabs = [
  { id: "inventory", title: "Inventory" },
  { id: "enrollment", title: "Enrollment" },
  { id: "sites", title: "Sites and groups" },
] as const;

export function ServersPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const labels = useLabels();
  const m = /^\/servers\/nodes\/([^/]+)$/.exec(loc.path);
  if (m) {
    const from = new URLSearchParams(loc.search).get("from") ?? "";
    return <NodeDetail id={decodeURIComponent(m[1]!)} from={from} session={session} labels={labels} headingRef={headingRef} />;
  }
  const tab = tabs.find((t) => t.id === loc.hash)?.id ?? "inventory";
  const search = tab === "inventory" ? loc.search : "";
  return (
    <>
      <PageHeading ref={headingRef} title={section.title} summary={section.summary} />
      <nav className="tabs" aria-label="Servers views">
        {tabs.map((t) => {
          const href = `${SERVERS}${t.id === "inventory" && loc.search ? `?${loc.search}` : ""}#${t.id}`;
          return (
            <a key={t.id} href={href} aria-current={tab === t.id ? "page" : undefined} onClick={linkHandler(href)}>
              {t.title}
            </a>
          );
        })}
      </nav>
      {tab === "inventory" ? <Inventory session={session} labels={labels} search={search} /> : null}
      {tab === "enrollment" ? <Enrollment session={session} /> : null}
      {tab === "sites" ? <LabelsView session={session} labels={labels} /> : null}
    </>
  );
}
