import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { CloudFirewallPlan } from "./api";
import { firewallRows, firewallSummary, lifetimeText, portsText, publicPorts, sourcesText } from "./firewall";
import { FirewallDetails, FirewallList } from "./FirewallPlan";

const aws: CloudFirewallPlan = {
  lifetime: "kept",
  entries: [
    { name: "eridian-nodes-agent", kind: "security_group", action: "reuse", protocol: "tcp", ports: [7401], sources: ["0.0.0.0/0", "::/0"], public: true, roles: ["agent"], scope: "vpc vpc-0abc", note: "existing group sg-0a1 is used as it is" },
    { name: "eridian-nodes-edge", kind: "security_group", action: "create", protocol: "tcp", ports: [7403], sources: ["0.0.0.0/0", "::/0"], public: true, roles: ["edge"], scope: "vpc vpc-0abc" },
  ],
};

const azure: CloudFirewallPlan = {
  lifetime: "deleted_with_server",
  entries: [{ name: "mrd-<token>-nsg", kind: "nsg", rule: "eridian-peer", action: "create", protocol: "tcp", ports: [7401], sources: ["*"], public: true, scope: "per server" }],
};

const gcp: CloudFirewallPlan = {
  lifetime: "kept",
  entries: [
    { name: "eridian-peer-edge-vpc", kind: "firewall_rule", action: "reuse", protocol: "tcp", ports: [7401], sources: ["10.0.0.0/8"], scope: "network edge-vpc", targets: ["eridian-agent"] },
    { name: "eridian-lookup-edge-vpc", kind: "firewall_rule", action: "unknown", protocol: "tcp", ports: [7402], sources: ["0.0.0.0/0"], public: true },
  ],
  note: "could not read existing firewall rules (forbidden)",
};

describe("firewall plan text", () => {
  it("words ports and sources", () => {
    expect(portsText({ protocol: "tcp", ports: [7401, 7403] })).toBe("TCP 7401, 7403");
    expect(sourcesText({ sources: ["0.0.0.0/0", "::/0"], public: true })).toBe("anywhere (0.0.0.0/0, ::/0)");
    expect(sourcesText({ sources: ["10.0.0.0/8"] })).toBe("10.0.0.0/8");
    expect(sourcesText({ sources: [] })).toBe("no source");
  });

  it("summarizes each provider's plan", () => {
    expect(firewallSummary(aws)).toBe("TCP 7401, 7403 open to the internet · 2 security groups (1 reused)");
    expect(firewallSummary(azure)).toBe("TCP 7401 open to the internet · 1 NSG rule");
    expect(firewallSummary(gcp)).toBe("TCP 7402 open to the internet · TCP 7401 from listed sources only · 2 firewall rules (1 reused, 1 not checked)");
    expect(firewallSummary(undefined)).toBe("Not reported for this provider");
    expect(firewallSummary({ entries: [], note: "Shared VPC network" })).toBe("No rules created");
    expect(publicPorts(gcp)).toEqual([7402]);
  });

  it("rows name the provider object and action", () => {
    const rows = firewallRows(azure);
    expect(rows[0]).toMatchObject({ action: "Create", object: "network security group mrd-<token>-nsg, rule eridian-peer", ports: "TCP 7401", sources: "anywhere (*)", public: true });
    expect(firewallRows(gcp)[1]).toMatchObject({ action: "Create if missing", unknown: true });
    expect(lifetimeText(aws)).toContain("kept");
    expect(lifetimeText(azure)).toContain("deleted with each server");
  });

  it("renders a labelled list that says open to the internet in words", () => {
    const html = renderToStaticMarkup(createElement(FirewallList, { plan: gcp, label: "Inbound firewall rules" }));
    expect(html).toContain('aria-label="Inbound firewall rules"');
    expect(html).toContain("eridian-peer-edge-vpc");
    expect(html).toContain("open to the internet");
    expect(html).toContain('role="note"');
    expect(html.match(/<li/g)?.length).toBe(2);
    // Narrowed source: not flagged open.
    const peer = html.slice(html.indexOf("eridian-peer-edge-vpc"), html.indexOf("eridian-lookup-edge-vpc"));
    expect(peer).not.toContain("open to the internet");
    const none = renderToStaticMarkup(createElement(FirewallList, { plan: undefined, label: "x" }));
    expect(none).toContain("Not reported");
    // Shared VPC: no rules, the note, no lifetime line.
    const shared = renderToStaticMarkup(createElement(FirewallList, { plan: { entries: [], lifetime: "kept", note: "Shared VPC network x" }, label: "x" }));
    expect(shared).toContain("No inbound rules are created.");
    expect(shared).toContain("Shared VPC network x");
    expect(shared).not.toContain("kept when");
  });

  it("job detail is a disclosure with the summary", () => {
    const html = renderToStaticMarkup(createElement(FirewallDetails, { plan: aws }));
    expect(html).toMatch(/^<details[^>]*><summary>Inbound firewall: TCP 7401, 7403 open to the internet/);
    expect(renderToStaticMarkup(createElement(FirewallDetails, { plan: undefined }))).toBe("");
  });
});

// Card B11: an OVHcloud project without room for security groups.
const host: CloudFirewallPlan = {
  lifetime: "deleted_with_server",
  host_only: true,
  warning: "no room for Eridian's security groups in GRA11 (security_group limit 0, used 1). OVHcloud filters nothing ... weaker than a provider firewall",
  note: "servers get the project's default security group, unchanged",
  entries: [
    { name: "eridian (nftables table inet eridian)", kind: "host_firewall", action: "create", protocol: "tcp", ports: [22, 7405], sources: ["203.0.113.7/32"], purpose: "controller", scope: "each server's own firewall" },
    { name: "eridian (nftables table inet eridian)", kind: "host_firewall", action: "create", protocol: "tcp", ports: [7401], sources: ["0.0.0.0/0", "::/0"], public: true, purpose: "role" },
  ],
};

describe("host firewall plan (B11)", () => {
  it("says first, in words, that the provider filters nothing", () => {
    expect(firewallSummary(host)).toBe(
      "On each server's own firewall only (weaker than a provider firewall) · TCP 7401 open to the internet · TCP 22, 7405 from listed sources only · 2 rules on the server",
    );
    expect(firewallRows(host)[0]!.object).toBe("server's own firewall eridian (nftables table inet eridian)");
    expect(lifetimeText(host)).toContain("default group is left unchanged");
  });

  it("renders the warning as an alert above the rules", () => {
    const html = renderToStaticMarkup(createElement(FirewallList, { plan: host, label: "Inbound firewall rules" }));
    expect(html).toContain('role="alert"');
    expect(html).toContain("Weaker firewall");
    expect(html).toContain("The provider filters nothing for these servers");
    expect(html).toContain("security_group limit 0, used 1");
    expect(html.indexOf("Weaker firewall")).toBeLessThan(html.indexOf("fw-rules"));
    const plain = renderToStaticMarkup(createElement(FirewallList, { plan: aws, label: "x" }));
    expect(plain).not.toContain("Weaker firewall");
  });
});
