import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { RolloutPlan, ServiceRollout } from "./api";
import { strategyOf } from "./Rollouts";
import { failureStatement, firstStageNote, nextAction, planPresets, planSummary, presetOf, stageCuts, stageFact, toleranceUsed } from "./rolloutPlan";
import { StageLine } from "./StageLine";

const node = (i: number, stage: number) => ({ node_id: `nod_${i}`, name: `edge-${String(i).padStart(2, "0")}`, stage });

function plan(stages: number[], sizes: number[], from = 7): RolloutPlan {
  let i = 0;
  const nodes = sizes.flatMap((n, s) => Array.from({ length: n }, () => node(++i, s)));
  let cum = 0;
  return {
    schema: "eridian.rollout_plan/v1",
    draft_id: "sdr_1",
    draft_revision: 1,
    service_id: "svc_1",
    from_revision: from,
    to_revision: from + 1,
    strategy: { stages: stages.map((p) => ({ percent: p })) },
    valid: true,
    stages: stages.map((p, s) => ({ percent: p, nodes: sizes[s] ?? 0, cumulative: (cum += sizes[s] ?? 0) })),
    nodes,
  };
}

function rollout(p: Partial<ServiceRollout>): ServiceRollout {
  return {
    schema: "eridian.service_rollout/v1",
    id: "rol_1",
    service_id: "svc_1",
    from_revision: 7,
    to_revision: 8,
    strategy: { stages: [{ percent: 10 }, { percent: 50 }, { percent: 100 }], bake_seconds: 60, max_failed_nodes: 1, disconnected: "skip" },
    state: "running",
    stage: 0,
    nodes: [
      { node_id: "a", stage: 0, status: "applied", expected_revision: 8, applied_revision: 8 },
      { node_id: "b", stage: 1, status: "pending", expected_revision: 7, applied_revision: 7 },
      { node_id: "c", stage: 2, status: "pending", expected_revision: 7, applied_revision: 7 },
    ],
    progress: { pending: 2, applying: 0, applied: 1, failed: 0, disconnected: 0, skipped: 0 },
    created_by: { kind: "user", id: "usr_1" },
    created_at: "2026-12-20T10:00:00Z",
    stage_started_at: "2026-12-20T10:00:00Z",
    revision: 3,
    ...p,
  } as ServiceRollout;
}

describe("plan presets", () => {
  it("maps the playground plans to stage percentages and back", () => {
    expect(planPresets).toEqual({ canary: [10, 50, 100], two: [25, 100], all: [100] });
    expect(presetOf([10, 50, 100])).toBe("canary");
    expect(presetOf([25, 100])).toBe("two");
    expect(presetOf([100])).toBe("all");
    expect(presetOf([5, 100])).toBe("custom");
  });
  it("builds the request strategy the dry run and the start share", () => {
    const rows = planPresets.canary.map((p, i) => ({ percent: String(p), nodes: i === 0 ? ["nod_9"] : [] }));
    expect(strategyOf(rows, { manual: false, bake: "120", timeout: "", maxFailed: "2", disconnected: "skip" })).toEqual({
      stages: [{ percent: 10, node_ids: ["nod_9"] }, { percent: 50 }, { percent: 100 }],
      bake_seconds: 120,
      max_failed_nodes: 2,
      disconnected: "skip",
    });
    // Manual release sends no bake time (the form clears it).
    expect(strategyOf([{ percent: "100", nodes: [] }], { manual: true, bake: "", timeout: "", maxFailed: "0", disconnected: "wait" })).toEqual({
      stages: [{ percent: 100 }],
      manual: true,
      disconnected: "wait",
    });
  });
});

describe("pre-start wording", () => {
  it("summarizes the stage cuts from the dry run", () => {
    expect(planSummary(plan([10, 50, 100], [2, 4, 6]))).toBe(
      "All 12 servers in the plan serve revision 7 until released. This plan releases revision 8 to 2, 6 and then 12 of 12 servers, one stage at a time.",
    );
    expect(planSummary(plan([100], [1]))).toContain("to the one server in a single stage");
    expect(planSummary(plan([100], [4]))).toContain("to all 4 servers in a single stage");
    expect(planSummary(plan([100], [3], 0))).toContain("serve nothing (new service)");
    expect(planSummary(plan([100], [0]))).toContain("releases nothing");
  });
  it("states pause on exceeded tolerance and rollback to every server as a new revision", () => {
    const s = failureStatement(0, 7, 8);
    expect(s).toContain("If any server fails, the rollout pauses.");
    expect(s).toContain("released servers keep revision 8 and the others keep revision 7");
    expect(s).toContain("Rolling back writes revision 7's spec as a new revision and sends it to every server at once, not in stages.");
    expect(failureStatement(1, 7, 8)).toContain("If more than 1 server fails");
    expect(failureStatement(3, 7, 8)).toContain("If more than 3 servers fail,");
    expect(failureStatement(0, 0, 1)).toContain("unpublishes the new service from every server at once");
  });
});

describe("live view", () => {
  it("cuts servers into stages in plan order", () => {
    const cuts = stageCuts(
      [
        { id: "a", name: "a", stage: 0 },
        { id: "b", name: "b", stage: 2 },
        { id: "c", name: "c", stage: 1 },
        { id: "d", name: "d", stage: 2 },
      ],
      3,
    );
    expect(cuts.map((c) => c.map((n) => n.id))).toEqual([["a"], ["c"], ["b", "d"]]);
    expect(stageCuts([], 2)).toEqual([[], []]);
  });
  it("reports tolerance used", () => {
    expect(toleranceUsed(rollout({})).text).toBe("0 failed of 1 tolerated");
    const over = toleranceUsed(rollout({ progress: { pending: 0, applying: 0, applied: 0, failed: 2, disconnected: 0, skipped: 0 } }));
    expect(over.exceeded).toBe(true);
    expect(over.text).toBe("2 failed of 1 tolerated (exceeded, pauses)");
    expect(toleranceUsed(rollout({ strategy: { stages: [{ percent: 100 }] } })).text).toBe("0 failed; none tolerated");
  });
  it("says what happens next in each state", () => {
    const t0 = Date.parse("2026-12-20T10:01:00Z");
    const applying = rollout({
      nodes: [{ node_id: "a", stage: 0, status: "applying", expected_revision: 8, applied_revision: 7 }],
    });
    expect(nextAction(applying, t0)).toBe("Stage 1 of 3: waiting for 1 server to apply revision 8. More failures than tolerated pause the rollout.");
    const baked = rollout({ stage_complete_at: "2026-12-20T10:00:30Z" });
    expect(nextAction(baked, t0)).toBe("Stage 1 of 3 complete; baking. Stage 2 (1 server) releases by itself in about 30s.");
    expect(nextAction({ ...baked, strategy: { ...baked.strategy, manual: true } }, t0)).toBe("Stage 1 of 3 complete. Advance to release stage 2 (1 server).");
    expect(nextAction(rollout({ state: "paused", message: "1 node failed (max 0)" }), t0)).toBe(
      "Paused at stage 1 of 3 (1 node failed (max 0)). Resume to keep going, or roll back to send revision 7 to every server at once as a new revision.",
    );
    expect(nextAction(rollout({ state: "completed", stage: 2 }), t0)).toContain("Every stage is released.");
    expect(nextAction(rollout({ state: "rolled_back", rollback_revision: 9 }), t0)).toBe(
      "Rolled back: revision 7's spec went to every server at once as revision 9.",
    );
  });
  it("says how far a rollout got: only a completed one released every stage", () => {
    expect(stageFact(rollout({ state: "running", stage: 1 }))).toEqual({ label: "Current stage", value: "2 of 3", reached: 1 });
    expect(stageFact(rollout({ state: "paused", stage: 0 })).value).toBe("1 of 3");
    expect(stageFact(rollout({ state: "completed", stage: 2 }))).toEqual({ label: "Current stage", value: "3 of 3 (all released)", reached: 2 });
    // Rolled back at stage 1: stages 2 and 3 were never released.
    const back = stageFact(rollout({ state: "rolled_back", stage: 0, rollback_revision: 9 }));
    expect(back).toEqual({ label: "Stage reached", value: "1 of 3, then rolled back on every server", reached: 0 });
    expect(back.value).not.toContain("all released");
    expect(stageFact(rollout({ state: "superseded", stage: 1 })).value).toBe("2 of 3, then superseded");
    // No stages in the strategy: one stage.
    expect(stageFact({ state: "rolled_back", stage: 0, strategy: {} }).value).toBe("1 of 1, then rolled back on every server");
  });
  it("renders stage cuts with each server's state as text, not colour only", () => {
    const cuts = stageCuts(
      [
        { id: "a", name: "edge-01", stage: 0, state: "applied", named: true },
        { id: "b", name: "edge-02", stage: 0, state: "failed", error: "disk full" },
        { id: "c", name: "edge-03", stage: 1, state: "pending" },
      ],
      2,
    );
    const html = renderToStaticMarkup(createElement(StageLine, { title: "Stages", cuts, percents: [50, 100], current: 0, live: true }));
    expect(html).toContain('aria-label="Stages"');
    expect(html).toContain("Stage 1</strong>");
    expect(html).toContain("50% · 2 servers · current");
    expect(html).toContain("100% · 1 server · not released");
    expect(html).toMatch(/data-state="failed" title="disk full">.*edge-02.*failed/);
    expect(html).toContain("canary");
    // A finished rollout has every stage released and none current.
    const done = renderToStaticMarkup(createElement(StageLine, { title: "Stages", cuts, percents: [50, 100], current: 1, live: true, active: false }));
    expect(done).toContain("100% · 1 server · released");
    expect(done).not.toContain("current");
    const many = stageCuts(Array.from({ length: 60 }, (_, i) => ({ id: `n${i}`, name: `n${i}`, stage: 0 })), 1);
    expect(renderToStaticMarkup(createElement(StageLine, { title: "Plan", cuts: many, percents: [100] }))).toContain("+12 more in stage 1");
  });

  it("cautions when the first stage holds only servers that serve no clients", () => {
    const p = plan([10, 50, 100], [1, 1, 1]);
    // A held edge still gets the service and reports applied; nothing tests it.
    const held = firstStageNote(p, { nod_1: "held", nod_2: "serving", nod_3: "serving" });
    expect(held).toContain("Stage 1 releases only a server that serves no clients now (edge-01");
    expect(held).toContain("Name a serving edge as the stage 1 canary");
    expect(firstStageNote(p, { nod_1: "draining", nod_2: "serving", nod_3: "serving" })).not.toBe("");
    // A serving edge in stage 1, a single stage, or unknown states: nothing to say.
    expect(firstStageNote(p, { nod_1: "serving", nod_2: "held", nod_3: "serving" })).toBe("");
    expect(firstStageNote(plan([10, 100], [2, 1]), { nod_1: "held", nod_2: "serving", nod_3: "serving" })).toBe("");
    expect(firstStageNote(plan([100], [3]), { nod_1: "held", nod_2: "held", nod_3: "held" })).toBe("");
    expect(firstStageNote(p, {})).toBe("");
    expect(firstStageNote(plan([10, 100], [2, 1]), { nod_1: "held", nod_2: "maintenance", nod_3: "serving" })).toContain("servers that serve no clients now (edge-01, edge-02");
  });
});
