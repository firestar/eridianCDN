// Accounts section (card 21): customers, team members, cloud accounts and
// DNS providers as hash tabs (search lands on them), with detail pages at
// /accounts/customers/{id} and /accounts/team/{id}. Tabs follow the
// session's permissions; a customer-scoped member sees Customers only.
// My account stays its own page (/me); the tab row links to it.

import type { Ref } from "react";
import type { Session } from "../api/types";
import { can } from "../access";
import { CloudAccounts } from "../cloud/CloudAccounts";
import { DnsAccounts } from "../delivery/DnsProviders";
import type { Section } from "../nav";
import { PageHeader } from "../ui";
import { linkHandler, useLocation } from "../router";
import "./accounts.css";
import { CustomerDetail, CustomersView } from "./Customers";
import { ACCOUNTS } from "./model";
import { MemberDetail, TeamView } from "./Team";

const tabs = [
  { id: "customers", title: "Customers", perm: "customer.read" },
  { id: "team", title: "Team members", perm: "team.read" },
  { id: "cloud", title: "Cloud accounts", perm: "cluster.read" },
  { id: "dns", title: "DNS providers", perm: "cluster.read" },
] as const;
/** My account is a separate page every member reaches, whatever the scope. */
const MY_ACCOUNT = "/me";

export function AccountsPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const cm = /^\/accounts\/customers\/([^/]+)$/.exec(loc.path);
  if (cm) return <CustomerDetail id={decodeURIComponent(cm[1]!)} session={session} headingRef={headingRef} />;
  const mm = /^\/accounts\/team\/([^/]+)$/.exec(loc.path);
  if (mm && can(session, "team.read")) return <MemberDetail id={decodeURIComponent(mm[1]!)} session={session} headingRef={headingRef} />;
  const visible = tabs.filter((t) => can(session, t.perm));
  const asked = tabs.find((t) => t.id === loc.hash);
  const tab = visible.find((t) => t.id === loc.hash) ?? visible[0];
  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      <nav className="tabs acct-tabs" aria-label="Accounts views">
        {visible.map((t) => {
          const href = `${ACCOUNTS}#${t.id}`;
          return (
            <a key={t.id} href={href} aria-current={tab?.id === t.id ? "page" : undefined} onClick={linkHandler(href)}>
              {t.title}
            </a>
          );
        })}
        <a className="acct-tab-me" href={MY_ACCOUNT} onClick={linkHandler(MY_ACCOUNT)}>
          My account <span aria-hidden="true">↗</span>
        </a>
      </nav>
      {(asked && asked !== tab) || (mm && !can(session, "team.read")) ? (
        <p className="notice" role="status">
          Your access does not include {asked?.title ?? "team members"}; showing {tab?.title ?? "nothing"} instead.
        </p>
      ) : null}
      {tab?.id === "customers" ? <CustomersView session={session} /> : null}
      {tab?.id === "team" ? <TeamView session={session} /> : null}
      {tab?.id === "dns" ? <DnsAccounts session={session} /> : null}
      {tab?.id === "cloud" ? <CloudAccounts session={session} /> : null}
    </>
  );
}
