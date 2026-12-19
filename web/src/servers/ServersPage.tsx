// Servers section (card 23, v25 layout): the inventory at /servers, server
// detail pages at /servers/nodes/{id}, and two views addressed by hash so
// console search and older links land on them: Add server (#enrollment)
// and Sites and groups (#sites).

import type { Ref } from "react";
import type { Session } from "../api/types";
import type { Section } from "../nav";
import { useLocation } from "../router";
import { PageHeader } from "../ui";
import { AddServer } from "./AddServer";
import { SERVERS, useLabels } from "./common";
import { Inventory } from "./Inventory";
import { LabelsView } from "./Labels";
import { NodeDetail } from "./NodeDetail";
import "./servers.css";

export function ServersPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const labels = useLabels();
  const m = /^\/servers\/nodes\/([^/]+)$/.exec(loc.path);
  if (m) {
    const from = new URLSearchParams(loc.search).get("from") ?? "";
    return <NodeDetail id={decodeURIComponent(m[1]!)} from={from} session={session} labels={labels} headingRef={headingRef} />;
  }
  if (loc.hash === "enrollment") return <AddServer session={session} labels={labels} search={loc.search} headingRef={headingRef} />;
  if (loc.hash === "sites") {
    return (
      <>
        <PageHeader
          ref={headingRef}
          title="Sites and groups"
          back={{ to: SERVERS, label: "Servers" }}
          summary="A server belongs to at most one site and any number of groups. Services target sites, groups and servers."
        />
        <LabelsView session={session} labels={labels} />
      </>
    );
  }
  return <Inventory session={session} labels={labels} search={loc.search} title={section.title} headingRef={headingRef} />;
}
