import { describe, expect, it } from "vitest";
import { AGENT_KNOBS, defaultsGroup, draftErrors, emptyDraft, fromDraft, inherited, sameDraft, toDraft, type AgentGroupRef } from "./agentSettings";

describe("agent settings model", () => {
  it("round-trips drafts and leaves empty fields out (inherit)", () => {
    const d = toDraft({ schema: "meridian.agent_settings/v1", revision: 2, transfer_cap_mib_per_second: 40, defaults_group_id: "grp_a" });
    expect(d).toEqual({ transfer_cap_mib_per_second: "40", report_interval_seconds: "", scan_interval_minutes: "", defaults_group_id: "grp_a" });
    expect(fromDraft(d)).toEqual({ schema: "meridian.agent_settings/v1", transfer_cap_mib_per_second: 40, defaults_group_id: "grp_a" });
    expect(fromDraft(emptyDraft())).toEqual({ schema: "meridian.agent_settings/v1" });
    expect(sameDraft(d, { ...d, transfer_cap_mib_per_second: " 40 " })).toBe(true);
  });

  it("checks bounds like api/v1", () => {
    const d = { ...emptyDraft(), transfer_cap_mib_per_second: "0", report_interval_seconds: "61", scan_interval_minutes: "1.5" };
    expect(Object.keys(draftErrors(d)).sort()).toEqual(["report_interval_seconds", "scan_interval_minutes", "transfer_cap_mib_per_second"]);
    expect(draftErrors({ ...emptyDraft(), report_interval_seconds: "2", scan_interval_minutes: "1440" })).toEqual({});
  });

  it("picks the defaults group like apiv1.DefaultsGroup", () => {
    const set = { schema: "meridian.agent_settings/v1", revision: 1, scan_interval_minutes: 5 };
    const groups: AgentGroupRef[] = [
      { group_id: "grp_b", name: "zeta", settings: set },
      { group_id: "grp_a", name: "alpha", settings: set },
      { group_id: "grp_c", name: "aaa" },
    ];
    expect(defaultsGroup("", groups)?.group_id).toBe("grp_a");
    expect(defaultsGroup("grp_c", groups)?.group_id).toBe("grp_c");
    expect(defaultsGroup("grp_gone", groups)?.group_id).toBe("grp_a");
    expect(defaultsGroup("", groups.slice(2))).toBeUndefined();
  });

  it("describes inherited values", () => {
    const scan = AGENT_KNOBS[2]!;
    const report = AGENT_KNOBS[1]!;
    const g: AgentGroupRef = { group_id: "grp_a", name: "core", settings: { schema: "", revision: 1, scan_interval_minutes: 30 } };
    expect(inherited(scan, g)).toBe("30 min from core");
    expect(inherited(report, g, 25)).toBe("25 s (controller heartbeat)");
  });
});
