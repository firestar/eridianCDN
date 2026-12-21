// Pure mapping from the controller's first-install steps (api/v1/setup.go)
// onto the five segments the wizard shows. The controller owns the order
// and state; this only groups and words it.

import type { SetupStepId, SetupStepState, SetupWizard } from "./api/types";

export type SegmentId = "owner" | "cluster" | "server" | "share" | "review";
export type SegmentState = "done" | "current" | "pending" | "skipped";

export interface Segment {
  id: SegmentId;
  label: string;
  state: SegmentState;
}

const segmentOf: Record<SetupStepId, SegmentId> = {
  owner: "owner",
  cluster: "cluster",
  join: "server",
  approve: "server",
  share: "share",
  finish: "review",
};

const order: { id: SegmentId; label: string }[] = [
  { id: "owner", label: "Owner" },
  { id: "cluster", label: "Cluster" },
  { id: "server", label: "Server" },
  { id: "share", label: "Share" },
  { id: "review", label: "Review" },
];

export const SEGMENT_COUNT = order.length;

/** Segments before the owner exists: there is no wizard to read yet. */
export function ownerSegments(): Segment[] {
  return order.map((s, i) => ({ ...s, state: i === 0 ? "current" : "pending" }));
}

function merge(states: SetupStepState[]): SegmentState {
  if (states.length === 0) return "pending";
  if (states.includes("current")) return "current";
  if (states.every((s) => s === "skipped")) return "skipped";
  if (states.every((s) => s === "done" || s === "skipped")) return "done";
  // Part of the segment is done and the rest not started: the wizard is in it.
  if (states.some((s) => s === "done")) return "current";
  return "pending";
}

/** The five segments with the state the controller reports for their steps. */
export function segmentsOf(w: Pick<SetupWizard, "steps" | "completed">): Segment[] {
  return order.map((s) => {
    const states = w.steps.filter((st) => segmentOf[st.id] === s.id).map((st) => st.state);
    const state = merge(states);
    return { ...s, state: w.completed && state !== "skipped" ? "done" : state };
  });
}

/** 0-based index of the segment the wizard is in (the last one once completed). */
export function currentSegment(w: Pick<SetupWizard, "current" | "completed">): number {
  if (w.completed) return order.length - 1;
  return order.findIndex((s) => s.id === segmentOf[w.current]);
}

export const stepHeadings: Record<SetupStepId, string> = {
  owner: "Create the owner account",
  cluster: "Create your cluster",
  join: "Connect your first server",
  approve: "Approve the server's identity",
  share: "Choose a folder to share",
  finish: "Review your deployment",
};

export interface Check {
  label: string;
  ok: boolean;
  /** Why it matters when not ok. */
  note?: string;
}

/**
 * What the controller reports about itself. Only facts the wizard reply
 * carries: there is no preflight endpoint (store, clock) yet.
 */
export function controllerChecks(w: Pick<SetupWizard, "node_listener" | "local_node">): Check[] {
  return [
    { label: "Controller online", ok: true },
    w.node_listener
      ? { label: "Server listener configured", ok: true }
      : {
          label: "No server listener (private controller)",
          ok: false,
          note: "Servers on the controller's network connect to it once the node listener is set in Settings › Listen addresses. Servers elsewhere need none: the controller dials them.",
        },
    w.local_node.available
      ? { label: "This host can join as the first server", ok: true }
      : { label: "This host cannot join by itself", ok: false, note: w.local_node.reason ?? "No agent runs in the controller process; join another server." },
  ];
}
