import { describe, expect, it } from "vitest";
import type { SharePolicy } from "../api/shares";
import { bandwidthSummary, retentionSummary, shareFolder, transferText } from "./model";
import { mergeStats, type ShareStat } from "./stats";

const policy = (over: Partial<SharePolicy> = {}): SharePolicy => ({
  schedule: { mode: "continuous" },
  bandwidth: {},
  retention: { days: 14, versions: 10 },
  ...over,
});

describe("share summaries", () => {
  it("shows a measured rate and leaves an unreported one out", () => {
    expect(transferText(undefined)).toBeUndefined();
    expect(transferText(NaN)).toBeUndefined();
    expect(transferText(0)).toBe("0 B/s");
    expect(transferText(12 * 1024 * 1024)).toBe("12 MiB/s");
  });

  it("puts bandwidth limits in words", () => {
    expect(bandwidthSummary(policy())).toBe("Unlimited bandwidth");
    expect(bandwidthSummary(policy({ bandwidth: { per_transfer_bytes_per_second: 80 << 20 } }))).toBe("80 MiB/s per transfer");
    expect(bandwidthSummary(policy({ bandwidth: { per_transfer_bytes_per_second: 80 << 20, per_node_bytes_per_second: 200 << 20 } }))).toBe(
      "80 MiB/s per transfer · 200 MiB/s per server",
    );
  });

  it("puts retention in words", () => {
    expect(retentionSummary(policy())).toBe("10 versions · 14 days retained");
    expect(retentionSummary(policy({ retention: { days: 1, versions: 1 } }))).toBe("1 version · 1 day retained");
    expect(retentionSummary(policy({ retention: { days: 0, versions: 0 } }))).toBe("No versions retained");
  });

  it("fills the share name into a folder template", () => {
    expect(shareFolder(" /srv/eridian/{share} ", "docs")).toBe("/srv/eridian/docs");
    expect(shareFolder("D:\\Eridian\\{share}\\{share}", "web")).toBe("D:\\Eridian\\web\\web");
  });
});

describe("mergeStats", () => {
  it("reports an absent stats block", () => {
    const into: Record<string, ShareStat> = {};
    expect(mergeStats(into, undefined)).toBe(false);
    expect(into).toEqual({});
  });

  it("keeps well-formed figures and drops the rest", () => {
    const into: Record<string, ShareStat> = {};
    expect(mergeStats(into, { a: { transfer_bps: 5, conflicts: 2 }, b: { conflicts: 0 }, c: { transfer_bps: "x", conflicts: -1 }, d: null })).toBe(true);
    expect(into).toEqual({ a: { transfer_bps: 5, conflicts: 2 }, b: { conflicts: 0 }, c: {} });
  });
});
