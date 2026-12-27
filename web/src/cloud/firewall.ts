// Inbound firewall of a provisioning request (card CS7, contract v34;
// api/v1/cloud_firewall.go): what the review dialog, the estimate panel
// and the job detail say about the ports the servers open, and to whom.
import type { CloudFirewallEntry, CloudFirewallPlan } from "./api";

const kindText: Record<CloudFirewallEntry["kind"], string> = {
  security_group: "security group",
  nsg: "network security group",
  firewall_rule: "firewall rule",
  cloud_firewall: "cloud firewall",
  host_firewall: "server's own firewall",
};

const actionText: Record<CloudFirewallEntry["action"], string> = {
  create: "Create",
  reuse: "Reuse",
  unknown: "Create if missing",
};

/** "TCP 7401" / "TCP 7401, 7403". */
export function portsText(e: Pick<CloudFirewallEntry, "protocol" | "ports">): string {
  return `${(e.protocol || "tcp").toUpperCase()} ${e.ports.join(", ")}`;
}

/** Sources in words: "anywhere (0.0.0.0/0, ::/0)", "anywhere (*)", "10.0.0.0/8". */
export function sourcesText(e: Pick<CloudFirewallEntry, "sources" | "public">): string {
  if (!e.sources.length) return "no source";
  const list = e.sources.join(", ");
  return e.public ? `anywhere (${list})` : list;
}

export interface FirewallRow {
  key: string;
  action: string;
  /** "security group eridian-nodes-agent", "network security group mrd-<token>-nsg, rule eridian-peer". */
  object: string;
  ports: string;
  sources: string;
  public: boolean;
  scope?: string;
  note?: string;
  unknown: boolean;
}

/** One row per rule, in the plan's order. */
export function firewallRows(plan: CloudFirewallPlan | undefined): FirewallRow[] {
  return (plan?.entries ?? []).map((e, i) => ({
    key: `${e.name}-${e.rule ?? ""}-${i}`,
    action: actionText[e.action] ?? e.action,
    object: `${kindText[e.kind] ?? e.kind} ${e.name}${e.rule ? `, rule ${e.rule}` : ""}`,
    ports: portsText(e),
    sources: sourcesText(e),
    public: !!e.public,
    ...(e.scope ? { scope: e.scope } : {}),
    ...(e.note ? { note: e.note } : {}),
    unknown: e.action === "unknown",
  }));
}

/** Ports opened to the internet, ascending and without repeats. */
export function publicPorts(plan: CloudFirewallPlan | undefined): number[] {
  const set = new Set<number>();
  for (const e of plan?.entries ?? []) if (e.public) e.ports.forEach((p) => set.add(p));
  return [...set].sort((a, b) => a - b);
}

/**
 * One line for compact places (job detail summary, review row headline):
 * "TCP 7401, 7403 open to the internet · 2 security groups (1 reused)".
 */
export function firewallSummary(plan: CloudFirewallPlan | undefined): string {
  if (!plan) return "Not reported for this provider";
  if (!plan.entries.length) return plan.note ? "No rules created" : "No inbound rules";
  const open = publicPorts(plan);
  const parts: string[] = [];
  if (open.length) parts.push(`TCP ${open.join(", ")} open to the internet`);
  const restricted = plan.entries.filter((e) => !e.public).flatMap((e) => e.ports);
  if (restricted.length) parts.push(`TCP ${[...new Set(restricted)].sort((a, b) => a - b).join(", ")} from listed sources only`);
  const kinds = new Set(plan.entries.map((e) => e.kind));
  const kind = kinds.size === 1 ? plan.entries[0]!.kind : undefined;
  const n = plan.entries.length;
  const noun =
    kind === "nsg"
      ? `NSG rule${n === 1 ? "" : "s"}`
      : kind === "host_firewall"
        ? `rule${n === 1 ? "" : "s"} on the server`
        : kind
          ? `${kindText[kind]}${n === 1 ? "" : "s"}`
          : `rule${n === 1 ? "" : "s"}`;
  const reused = plan.entries.filter((e) => e.action === "reuse").length;
  const unknown = plan.entries.filter((e) => e.action === "unknown").length;
  const extra = [reused ? `${reused} reused` : "", unknown ? `${unknown} not checked` : ""].filter(Boolean).join(", ");
  parts.push(`${n} ${noun}${extra ? ` (${extra})` : ""}`);
  // Card B11: the provider filters nothing; say so first, in words.
  if (plan.host_only) parts.unshift("On each server's own firewall only (weaker than a provider firewall)");
  return parts.join(" · ");
}

/** What happens to the rules when the servers are deleted. */
export function lifetimeText(plan: CloudFirewallPlan | undefined): string {
  if (plan?.host_only) return "The rules live on each server and go with it; the provider's default group is left unchanged.";
  switch (plan?.lifetime) {
    case "kept":
      return "Shared rules: kept when the servers are deleted.";
    case "deleted_with_server":
      return "Per-server rules: deleted with each server; other inbound traffic from the internet stays denied.";
    default:
      return "";
  }
}
