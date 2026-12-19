import { describe, expect, it } from "vitest";
import { lastActiveOf, usageTone } from "./model";

describe("team last active", () => {
  it("reads the optional field and ignores anything unusable", () => {
    expect(lastActiveOf({ last_active: "2026-12-19T17:00:00Z" })).toBe("2026-12-19T17:00:00Z");
    expect(lastActiveOf({})).toBeUndefined();
    expect(lastActiveOf({ last_active: "" })).toBeUndefined();
    expect(lastActiveOf({ last_active: 5 })).toBeUndefined();
  });
});

describe("usage meter tone", () => {
  it("warns in the last fifth and turns bad over the limit", () => {
    expect(usageTone(10, 100)).toBe("accent");
    expect(usageTone(80, 100)).toBe("warn");
    expect(usageTone(100, 100)).toBe("warn");
    expect(usageTone(101, 100)).toBe("bad");
    expect(usageTone(5, 0)).toBe("accent");
  });
});
