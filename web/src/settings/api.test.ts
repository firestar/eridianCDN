import { describe, expect, it } from "vitest";
import {
  draftDirty,
  draftOf,
  fmtValue,
  nameserverRenames,
  needsDnsEdit,
  needsNameserverConfirm,
  orphanedWarning,
  parseText,
  problemKey,
  registrarNote,
  valuesOf,
  type SettingKey,
} from "./api";

const nets: SettingKey = {
  key: "origins.allow_networks",
  section: "origins",
  scope: "cluster",
  title: "Allowed private origin networks",
  type: "cidr_list",
  default: [],
  applies_to: "controller",
};
const n: SettingKey = { key: "x.n", section: "x", scope: "cluster", title: "N", type: "int", default: 4, applies_to: "nodes" };

describe("settings model", () => {
  it("drafts only the keys the document sets", () => {
    const d = draftOf([nets, n], { "origins.allow_networks": ["10.0.0.0/8", "fd00::/8"] });
    expect(d["origins.allow_networks"]).toEqual({ set: true, text: "10.0.0.0/8\nfd00::/8" });
    expect(d["x.n"]).toEqual({ set: false, text: "4" });
  });

  it("parses editor text per type and leaves unset keys out", () => {
    expect(parseText(nets, " 10.0.0.0/8, 192.168.0.0/16\n\n")).toEqual(["10.0.0.0/8", "192.168.0.0/16"]);
    expect(parseText(n, "12")).toBe(12);
    expect(parseText(n, "1.5")).toEqual({ error: "Enter a whole number." });
    const { values, errors } = valuesOf([nets, n], { "origins.allow_networks": { set: true, text: "10.0.0.0/8" }, "x.n": { set: false, text: "x" } });
    expect(values).toEqual({ "origins.allow_networks": ["10.0.0.0/8"] });
    expect(errors).toEqual({});
    expect(valuesOf([n], { "x.n": { set: true, text: "x" } }).errors).toEqual({ "x.n": "Enter a whole number." });
  });

  it("detects changes against the document", () => {
    const values = { "origins.allow_networks": ["10.0.0.0/8"] };
    const d = draftOf([nets, n], values);
    expect(draftDirty([nets, n], d, values)).toBe(false);
    expect(draftDirty([nets, n], { ...d, "x.n": { set: true, text: "4" } }, values)).toBe(true);
    expect(draftDirty([nets, n], { ...d, "origins.allow_networks": { set: false, text: "" } }, values)).toBe(true);
  });

  it("formats values and problem fields", () => {
    expect(fmtValue(nets, [])).toBe("none");
    expect(fmtValue(nets, undefined)).toBe("default");
    expect(fmtValue(nets, ["10.0.0.0/8"])).toBe("10.0.0.0/8");
    expect(problemKey("values.origins.allow_networks")).toBe("origins.allow_networks");
    expect(problemKey("note")).toBe("note");
  });

  it("shows a key that names a resource by the resource's name, never as a text value", () => {
    const ref: SettingKey = { key: "dns.nameserver_domain", section: "dns", scope: "cluster", title: "Nameserver domain", type: "string", default: "", applies_to: "controller", ref: "dns_domain" };
    expect(fmtValue(ref, "dnsd_1", { dnsd_1: "example.com" })).toBe("example.com");
    expect(fmtValue(ref, "")).toBe("none");
    expect(fmtValue(ref, undefined)).toBe("default");
    // The list has not loaded (or the domain is gone): the stored value is still shown, not hidden.
    expect(fmtValue(ref, "dnsd_2", {})).toBe("dnsd_2");
    expect(draftOf([ref], { "dns.nameserver_domain": "dnsd_1" })["dns.nameserver_domain"]).toEqual({ set: true, text: "dnsd_1" });
  });

  it("knows a save that waits for the nameserver confirmation (422), and nothing else", () => {
    expect(needsNameserverConfirm({ code: "failed_precondition", field: "confirm_nameserver", details: { reason: "nameserver_renamed" } })).toBe(true);
    expect(needsNameserverConfirm({ code: "failed_precondition", details: { reason: "nameserver_renamed" } })).toBe(true);
    expect(needsNameserverConfirm({ code: "failed_precondition", field: "confirm_nameserver" })).toBe(true);
    expect(needsNameserverConfirm({ code: "failed_precondition", details: { reason: "nameserver_domain" } })).toBe(false);
    expect(needsNameserverConfirm({ code: "failed_precondition", details: { reason: "in_use" } })).toBe(false);
    expect(needsNameserverConfirm({ code: "invalid_argument", field: "values.dns.nameserver_domain" })).toBe(false);
    expect(needsNameserverConfirm(null)).toBe(false);
  });

  it("reads what a refused nameserver domain change renames", () => {
    const details = {
      reason: "nameserver_renamed",
      servers: JSON.stringify([
        { node_id: "node_1", node_name: "sfo-edge-01", from: "ns1.old.example", to: "ns1.new.example" },
        { node_id: "node_2", node_name: "lax-edge-01", from: "ns2.old.example", to: "" },
      ]),
      server_count: "140",
      domains: "shop.example,blog.example",
      domains_without_nameservers: "shop.example",
    };
    const r = nameserverRenames(details);
    expect(r.servers).toEqual([
      { node_id: "node_1", node_name: "sfo-edge-01", from: "ns1.old.example", to: "ns1.new.example" },
      { node_id: "node_2", node_name: "lax-edge-01", from: "ns2.old.example", to: "" },
    ]);
    // The list holds at most 100; the count says how many change in all.
    expect(r.count).toBe(140);
    expect(r.domains).toEqual(["shop.example", "blog.example"]);
    expect(r.orphaned).toEqual(["shop.example"]);
    expect(orphanedWarning(r)).toBe("shop.example would have no nameserver with a name left: it stops being answered until it has one again.");
    expect(registrarNote(r)).toBe("Update the registrar of shop.example and blog.example: they must list the new nameserver names.");
  });

  it("survives details that are missing or not what the contract says", () => {
    expect(nameserverRenames(undefined)).toEqual({ servers: [], count: 0, domains: [], orphaned: [] });
    expect(nameserverRenames({ servers: "not json", server_count: "x", domains: "", domains_without_nameservers: "" })).toEqual({ servers: [], count: 0, domains: [], orphaned: [] });
    expect(nameserverRenames({ servers: '{"a":1}' }).servers).toEqual([]);
    expect(nameserverRenames({ servers: '[{"node_id":"node_1","from":"ns1.a","to":"ns1.b"}, 5, null]' }).servers).toEqual([{ node_id: "node_1", node_name: "", from: "ns1.a", to: "ns1.b" }]);
    expect(orphanedWarning({ orphaned: [] })).toBe("");
    expect(orphanedWarning({ orphaned: ["a.example", "b.example"] })).toMatch(/^a\.example and b\.example would have .* they stop being answered/);
    expect(registrarNote({ domains: [] })).toBe("");
    // Clearing the setting: there are no new names to list.
    const lost = { domains: ["shop.example"], servers: [{ node_id: "node_1", node_name: "sfo", from: "ns1.old.example", to: "" }] };
    expect(registrarNote(lost)).toMatch(/still lists nameserver names that stop existing/);
    expect(registrarNote(lost)).not.toMatch(/new nameserver names/);
  });

  it("knows the refusal for a user who may change settings but not DNS (403)", () => {
    expect(needsDnsEdit({ code: "permission_denied", details: { permission: "dns.edit" } })).toBe(true);
    expect(needsDnsEdit({ code: "permission_denied", details: { permission: "cluster.edit" } })).toBe(false);
    expect(needsDnsEdit({ code: "failed_precondition", details: { permission: "dns.edit" } })).toBe(false);
    expect(needsDnsEdit(null)).toBe(false);
  });
});
