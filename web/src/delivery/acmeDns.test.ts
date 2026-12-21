import { describe, expect, it } from "vitest";
import { challengeOf, challengeProblems, challengesFor, zoneFor, type DnsProvider } from "./acmeDns";
import { providerOptions } from "./Challenges";

const prov = (id: string, zones: string[]): DnsProvider => ({
  schema: "eridian.dns_provider/v1",
  id,
  name: id,
  kind: "cloudflare",
  auth_ref: "scred_x",
  zones,
  settings: {},
  created_at: "",
  used_by: 0,
  revision: 1,
});

describe("ACME DNS-01 helpers (card PD5)", () => {
  it("finds the longest zone, wildcards by their base", () => {
    expect(zoneFor(["example.com", "eu.example.com"], "cdn.eu.example.com")).toBe("eu.example.com");
    expect(zoneFor(["example.com"], "*.example.com")).toBe("example.com");
    expect(zoneFor(["example.com"], "example.org")).toBe("");
    expect(zoneFor(["example.com"], "badexample.com")).toBe("");
  });

  it("defaults to http-01, wildcards to dns-01", () => {
    expect(challengeOf(undefined, "www.example.com").type).toBe("http-01");
    expect(challengeOf(undefined, "*.example.com").type).toBe("dns-01");
    expect(challengeOf([{ domain: "a.example.com", type: "dns-01", dns_provider_id: "dnsp_1" }], "a.example.com").dns_provider_id).toBe("dnsp_1");
  });

  it("sends only dns-01 entries and suggests the single covering provider", () => {
    const ps = [prov("dnsp_com", ["example.com"]), prov("dnsp_net", ["example.net"])];
    const out = challengesFor(["www.example.com", "*.example.com", "a.example.net"], { "a.example.net": { domain: "a.example.net", type: "dns-01" } }, ps);
    expect(out).toEqual([
      { domain: "*.example.com", type: "dns-01", dns_provider_id: "dnsp_com" },
      { domain: "a.example.net", type: "dns-01", dns_provider_id: "dnsp_net" },
    ]);
    // Two providers cover the zone: the user must pick.
    const two = challengesFor(["*.example.com"], {}, [prov("a", ["example.com"]), prov("b", ["example.com"])]);
    expect(two).toEqual([{ domain: "*.example.com", type: "dns-01" }]);
    expect(challengeProblems(["*.example.com"], two)).toEqual(["*.example.com: pick a DNS provider for DNS-01."]);
  });

  it("flags wildcards over http-01", () => {
    expect(challengeProblems(["*.example.com"], [])).toEqual(["*.example.com: wildcards need DNS-01."]);
    expect(challengeProblems(["www.example.com"], [])).toEqual([]);
  });

  it("lists covering providers first and disables the others with a reason", () => {
    const opts = providerOptions([prov("zz", ["example.net"]), prov("aa", ["example.com"])], "www.example.com");
    expect(opts.map((o) => o.value)).toEqual(["aa", "zz"]);
    expect(opts[1]).toMatchObject({ disabled: true, reason: "www.example.com is not in its zones" });
    expect(opts[0]!.disabled).toBeUndefined();
  });
});
