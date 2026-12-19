import { describe, expect, it } from "vitest";
import type { SetupStepId, SetupStepState } from "./api/types";
import { controllerChecks, currentSegment, ownerSegments, segmentsOf } from "./setupModel";

const steps = (s: Partial<Record<SetupStepId, SetupStepState>>) =>
  (["owner", "cluster", "join", "approve", "share", "finish"] as SetupStepId[]).map((id) => ({ id, state: s[id] ?? ("pending" as SetupStepState) }));

describe("setup segments", () => {
  it("starts on the owner before any wizard exists", () => {
    expect(ownerSegments().map((s) => s.state)).toEqual(["current", "pending", "pending", "pending", "pending"]);
  });

  it("groups join and approve into the server segment", () => {
    const w = { completed: false, steps: steps({ owner: "done", cluster: "done", join: "done", approve: "current" }) };
    expect(segmentsOf(w).map((s) => `${s.id}:${s.state}`)).toEqual(["owner:done", "cluster:done", "server:current", "share:pending", "review:pending"]);
    expect(currentSegment({ completed: false, current: "approve" })).toBe(2);
  });

  it("keeps skipped segments skipped after completion", () => {
    const w = { completed: true, steps: steps({ owner: "done", cluster: "done", join: "skipped", approve: "skipped", share: "skipped", finish: "done" }) };
    expect(segmentsOf(w).map((s) => s.state)).toEqual(["done", "done", "skipped", "skipped", "done"]);
    expect(currentSegment({ completed: true, current: "finish" })).toBe(4);
  });

  it("reports only what the wizard reply knows", () => {
    const checks = controllerChecks({ node_listener: false, local_node: { available: false, reason: "agent disabled" } });
    expect(checks.map((c) => c.ok)).toEqual([true, false, false]);
    expect(checks[2]?.note).toBe("agent disabled");
  });
});
