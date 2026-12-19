import { describe, expect, it } from "vitest";
import { rejectText, splitList, STRATEGIES } from "./api";

describe("delivery helpers", () => {
  it("splits domain lists on commas and whitespace", () => {
    expect(splitList(" cdn.example.com, www.example.com\nimg.example.com ,, ")).toEqual(["cdn.example.com", "www.example.com", "img.example.com"]);
    expect(splitList("")).toEqual([]);
  });

  it("names every reject reason and strategy of api/v1", () => {
    for (const r of [
      "held",
      "draining",
      "maintenance",
      "index_unknown",
      "index_expired",
      "file_not_held",
      "health_unknown",
      "health_expired",
      "probe_failed",
      "not_serving",
      "loop",
      "fallback_not_needed",
    ] as const) {
      expect(rejectText[r]).toBeTruthy();
    }
    expect(STRATEGIES.map((s) => s.value)).toEqual(["least_utilization", "least_connections", "weighted_round_robin", "consistent_hash"]);
  });
});
