import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { can, customerScoped, sectionAllowed } from "./access";
import { api } from "./api/client";
import type { Session, SetupWizard } from "./api/types";
import { ErrorState, Icon, Loading } from "./components/States";
import { SearchDialog } from "./components/SearchDialog";
import { useConnection, useMedia, type Connection } from "./hooks";
import { navGroups, sectionForPath, sections, type Section } from "./nav";
import { NoAccess, NotFound, Overview, SectionPage } from "./pages";
import { linkHandler, navigate, useLocation } from "./router";
import { AcceptInvite, AuthScreen, INVITE_PATH, OwnerSetup, SetupPage, SignIn, useAuth } from "./setup";
import { ServersPage } from "./servers/ServersPage";
import { usePoll } from "./servers/common";
import { ToastProvider } from "./ui";
import { utcClock } from "./ui/chartMath";
import { AccountsPage } from "./accounts/AccountsPage";
import { MyAccount } from "./accounts/MyAccount";
import { SharesPage } from "./shares/SharesPage";
import { DeliveryPage } from "./delivery/DeliveryPage";
import { ZonesPage } from "./delivery/ZonesPage";
import { DnsPage } from "./dns/DnsPage";
import { NetworkPage } from "./network/NetworkPage";
import { ProtocolsPage } from "./network/ProtocolsPage";
import { SettingsPage } from "./settings/SettingsPage";
import { SettingsNav } from "./settings/SettingsNav";
import { ProvisioningPage } from "./cloud/ProvisioningPage";
import { OperationsPage } from "./ops/OperationsPage";
import { AutomationPage } from "./ops/AutomationPage";
import { AlertsPage } from "./ops/AlertsPage";
import { InboxButton } from "./ops/InboxButton";
import { Consent } from "./oauth/Consent";
import { OAUTH_AUTHORIZE_PATH } from "./oauth/api";

/** Design breakpoint: at or below it the rail is a drawer. */
const MOBILE = "(max-width: 900px)";
const SETUP_PATH = "/setup";

function Brand() {
  return (
    <span className="brand">
      <svg width="28" height="28" viewBox="0 0 32 32" aria-hidden="true" focusable="false">
        <circle cx="16" cy="16" r="9.5" fill="none" stroke="#e0661a" strokeWidth="2.2" />
        <path d="M6.5 16h19" stroke="#e0661a" strokeWidth="2.2" strokeLinecap="round" />
        <circle cx="16" cy="6.5" r="2.6" fill="#ffb27a" />
        <circle cx="7.8" cy="21" r="2.2" fill="#6fb3e8" />
        <circle cx="24.2" cy="21" r="2.2" fill="#6fd39a" />
      </svg>
      Eridian
    </span>
  );
}

function NavLink({ s, current, onNavigate }: { s: Section; current: boolean | "true"; onNavigate: () => void }) {
  return (
    <a href={s.path} aria-current={current === "true" ? "true" : current ? "page" : undefined} onClick={linkHandler(s.path, onNavigate)}>
      <Icon d={s.icon} />
      <span>{s.title}</span>
    </a>
  );
}

function connText(c: Connection): string {
  switch (c.kind) {
    case "connecting":
      return "Connecting";
    case "ok":
      return "Live";
    case "degraded":
      return c.health.status === "stopping" ? "Controller stopping" : "Controller starting";
    case "unreachable":
      return "Controller unreachable";
    case "offline":
      return "Offline";
  }
}

function ConnectionBanner({ conn, retry }: { conn: Connection; retry: () => void }) {
  if (conn.kind !== "unreachable" && conn.kind !== "offline" && conn.kind !== "degraded") return null;
  const msg =
    conn.kind === "offline"
      ? "Your browser is offline. The console keeps working from its embedded assets and reconnects automatically."
      : conn.kind === "degraded"
        ? `The controller reports “${conn.health.status}”. Changes may be rejected until it is ready.`
        : `The controller did not answer (${conn.error.code}). Retrying automatically.`;
  return (
    <div className={`banner banner-${conn.kind}`} role="alert">
      <span>{msg}</span>
      {conn.kind !== "offline" ? (
        <button type="button" onClick={retry}>
          Retry now
        </button>
      ) : null}
    </div>
  );
}

function isTypingTarget(t: EventTarget | null): boolean {
  if (!(t instanceof HTMLElement)) return false;
  return t.isContentEditable || ["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName);
}

/** Owner creation and sign-in come before the console shell. */
export function App() {
  return (
    <ToastProvider>
      <AppRoutes />
    </ToastProvider>
  );
}

function AppRoutes() {
  const [auth, signedIn, recheck] = useAuth();
  const loc = useLocation();
  if (auth.kind === "loading") {
    return (
      <AuthScreen title="Eridian">
        <Loading label="Connecting to the controller" />
      </AuthScreen>
    );
  }
  if (auth.kind === "error") {
    return (
      <AuthScreen title="Eridian">
        <ErrorState error={auth.error} onRetry={recheck} />
      </AuthScreen>
    );
  }
  if (auth.kind === "needs-owner") return <OwnerSetup onSignedIn={signedIn} onAlreadyDone={recheck} />;
  // Invitation links open the accept page whether or not someone is signed in.
  if (loc.path === INVITE_PATH) return <AcceptInvite onSignedIn={signedIn} />;
  if (auth.kind === "signed-out") return <SignIn onSignedIn={signedIn} />;
  // OAuth consent for remote MCP clients (card MCP5): after sign-in, no shell.
  if (loc.path === OAUTH_AUTHORIZE_PATH) return <Consent session={auth.session} search={loc.search} />;
  // The first-install wizard is a full-screen card outside the shell.
  if (loc.path === SETUP_PATH) return <SetupPage session={auth.session} onSignedOut={recheck} />;
  return <Shell session={auth.session} onSignedOut={recheck} />;
}

const roleLabel: Record<string, string> = { owner: "Cluster owner", operator: "Operator", viewer: "Viewer" };

/** HH:MM:SS UTC, ticking once a second (design header clock). */
function UtcClock() {
  const [now, setNow] = useState(() => new Date());
  useEffect(() => {
    const t = setInterval(() => setNow(new Date()), 1000);
    return () => clearInterval(t);
  }, []);
  const text = utcClock(now);
  return (
    <time className="utc-clock" dateTime={now.toISOString().slice(0, 19) + "Z"} aria-label={`${text.slice(0, 5)} UTC`}>
      {text.slice(0, 5)}
      <span className="utc-sec">{text.slice(5)}</span> UTC
    </time>
  );
}

/**
 * Servers and sites for the header scope line; refreshed once a minute.
 * Servers is the total the Servers page lists (every server but
 * decommissioned ones), so the two figures agree.
 */
function useFleetScope(enabled: boolean): { servers: number; sites: number } | null {
  const [scope, setScope] = useState<{ servers: number; sites: number } | null>(null);
  const load = useCallback(() => {
    if (!enabled) return;
    Promise.all([api.fleet({}, undefined, 1), api.sites()]).then(
      ([fleet, sites]) => setScope({ servers: fleet.total, sites: sites.length }),
      () => undefined, // keep the last known figures; the connection banner reports outages
    );
  }, [enabled]);
  useEffect(load, [load]);
  usePoll(load, 60_000, enabled);
  return scope;
}

const plural = (n: number, word: string) => `${n.toLocaleString()} ${word}${n === 1 ? "" : "s"}`;
function Shell({ session, onSignedOut }: { session: Session; onSignedOut: () => void }) {
  const loc = useLocation();
  const mobile = useMedia(MOBILE);
  const [drawer, setDrawer] = useState(false);
  const [searchOpen, setSearchOpen] = useState(false);
  const [conn, retry] = useConnection();
  const [announce, setAnnounce] = useState("");
  // null: unknown; false: setup still open (banner); true: finished.
  const [setupDone, setSetupDone] = useState<boolean | null>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const menuButton = useRef<HTMLButtonElement>(null);
  const rail = useRef<HTMLElement>(null);
  const firstRender = useRef(true);
  const entryPath = useRef(window.location.pathname);
  const readsCluster = can(session, "cluster.read");
  const allowed = useCallback((s: Section) => sectionAllowed(session, s.id), [session]);
  const [clusterName, setClusterName] = useState("");
  const scope = useFleetScope(readsCluster);
  const onWizard = useCallback((w: SetupWizard) => {
    setSetupDone(w.completed);
    setClusterName(w.cluster?.name ?? "");
  }, []);

  useEffect(() => {
    // Setup status is infrastructure state; customer-scoped members skip it.
    if (!readsCluster) return;
    const ctl = new AbortController();
    api.wizard(ctl.signal).then(
      (w) => {
        if (ctl.signal.aborted) return;
        onWizard(w);
        // An owner lands in the wizard until setup is finished.
        const landing = entryPath.current === "/" || entryPath.current === "";
        if (!w.completed && session.user.role === "owner" && landing && window.location.pathname === "/overview") {
          navigate(SETUP_PATH, { replace: true });
        }
      },
      () => !ctl.signal.aborted && setSetupDone(null),
    );
    return () => ctl.abort();
  }, [session.user.role, readsCluster, onWizard]);

  useEffect(() => {
    if (loc.path === "/" || loc.path === "") navigate("/overview", { replace: true });
  }, [loc.path]);

  const isSetup = loc.path === SETUP_PATH;
  const section = isSetup ? undefined : sectionForPath(loc.path);
  const title = isSetup ? "Setup" : (section?.title ?? "Page not found");

  // Route change: title, announcement and focus on the new page heading (or
  // the requested area). The first render leaves focus where the browser put it.
  useLayoutEffect(() => {
    document.title = `${title} · Eridian`;
    if (loc.path === "/" || loc.path === "") return; // about to redirect; still initial load
    if (firstRender.current) {
      firstRender.current = false;
      if (!loc.hash) return;
    }
    const target = (loc.hash && document.getElementById(`area-${loc.hash}`)) || heading.current;
    target?.focus({ preventScroll: true });
    // An area that starts within the first screen of the page (a tab's first
    // card, the Domains heading) is shown from the page title down, so the
    // title and the tabs stay in view; deeper areas scroll to themselves.
    const page = heading.current;
    const near = !!target && !!page && target.getBoundingClientRect().top - page.getBoundingClientRect().top < window.innerHeight / 2;
    (near ? page : target)?.scrollIntoView({ block: "start" });
    setAnnounce(`${title}${loc.hash && target !== heading.current ? `, ${target?.textContent ?? ""}` : ""}`);
  }, [loc.path, loc.hash, title]);

  const closeDrawer = useCallback((refocus: boolean) => {
    setDrawer(false);
    if (refocus) requestAnimationFrame(() => menuButton.current?.focus());
  }, []);

  useEffect(() => {
    if (!mobile) setDrawer(false);
  }, [mobile]);

  useEffect(() => {
    if (drawer) rail.current?.querySelector<HTMLElement>("a[aria-current=page], a")?.focus();
  }, [drawer]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.key === "k" || e.key === "K") && (e.ctrlKey || e.metaKey)) {
        e.preventDefault();
        setSearchOpen(true);
      } else if (e.key === "/" && !isTypingTarget(e.target) && !e.ctrlKey && !e.metaKey && !e.altKey) {
        e.preventDefault();
        setSearchOpen(true);
      } else if (e.key === "Escape" && drawer) {
        closeDrawer(true);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [drawer, closeDrawer]);

  const signOut = async () => {
    try {
      await api.logout();
    } finally {
      onSignedOut();
    }
  };

  const drawerModal = mobile && drawer;
  const mainNav = sections.filter((s) => !s.footer && allowed(s));
  const onNavigate = () => {
    if (mobile) closeDrawer(false);
  };

  let page;
  if (isSetup)
    page = (
      <SetupPage session={session} headingRef={heading} onWizard={onWizard} onSignedOut={onSignedOut} />
    );
  else if (!section) page = <NotFound path={loc.path} headingRef={heading} />;
  else if (!allowed(section)) page = <NoAccess section={section} headingRef={heading} />;
  else if (section.id === "overview") page = <Overview section={section} session={session} conn={conn} recheck={retry} headingRef={heading} />;
  else if (section.id === "servers") page = <ServersPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "delivery") page = <DeliveryPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "dns") page = <DnsPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "zones") page = <ZonesPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "network") page = <NetworkPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "protocols") page = <ProtocolsPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "shares") page = <SharesPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "provisioning") page = <ProvisioningPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "accounts") page = <AccountsPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "me") page = <MyAccount section={section} session={session} headingRef={heading} onSignedOut={onSignedOut} />;
  else if (section.id === "operations") page = <OperationsPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "automation") page = <AutomationPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "alerts") page = <AlertsPage section={section} session={session} headingRef={heading} />;
  else if (section.id === "settings") page = <SettingsPage section={section} session={session} headingRef={heading} />;
  else page = <SectionPage section={section} headingRef={heading} />;

  return (
    <div className={`app${drawer ? " drawer-open" : ""}`}>
      <a
        className="skip-link"
        href="#main"
        inert={drawerModal}
        onClick={(e) => {
          e.preventDefault();
          heading.current?.focus();
        }}
      >
        Skip to content
      </a>
      <aside
        id="rail"
        ref={rail}
        className="rail"
        aria-label="Primary"
        {...(drawerModal ? { role: "dialog", "aria-modal": true } : {})}
      >
        <div className="rail-head">
          <Brand />
          {mobile ? (
            <button type="button" className="ghost icon-button" aria-label="Close navigation" onClick={() => closeDrawer(true)}>
              <Icon d="M6 6l12 12M18 6L6 18" />
            </button>
          ) : null}
        </div>
        <nav aria-label="Main">
          <ul>
            {mainNav
              .filter((s) => !s.group)
              .map((s) => (
                <li key={s.id}>
                  <NavLink s={s} current={section?.id === s.id} onNavigate={onNavigate} />
                </li>
              ))}
          </ul>
          {navGroups.map((g) => {
            const items = mainNav.filter((s) => s.group === g.id);
            if (items.length === 0) return null;
            return (
              <div key={g.id}>
                <p className="eyebrow" id={`nav-${g.id}`}>
                  {g.title}
                </p>
                <ul aria-labelledby={`nav-${g.id}`}>
                  {items.map((s) => (
                    <li key={s.id}>
                      <NavLink s={s} current={section?.id === s.id && s.id === "settings" && loc.path !== s.path ? "true" : section?.id === s.id} onNavigate={onNavigate} />
                      {s.id === "settings" && section?.id === "settings" ? <SettingsNav path={loc.path} onNavigate={onNavigate} /> : null}
                    </li>
                  ))}
                </ul>
              </div>
            );
          })}
        </nav>
        <div className="rail-foot">
          <a className="rail-user" href="/me" title="My account" aria-current={section?.id === "me" ? "page" : undefined} onClick={linkHandler("/me", onNavigate)}>
            {session.user.display_name || session.user.email}
          </a>
          <p className="rail-role">
            {roleLabel[session.user.role] ?? session.user.role}
            {customerScoped(session) ? " · customer scope" : ""}
          </p>
          <div className="rail-links">
            {sections
              .filter((s) => s.footer && allowed(s))
              .map((s) => (
                <a key={s.id} href={s.path} aria-current={section?.id === s.id ? "page" : undefined} onClick={linkHandler(s.path, onNavigate)}>
                  {s.title}
                </a>
              ))}
            <button type="button" className="link" onClick={signOut} aria-label={`Sign out ${session.user.email}`}>
              Sign out
            </button>
          </div>
        </div>
      </aside>
      {drawerModal ? <div className="backdrop" aria-hidden="true" onClick={() => closeDrawer(true)} /> : null}

      <header className="topbar" inert={drawerModal}>
        <div className="topbar-scope">
          {mobile ? (
            <button
              ref={menuButton}
              type="button"
              className="ghost icon-button"
              aria-label="Open navigation"
              aria-expanded={drawer}
              aria-controls="rail"
              onClick={() => setDrawer(true)}
            >
              <Icon d="M4 6h16M4 12h16M4 18h16" />
            </button>
          ) : null}
          <b className="cluster-name">{clusterName || "Eridian"}</b>
          {scope ? (
            <span className="cluster-scope">
              / {plural(scope.servers, "server")} · {plural(scope.sites, "site")}
            </span>
          ) : null}
        </div>
        <div className="topbar-tools">
          <button
            type="button"
            className="search-trigger"
            onClick={() => setSearchOpen(true)}
            aria-label="Search"
            aria-keyshortcuts="Control+K Meta+K /"
          >
            <Icon d="M11 18a7 7 0 1 0 0-14 7 7 0 0 0 0 14zM21 21l-5-5" size={mobile ? 18 : 15} />
            <span className="search-label">Search</span>
            <kbd>Ctrl K</kbd>
          </button>
          <span className={`conn conn-${conn.kind}`} role="status" title={conn.kind === "ok" ? `Controller ${conn.health.version}` : undefined}>
            <span className="dot" aria-hidden="true" />
            <span className="conn-text">{connText(conn)}</span>
          </span>
          <UtcClock />
          {readsCluster ? <InboxButton /> : null}
        </div>
      </header>

      <main id="main" tabIndex={-1} inert={drawerModal}>
        <ConnectionBanner conn={conn} retry={retry} />
        {setupDone === false && !isSetup ? (
          <div className="banner banner-setup" role="status">
            <span>First-install setup is not finished.</span>
            <a className="button" href={SETUP_PATH} onClick={linkHandler(SETUP_PATH)}>
              Continue setup
            </a>
          </div>
        ) : null}
        {page}
      </main>

      <div className="visually-hidden" aria-live="polite" aria-atomic="true">
        {announce}
      </div>
      <SearchDialog open={searchOpen} onClose={() => setSearchOpen(false)} allowed={allowed} />
    </div>
  );
}
