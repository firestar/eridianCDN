// Rollout plan and live-progress wording (card PG5). Pure helpers shared by
// the strategy form (pre-start stage preview from the server's dry run,
// POST /api/v1/drafts/{id}/rollout/preview) and the live rollout card
// (stage cuts, per-server state, tolerance used, next action).

import type { RolloutNodeStatus, RolloutPlan, ServiceRollout } from "./api";

export type PlanPreset = "canary" | "two" | "all" | "custom";

/** Fixed stage percentages of each preset (custom: edited by hand). */
export const planPresets: Record<Exclude<PlanPreset, "custom">, number[]> = {
  canary: [10, 50, 100],
  two: [25, 100],
  all: [100],
};

export const planPresetText: Record<PlanPreset, string> = {
  canary: "Canary: 10%, 50%, 100%",
  two: "Two stage: 25%, 100%",
  all: "All at once: 100%",
  custom: "Custom stages",
};

/** The preset whose percentages equal percents, else custom. */
export function presetOf(percents: number[]): PlanPreset {
  for (const [k, v] of Object.entries(planPresets) as [Exclude<PlanPreset, "custom">, number[]][]) {
    if (v.length === percents.length && v.every((p, i) => p === percents[i])) return k;
  }
  return "custom";
}

const servers = (n: number) => `${n} server${n === 1 ? "" : "s"}`;
const join = (xs: string[]) => (xs.length <= 1 ? (xs[0] ?? "") : `${xs.slice(0, -1).join(", ")} and then ${xs[xs.length - 1]}`);

/** One-line summary of a dry run: who gets the new revision, stage by stage. */
export function planSummary(plan: RolloutPlan): string {
  const total = plan.nodes.length;
  const from = plan.from_revision ? `revision ${plan.from_revision}` : "nothing (new service)";
  if (!total) return `No server is selected before or after this change, so the rollout releases nothing.`;
  const cuts = plan.stages.map((s) => `${s.cumulative}`);
  const how = plan.stages.length > 1 ? `to ${join(cuts)} of ${total} servers, one stage at a time` : `to ${total === 1 ? "the one server" : `all ${total} servers`} in a single stage`;
  return `All ${servers(total)} in the plan serve ${from} until released. This plan releases revision ${plan.to_revision} ${how}.`;
}

/** What happens on failure and on rollback, before the rollout starts. */
export function failureStatement(maxFailed: number, fromRevision: number, toRevision: number): string {
  const tol = maxFailed > 0 ? `more than ${servers(maxFailed)}` : "any server";
  const verb = maxFailed > 1 ? "fail" : "fails";
  const rest = fromRevision ? `keep revision ${fromRevision}` : "do not get the service";
  const pause = `If ${tol} ${verb}, the rollout pauses. A server fails when it rejects revision ${toRevision} or does not apply it within the stage timeout. While paused no further stage is released: released servers keep revision ${toRevision} and the others ${rest} until you resume or advance.`;
  const back = fromRevision
    ? `Rolling back writes revision ${fromRevision}'s spec as a new revision and sends it to every server at once, not in stages.`
    : `Rolling back unpublishes the new service from every server at once.`;
  return `${pause} ${back}`;
}

export interface LineNode {
  id: string;
  name: string;
  stage: number;
  state?: RolloutNodeStatus;
  named?: boolean;
  error?: string;
}

/** Nodes grouped by stage, in plan order (one array per stage). */
export function stageCuts(nodes: LineNode[], stageCount: number): LineNode[][] {
  const out: LineNode[][] = Array.from({ length: Math.max(stageCount, 1) }, () => []);
  for (const n of nodes) out[Math.min(Math.max(n.stage, 0), out.length - 1)]!.push(n);
  return out;
}

/** Failed servers against the tolerated maximum. */
export function toleranceUsed(ro: Pick<ServiceRollout, "progress" | "strategy">): { failed: number; max: number; exceeded: boolean; text: string } {
  const failed = ro.progress.failed ?? 0;
  const max = ro.strategy.max_failed_nodes ?? 0;
  const exceeded = failed > max;
  const text = max === 0 ? `${failed} failed; none tolerated` : `${failed} failed of ${max} tolerated`;
  return { failed, max, exceeded, text: exceeded ? `${text} (exceeded, pauses)` : text };
}

/**
 * The stage fact of the live card. Only a completed rollout released every
 * stage; one that was rolled back or superseded says how far it got.
 */
export function stageFact(ro: Pick<ServiceRollout, "state" | "stage" | "strategy">): { label: string; value: string; reached: number } {
  const total = ro.strategy.stages?.length ?? 1;
  const reached = Math.min(Math.max(ro.stage, 0), total - 1);
  const at = `${reached + 1} of ${total}`;
  switch (ro.state) {
    case "completed":
      return { label: "Current stage", value: `${total} of ${total} (all released)`, reached: total - 1 };
    case "rolled_back":
      return { label: "Stage reached", value: `${at}, then rolled back on every server`, reached };
    case "superseded":
      return { label: "Stage reached", value: `${at}, then superseded`, reached };
  }
  return { label: "Current stage", value: at, reached };
}
/** What the rollout does or needs next, in words. now in ms (tests). */
export function nextAction(ro: ServiceRollout, now: number = Date.now()): string {
  const total = ro.strategy.stages?.length ?? 1;
  const stage = ro.stage + 1;
  const prev = ro.from_revision ? `revision ${ro.from_revision}` : "nothing (unpublish)";
  switch (ro.state) {
    case "superseded":
      return "Superseded: the service changed outside this rollout, so every server gets its current spec. Nothing to do.";
    case "rolled_back":
      return ro.rollback_revision
        ? `Rolled back: revision ${ro.from_revision}'s spec went to every server at once as revision ${ro.rollback_revision}.`
        : "Rolled back: the new service was unpublished from every server at once.";
    case "completed":
      return `Every stage is released. Roll back would still send ${prev} to every server at once as a new revision.`;
    case "paused": {
      const why = ro.message ? ` (${ro.message})` : "";
      return `Paused at stage ${stage} of ${total}${why}. Resume to keep going, or roll back to send ${prev} to every server at once as a new revision.`;
    }
  }
  const waiting = ro.nodes.filter((n) => n.stage <= ro.stage && (n.status === "applying" || (n.status === "disconnected" && ro.strategy.disconnected === "wait"))).length;
  if (!ro.stage_complete_at || waiting > 0) {
    return `Stage ${stage} of ${total}: waiting for ${servers(waiting)} to apply revision ${ro.to_revision}. More failures than tolerated pause the rollout.`;
  }
  if (stage >= total) return `Stage ${stage} of ${total} complete; finishing.`;
  const nextCount = ro.nodes.filter((n) => n.stage === ro.stage + 1).length;
  if (ro.strategy.manual) return `Stage ${stage} of ${total} complete. Advance to release stage ${stage + 1} (${servers(nextCount)}).`;
  const at = Date.parse(ro.stage_complete_at) + (ro.strategy.bake_seconds ?? 0) * 1000;
  const left = Math.max(0, Math.ceil((at - now) / 1000));
  return `Stage ${stage} of ${total} complete; baking. Stage ${stage + 1} (${servers(nextCount)}) releases by itself ${left ? `in about ${left}s` : "now"}.`;
}

/**
 * A caution for a plan whose first stage tests nothing with traffic. A
 * held, draining or maintenance edge still receives the service and
 * reports it "applied" (it accepted the settings), but serves no client,
 * so a first stage made only of such servers bakes without a request.
 * after: each server's state after the change, by node ID (the draft
 * preview). "" when the first stage has a serving edge, when the plan has
 * one stage, or when the states are unknown.
 */
export function firstStageNote(plan: Pick<RolloutPlan, "stages" | "nodes">, after: Record<string, string>): string {
  if (plan.stages.length < 2) return "";
  const first = plan.nodes.filter((n) => n.stage === 0);
  if (!first.length || first.some((n) => !after[n.node_id] || after[n.node_id] === "serving")) return "";
  const names = first.slice(0, 3).map((n) => n.name || n.node_id);
  const who = `${names.join(", ")}${first.length > names.length ? ` and ${first.length - names.length} more` : ""}`;
  return `Stage 1 releases only ${first.length === 1 ? "a server that serves" : "servers that serve"} no clients now (${who}: held, draining or otherwise out of delivery). It will show as applied because it accepts the settings, but no request tests them. Name a serving edge as the stage 1 canary to try the change on traffic first.`;
}
