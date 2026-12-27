// Console sections, matching the navigation in the approved console design.
// Search indexes sections and their areas; feature views register here.

import { providerKeywords } from "./cloud/providers";

export interface Area {
  id: string;
  title: string;
  keywords?: string[];
}

export type NavGroup = "manage" | "operate";

export interface Section {
  id: string;
  title: string;
  path: string;
  summary: string;
  /** SVG path data, 24×24 viewBox, stroked. */
  icon: string;
  areas: Area[];
  keywords?: string[];
  /** Rail group heading the section sits under; none: top of the rail. */
  group?: NavGroup;
  /** Rendered in the rail footer instead of the main list. */
  footer?: boolean;
}

/** Rail groups in display order (design: MANAGE, OPERATE). */
export const navGroups: { id: NavGroup; title: string }[] = [
  { id: "manage", title: "Manage" },
  { id: "operate", title: "Operate" },
];
/** Search words for the cloud providers, from the console's provider registry. */
const CLOUD_PROVIDER_KEYWORDS = providerKeywords();

export const sections: Section[] = [
  {
    id: "overview",
    title: "Overview",
    path: "/overview",
    summary: "Fleet health, traffic and replication at a glance.",
    icon: "M3 3h7v7H3zM14 3h7v7h-7zM3 14h7v7H3zM14 14h7v7h-7z",
    areas: [
      { id: "controller", title: "Controller status", keywords: ["version", "build", "health"] },
      { id: "fleet", title: "Fleet activity", keywords: ["charts", "traffic", "requests", "bandwidth", "cache", "latency", "telemetry"] },
      { id: "sites", title: "Site summaries", keywords: ["sites", "utilization", "replication"] },
      { id: "activity", title: "Recent activity", keywords: ["audit", "events", "history"] },
    ],
    keywords: ["dashboard", "home"],
  },
  {
    id: "delivery",
    title: "Delivery",
    path: "/delivery",
    summary: "Published services, origins, domains and rollouts. Publication is separate from replication.",
    icon: "M3 4h18v13H3zM3 9h18M8 21h8M12 17v4",
    group: "manage",
    areas: [
      { id: "services", title: "Services", keywords: ["cdn", "publish"] },
      { id: "origins", title: "Origins", keywords: ["proxy", "object storage", "cache"] },
      { id: "domains", title: "Domains and certificates", keywords: ["tls", "acme", "dns", "https"] },
      { id: "rollouts", title: "Rollouts", keywords: ["revision", "rollback"] },
    ],
    keywords: ["cdn"],
  },
  {
    id: "zones",
    title: "Zones",
    path: "/zones",
    summary: "Zone routing, file placement and end-to-end URL tests.",
    icon: "M12 2a10 10 0 100 20 10 10 0 100-20M2 12h20M12 2q-9 10 0 20 9-10 0-20",
    group: "manage",
    areas: [
      { id: "zones", title: "Zone routing", keywords: ["lookup", "routing", "fallback", "zones"] },
      { id: "placement", title: "File placement", keywords: ["replicas", "copies", "placement"] },
      { id: "test", title: "Test a URL", keywords: ["trace", "redirect", "route test", "debug"] },
      { id: "resilience", title: "Zone resilience", keywords: ["outage", "failover", "site down", "fallback", "503", "failure matrix"] },
    ],
  },
  {
    id: "dns",
    title: "DNS",
    path: "/dns",
    summary: "Domains on your servers and at DNS providers: records, nameservers, registrar steps and history.",
    icon: "M4 5h16v5H4zM4 14h16v5H4zM8 7.5h.01M8 16.5h.01M12 10v4",
    group: "manage",
    // Deep links go to the DNS page; the page has its own panes and tabs.
    areas: [
      { id: "records", title: "DNS records", keywords: ["a", "aaaa", "cname", "mx", "txt", "srv", "caa", "alias", "zone file", "import", "export"] },
      { id: "nameservers", title: "Nameservers", keywords: ["ns", "port 53", "public name", "authoritative"] },
      { id: "registrar", title: "Registrar and glue", keywords: ["delegation", "glue", "host records", "ds", "dnssec"] },
      { id: "history", title: "DNS history", keywords: ["undo", "changes"] },
      { id: "move", title: "Move a domain", keywords: ["cloudflare", "route 53", "migrate", "transfer"] },
    ],
    keywords: ["domains", "dns", "records", "nameserver"],
  },
  {
    id: "provisioning",
    title: "Provisioning",
    path: "/provisioning",
    summary: "Cloud capacity requests, cost review and provisioning jobs.",
    icon: "M6 18a4 4 0 1 1 0-8 6 6 0 0 1 12-1 4.5 4.5 0 0 1 0 9M12 21V11m-4 4 4-4 4 4",
    group: "manage",
    areas: [
      { id: "requests", title: "Provisioning requests", keywords: [...CLOUD_PROVIDER_KEYWORDS, "cloud", "estimate", "cost"] },
      { id: "jobs", title: "Provisioning jobs" },
    ],
  },
  {
    id: "servers",
    title: "Servers",
    path: "/servers",
    summary: "Enrolled nodes, sites and groups, enrollment, hold, drain and maintenance.",
    icon: "M3 3h18v7H3zM3 14h18v7H3zM6 6h3M6 17h3",
    group: "manage",
    areas: [
      { id: "inventory", title: "Server inventory", keywords: ["nodes", "hosts", "fleet"] },
      { id: "enrollment", title: "Enrollment", keywords: ["invite", "agent", "join", "approve"] },
      { id: "sites", title: "Sites and groups" },
    ],
    keywords: ["nodes", "agents"],
  },
  {
    id: "shares",
    title: "Shares",
    path: "/shares",
    summary: "Replicated shares, per-node paths, placement and restore.",
    icon: "M2 5h8l2 3h10v12H2z",
    group: "manage",
    areas: [
      { id: "list", title: "Share list", keywords: ["folders", "sync", "replication"] },
      { id: "create", title: "Create share", keywords: ["new share", "add share"] },
      { id: "placement", title: "Placement and repair", keywords: ["replicas", "copies"] },
      { id: "conflicts", title: "Conflicts and restore", keywords: ["versions", "retention"] },
    ],
  },
  {
    id: "network",
    title: "Network",
    path: "/network",
    summary: "Directional link health between nodes and sites.",
    icon: "M12 2l10 17H2zM12 8v5M7 16h10",
    group: "manage",
    areas: [
      { id: "sites", title: "Site links", keywords: ["matrix", "outbound", "inbound", "asymmetric"] },
      { id: "links", title: "Links", keywords: ["latency", "bandwidth", "peers", "direction", "outage"] },
    ],
  },
  {
    id: "protocols",
    title: "Protocols",
    path: "/protocols",
    summary: "Transport settings, validated changes and rollback.",
    icon: "M3 6h18M3 12h18M3 18h18M8 3v6M16 9v6M9 15v6",
    group: "manage",
    areas: [{ id: "transport", title: "Transport settings", keywords: ["timeout", "concurrency", "poll", "rollback", "peer", "tls"] }],
  },
  {
    id: "operations",
    title: "Operations",
    path: "/operations",
    summary: "Job timelines, failures, cancellation and audit history.",
    icon: "M2 12h5l3-9 4 18 3-9h5",
    group: "operate",
    areas: [
      { id: "jobs", title: "Jobs", keywords: ["timeline", "failure", "retry", "cancel", "background"] },
      { id: "audit", title: "Audit log", keywords: ["events", "history", "who changed"] },
    ],
  },
  {
    id: "automation",
    title: "Automation",
    path: "/automation",
    summary: "Scoped triggers, dry runs, approvals and rate controls.",
    icon: "M14 2L4 14h7l-1 8 10-13h-7z",
    group: "operate",
    areas: [
      { id: "rules", title: "Automation rules", keywords: ["trigger", "dry run", "maintenance", "drain", "cooldown", "budget"] },
      { id: "approvals", title: "Approvals", keywords: ["approve", "reject", "pending"] },
      { id: "settings", title: "Alert and automation settings", keywords: ["pause", "heartbeat", "rate limit", "smtp", "email"] },
    ],
  },
  {
    id: "accounts",
    title: "Accounts",
    path: "/accounts",
    summary: "CDN customers, team members, cloud accounts and DNS providers.",
    icon: "M4 5l8-3 8 3v7q0 6-8 10-8-4-8-10zM9 12l2 2 5-5",
    group: "operate",
    areas: [
      { id: "customers", title: "Customers", keywords: ["quota", "tenants"] },
      { id: "team", title: "Team members", keywords: ["users", "roles", "invite"] },
      { id: "cloud", title: "Cloud accounts", keywords: [...CLOUD_PROVIDER_KEYWORDS, "api token"] },
      { id: "dns", title: "DNS providers", keywords: ["cloudflare", "route 53", "route53", "azure dns", "google cloud dns", "rfc2136", "tsig", "api key", "api token", "dns-01"] },
    ],
  },
  {
    id: "alerts",
    title: "Alerts",
    path: "/alerts",
    summary: "Notifications, thresholds and delivery preferences.",
    icon: "M6 17H3l2-3V9a7 7 0 0114 0v5l2 3H6M10 20a2 2 0 004 0",
    group: "operate",
    areas: [
      { id: "inbox", title: "Notification inbox", keywords: ["unread", "notifications"] },
      { id: "alerts", title: "Alerts", keywords: ["open", "acknowledge", "resolved", "heartbeat"] },
      { id: "preferences", title: "Alert preferences", keywords: ["email", "severity", "opt in"] },
    ],
  },
  {
    id: "settings",
    title: "Settings",
    path: "/settings",
    summary: "Runtime settings for the whole cluster and per server: validated, versioned, delivered and rolled back here instead of in configuration files.",
    icon: "M4 6h9M17 6h3M4 12h3M11 12h9M4 18h11M19 18h1M15 4v4M9 10v4M17 16v4",
    group: "operate",
    // Each area is a page /settings/<id>; search links /settings#<id> redirect there.
    areas: [
      { id: "console", title: "Console addresses", keywords: ["public url", "lan", "email links", "origin"] },
      { id: "listen", title: "Listen addresses", keywords: ["listener", "bind", "port", "api address", "trial", "revert"] },
      { id: "smtp", title: "Email (SMTP)", keywords: ["mail", "smtp", "test email", "from address", "notifications"] },
      { id: "mcp", title: "Remote MCP", keywords: ["ai", "agents", "oauth", "clients", "token lifetime"] },
      { id: "origins", title: "Origins", keywords: ["private", "cidr", "allow", "proxy", "allow_origin_networks", "credential owners"] },
      { id: "acme", title: "Managed certificates (ACME)", keywords: ["letsencrypt", "tls", "ca", "directory"] },
      { id: "edge", title: "Edge settings", keywords: ["cache", "edge", "per server"] },
      { id: "node", title: "Logging and shutdown", keywords: ["log level", "drain", "shutdown"] },
      { id: "listeners", title: "Server listeners", keywords: ["listener", "peer", "port"] },
      { id: "agents", title: "Agent settings", keywords: ["group defaults", "transfer cap", "scan interval", "report interval"] },
      { id: "cloud", title: "Cloud provisioning", keywords: ["egress", "release feed", "packages", "timeout"] },
      { id: "currency", title: "Currency rates", keywords: ["usd", "eur", "exchange rate", "currency", "billing currency", "hetzner", "ovhcloud"] },
      { id: "remote", title: "Remote enrollment", keywords: ["ssh", "winrm", "targets", "signing keys"] },
      { id: "file-credentials", title: "File credentials", keywords: ["secrets", "import", "deprecated"] },
      { id: "delivery", title: "Settings rollout", keywords: ["applied", "pending", "servers"] },
      { id: "history", title: "Settings history", keywords: ["rollback", "revision", "import", "file seed"] },
    ],
    keywords: ["configuration", "config", "preferences", "runtime"],
  },
  {
    id: "me",
    title: "My account",
    path: "/me",
    summary: "Profile, password, MFA, sessions, API credentials and your access history.",
    icon: "M12 12a4 4 0 1 0 0-8 4 4 0 0 0 0 8zM4 21a8 8 0 0 1 16 0",
    areas: [
      { id: "profile", title: "Profile", keywords: ["name", "email"] },
      { id: "permissions", title: "Your access", keywords: ["role", "scope", "permissions"] },
      { id: "password", title: "Password" },
      { id: "mfa", title: "Multi-factor authentication", keywords: ["totp", "2fa", "recovery codes"] },
      { id: "sessions", title: "Sessions", keywords: ["sign out", "logout"] },
      { id: "credentials", title: "API credentials", keywords: ["token", "bearer", "mcp", "rotate", "revoke"] },
      { id: "activity", title: "Access history", keywords: ["sign-ins", "audit"] },
    ],
    footer: true,
  },
];

export function sectionForPath(path: string): Section | undefined {
  return sections.find((s) => path === s.path || path.startsWith(s.path + "/"));
}
