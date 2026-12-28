import { describe, expect, it } from "vitest";
import type { SettingKey } from "./api";
import { cardsOf, mergeSection, navGroupsOf, sectionOff, sectionOfPath, settingsRedirect } from "./layout";

const k = (key: string, extra: Partial<SettingKey> = {}): SettingKey => ({
  key,
  section: key.split(".")[0] ?? key,
  scope: "cluster",
  title: key,
  type: "string",
  default: "",
  applies_to: "controller",
  ...extra,
});

describe("settings routes", () => {
  const known = (id: string) => ["console", "smtp", "listen", "history", "delivery"].includes(id);

  it("reads the section of a path", () => {
    expect(sectionOfPath("/settings/smtp")).toBe("smtp");
    expect(sectionOfPath("/settings/file-credentials")).toBe("file-credentials");
    expect(sectionOfPath("/settings")).toBe("");
    expect(sectionOfPath("/settingsx/smtp")).toBe("");
  });

  it("redirects the bare page and old anchors", () => {
    expect(settingsRedirect("/settings", "", known, "console")).toBe("/settings/console");
    expect(settingsRedirect("/settings", "smtp", known, "console")).toBe("/settings/smtp");
    expect(settingsRedirect("/settings/", "#listen", known, "console")).toBe("/settings/listen");
    expect(settingsRedirect("/settings", "area-history", known, "console")).toBe("/settings/history");
    expect(settingsRedirect("/settings", "nope", known, "console")).toBe("/settings/console");
    expect(settingsRedirect("/settings/smtp", "", known, "console")).toBeNull();
  });
});

describe("settings groups", () => {
  it("places known sections, keeps unknown ones under Other", () => {
    const groups = navGroupsOf([
      { id: "smtp", title: "Email (SMTP)" },
      { id: "console", title: "Console addresses" },
      { id: "acme", title: "Managed certificates (ACME)" },
      { id: "future", title: "Future thing" },
    ]);
    expect(groups.map((g) => g.id)).toEqual(["controller", "delivery", "provisioning", "audit", "other"]);
    expect(groups[0]!.sections.map((s) => s.id)).toEqual(["console", "listen", "smtp"]);
    expect(groups[1]!.sections[0]!.title).toBe("Certificates (ACME)");
    expect(groups.at(-1)!.sections.map((s) => s.id)).toEqual(["future"]);
  });

  it("has every section before the catalog loads", () => {
    const ids = navGroupsOf(null).flatMap((g) => g.sections.map((s) => s.id));
    expect(ids).toEqual(expect.arrayContaining(["console", "listen", "smtp", "mcp", "origins", "acme", "edge", "node", "listeners", "agents", "cloud", "remote", "file-credentials", "delivery", "history"]));
  });

  it("places the shares and geoip sections instead of leaving them under Other", () => {
    const groups = navGroupsOf([
      { id: "console", title: "Console addresses" },
      { id: "origins", title: "Origins" },
      { id: "geoip", title: "IP geolocation" },
      { id: "shares", title: "Shares" },
    ]);
    expect(groups.find((g) => g.id === "other")).toBeUndefined();
    expect(groups.find((g) => g.id === "controller")!.sections.map((s) => s.id)).toEqual(["console", "listen", "shares"]);
    expect(groups.find((g) => g.id === "controller")!.sections.at(-1)!.title).toBe("Share uploads");
    expect(groups.find((g) => g.id === "delivery")!.sections.map((s) => s.id)).toEqual(["origins", "geoip"]);
    expect(navGroupsOf(null).flatMap((g) => g.sections.map((s) => s.id))).toEqual(expect.arrayContaining(["shares", "geoip"]));
  });

  it("places the DNS nameservers section under Delivery and marks it off until a domain is chosen", () => {
    const groups = navGroupsOf([
      { id: "console", title: "Console addresses" },
      { id: "acme", title: "Managed certificates (ACME)" },
      { id: "dns", title: "DNS nameservers" },
    ]);
    expect(groups.find((g) => g.id === "other")).toBeUndefined();
    expect(groups.find((g) => g.id === "delivery")!.sections.map((s) => s.id)).toEqual(["acme", "dns"]);
    expect(navGroupsOf(null).flatMap((g) => g.sections.map((s) => s.id))).toContain("dns");
    expect(sectionOff("dns", () => "")).toBe(true);
    expect(sectionOff("dns", () => undefined)).toBe(true);
    expect(sectionOff("dns", () => "dnsd_1")).toBe(false);
    expect(cardsOf("dns", [k("dns.nameserver_domain", { ref: "dns_domain" })])).toHaveLength(1);
  });
});

describe("section cards", () => {
  it("splits by the card map and keeps unmapped keys", () => {
    const keys = [k("smtp.host"), k("smtp.port"), k("smtp.from"), k("smtp.new_thing"), k("mcp.enabled")];
    const cards = cardsOf("smtp", keys);
    expect(cards.map((c) => c.title)).toEqual(["Server", "Sender and login"]);
    expect(cards[0]!.keys.map((x) => x.key)).toEqual(["smtp.host", "smtp.port", "smtp.new_thing"]);
    expect(cards[1]!.keys.map((x) => x.key)).toEqual(["smtp.from"]);
  });

  it("uses one untitled card for a section without a map", () => {
    expect(cardsOf("console", [k("console.origins"), k("console.link_url")])).toEqual([{ title: "", keys: [k("console.origins"), k("console.link_url")] }]);
    expect(cardsOf("console", [])).toEqual([]);
  });
});

describe("section save", () => {
  it("carries other sections over and replaces this section's keys", () => {
    const smtp = [k("smtp.host"), k("smtp.port")];
    const current = { "smtp.host": "old", "smtp.port": 25, "mcp.enabled": false, "origins.allow_networks": ["10.0.0.0/8"] };
    expect(mergeSection(current, smtp, { "smtp.host": "mail.example" })).toEqual({
      "mcp.enabled": false,
      "origins.allow_networks": ["10.0.0.0/8"],
      "smtp.host": "mail.example",
    });
  });

  it("marks features that are off", () => {
    const eff: Record<string, unknown> = { "smtp.host": "", "acme.directory_url": "https://acme", "mcp.enabled": false };
    const get = (key: string) => eff[key] as never;
    expect(sectionOff("smtp", get)).toBe(true);
    expect(sectionOff("acme", get)).toBe(false);
    expect(sectionOff("mcp", get)).toBe(true);
    expect(sectionOff("console", get)).toBe(false);
  });
});
