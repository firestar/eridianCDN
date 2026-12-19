import { describe, expect, it } from "vitest";
import type { LinkPolicy } from "./api";
import { capFor } from "./api";
import { emptyLinkForm, formOf, isDefault, pairKey, specOf, summary } from "./linkModel";

const A = "node_a";
const B = "node_b";

describe("link policy form", () => {
  it("builds a spec from MiB/s and defaults", () => {
    const { spec, errors } = specOf({ ...emptyLinkForm(A, B), forward: "10", reverse: "", slowMs: "250", attempts: "" });
    expect(errors).toEqual({});
    expect(spec).toEqual({
      from_node_id: A,
      to_node_id: B,
      enabled: true,
      forward_bytes_per_second: 10 * 1024 * 1024,
      reverse_bytes_per_second: 0,
      slow_ms: 250,
      max_attempts: 0,
    });
  });

  it("reports every invalid field", () => {
    const { spec, errors } = specOf({ ...emptyLinkForm(A, A), forward: "-1", reverse: "abc", slowMs: "0", attempts: "21", note: "x".repeat(257) });
    expect(spec).toBeUndefined();
    expect(Object.keys(errors).sort()).toEqual(["attempts", "forward", "note", "reverse", "slowMs", "to"]);
    expect(specOf(emptyLinkForm()).errors.from).toBeTruthy();
    expect(specOf({ ...emptyLinkForm(A, B), slowMs: "1.5" }).errors.slowMs).toBeTruthy();
  });

  it("round-trips a stored policy", () => {
    const p: LinkPolicy = {
      schema: "meridian.link_policy/v1",
      id: "lnk_1",
      revision: 2,
      created_at: "",
      updated_at: "",
      from_node_id: A,
      to_node_id: B,
      enabled: false,
      forward_bytes_per_second: 5 * 1024 * 1024,
      reverse_bytes_per_second: 0,
      slow_ms: 0,
      max_attempts: 7,
      note: "maint",
    };
    const f = formOf(p);
    expect(f).toMatchObject({ enabled: false, forward: "5", reverse: "", slowMs: "", attempts: "7", note: "maint" });
    expect(specOf(f).spec).toMatchObject({ enabled: false, forward_bytes_per_second: p.forward_bytes_per_second, max_attempts: 7, note: "maint" });
    // Seen from B, the forward direction is A's reverse.
    expect(capFor(p, B, A)).toBe(0);
    expect(capFor(p, A, B)).toBe(5 * 1024 * 1024);
    expect(summary(p, B)).toBe("Disabled · → No cap · ← 5 MiB/s · 7 attempts");
    expect(isDefault(p)).toBe(false);
  });

  it("keys pairs in either order", () => {
    expect(pairKey(A, B)).toBe(pairKey(B, A));
  });
});
