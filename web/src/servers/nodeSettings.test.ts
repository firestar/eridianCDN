import { describe, expect, it } from "vitest";
import type { SettingKey } from "../settings/api";
import { importCandidates } from "../delivery/OriginCredentials";
import { draftValues, fmtBytes, fromText, recordBody, toValueDraft, valueErrors, valueKeys } from "./nodeSettings";

const k = (key: string, type: SettingKey["type"], extra: Partial<SettingKey> = {}): SettingKey => ({
  key,
  section: "edge",
  scope: "node",
  title: key,
  type,
  default: null,
  applies_to: "nodes",
  ...extra,
});

const keys = [
  k("edge.cache_max_bytes", "int", { min: 16777216, max: 2 ** 50 }),
  k("edge.allow_origin_networks", "cidr_list"),
  k("log.level", "enum", { options: ["debug", "info", "warn", "error"] }),
  k("agent.advertise", "string"),
];

describe("node settings model", () => {
  it("keeps only node value keys", () => {
    expect(valueKeys([...keys, k("agent.scan_interval_minutes", "int"), k("origins.allow_networks", "cidr_list", { scope: "cluster" })]).map((x) => x.key)).toEqual(
      keys.map((x) => x.key),
    );
  });
  it("round-trips values through the form", () => {
    const values = { "edge.cache_max_bytes": 33554432, "edge.allow_origin_networks": ["10.0.0.0/8", "192.168.0.0/16"], "log.level": "warn" };
    const d = toValueDraft(keys, values);
    expect(d["edge.allow_origin_networks"]).toBe("10.0.0.0/8\n192.168.0.0/16");
    expect(draftValues(keys, d)).toEqual(values);
    expect(fromText(keys[0]!, "  ")).toBeUndefined();
  });
  it("checks bounds, enums and host:port", () => {
    const e = valueErrors(keys, { "edge.cache_max_bytes": "1024", "log.level": "loud", "agent.advertise": "nohost", "edge.allow_origin_networks": "" });
    expect(Object.keys(e).sort()).toEqual(["agent.advertise", "edge.cache_max_bytes", "log.level"]);
  });
  it("keeps the typed knobs when writing values", () => {
    const body = recordBody({ schema: "x", revision: 3, scan_interval_minutes: 30, defaults_group_id: "grp_a" }, { "log.level": "debug" });
    expect(body).toEqual({ schema: "eridian.agent_settings/v1", scan_interval_minutes: 30, defaults_group_id: "grp_a", values: { "log.level": "debug" } });
  });
  it("formats bytes", () => {
    expect(fmtBytes(10737418240)).toBe("10 GiB");
    expect(fmtBytes(1000)).toBe("1,000 B");
  });
  it("offers file credentials not stored yet for import", () => {
    expect(
      importCandidates({
        schema: "",
        stored: [{ id: "scred_1", name: "media", revision: 1, created_at: "", services: [], edges: [] }],
        files: [{ node_id: "node_a", names: ["media", "logs"] }],
        imports: [],
      }),
    ).toEqual([{ node_id: "node_a", name: "logs" }]);
  });
});
