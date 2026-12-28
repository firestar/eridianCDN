import { describe, expect, it } from "vitest";
import { draftDirty, draftOf, fmtValue, needsNameserverConfirm, parseText, problemKey, valuesOf, type SettingKey } from "./api";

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

  it("knows a save that waits for the nameserver confirmation", () => {
    expect(needsNameserverConfirm({ code: "failed_precondition", details: { reason: "nameserver_assigned" } })).toBe(true);
    expect(needsNameserverConfirm({ code: "failed_precondition", field: "confirm_nameserver" })).toBe(true);
    expect(needsNameserverConfirm({ code: "failed_precondition", details: { reason: "in_use" } })).toBe(false);
    expect(needsNameserverConfirm({ code: "invalid_argument", field: "values.dns.nameserver_domain" })).toBe(false);
    expect(needsNameserverConfirm(null)).toBe(false);
  });
});
