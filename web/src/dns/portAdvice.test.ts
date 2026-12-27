// Port 53 advice on the DNS page (card B11 gap, 1.4.1): servers filtered
// only by Eridian's own nftables (host_firewall eridian-nftables, OVHcloud
// projects without security groups) get no "cloud security group" wording
// and are pointed at nameserver.listen when systemd-resolved holds :53.

import { describe, expect, it } from "vitest";
import { HOST_FIREWALL_ERIDIAN, portAdvice, suggestedListen } from "./model";
import type { DnsNameserver } from "./types";

const base: DnsNameserver = {
  node_id: "node_1",
  node_name: "ovh-gra-1",
  supported: true,
  enabled: true,
  public_name: "ns1.example.com",
  listen: ":53",
  addresses: ["2001:db8::5", "198.51.100.20"],
  report: { listening: false, features: ["nameserver"] },
};

describe("suggestedListen", () => {
  it("prefers IPv4, brackets IPv6, falls back to an example", () => {
    expect(suggestedListen(base)).toBe("198.51.100.20:53");
    expect(suggestedListen({ addresses: ["2001:db8::5"] })).toBe("[2001:db8::5]:53");
    expect(suggestedListen({})).toBe("203.0.113.5:53");
  });
});

describe("portAdvice", () => {
  it("host firewall server, on and not listening: points at nameserver.listen with its address", () => {
    const a = portAdvice({ ...base, host_firewall: HOST_FIREWALL_ERIDIAN });
    expect(a.switchHint).toMatch(/own firewall \(nftables\)/);
    expect(a.switchHint).toMatch(/no cloud security group to change/);
    expect(a.notListening).toMatch(/systemd-resolved holds 127\.0\.0\.53:53/);
    expect(a.notListening).toContain("198.51.100.20:53");
    expect(a.listenHint).toContain("198.51.100.20:53");
    expect(a.openListen).toBe(true);
    for (const t of [a.switchHint, a.listenHint, a.notListening]) expect(t).not.toMatch(/open port 53 in|security group:/i);
  });

  it("host firewall server listening, off, or with a custom listen address", () => {
    const listening = portAdvice({ ...base, host_firewall: HOST_FIREWALL_ERIDIAN, report: { listening: true } });
    expect(listening.notListening).toBe("");
    expect(listening.openListen).toBe(false);
    expect(listening.switchHint).toMatch(/nftables/);

    const off = portAdvice({ ...base, enabled: false, host_firewall: HOST_FIREWALL_ERIDIAN });
    expect(off.notListening).toBe("");

    const noReport = portAdvice({ ...base, host_firewall: HOST_FIREWALL_ERIDIAN, report: undefined });
    expect(noReport.notListening).toBe("");

    const custom = portAdvice({ ...base, listen: "10.0.0.9:53", host_firewall: HOST_FIREWALL_ERIDIAN });
    expect(custom.notListening).toContain("10.0.0.9:53");
    expect(custom.notListening).toMatch(/firewall is not the cause/);
    expect(custom.openListen).toBe(false);
  });

  it("other servers keep the default wording", () => {
    for (const hf of [undefined, "ufw", "none", "windows"]) {
      const a = portAdvice({ ...base, host_firewall: hf });
      expect(a.switchHint).toBe("Answers on port 53 for the domains assigned to it.");
      expect(a.listenHint).toMatch(/If another DNS service holds port 53, use the public address, such as 198\.51\.100\.20:53\./);
      expect(a.notListening).toBe("");
      expect(a.openListen).toBe(false);
      expect(a.switchHint + a.listenHint).not.toMatch(/nftables/);
    }
  });
});
