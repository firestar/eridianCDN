// Version vectors, rules and explanations (PG3). Pure: the Conflicts and
// Files views render what these return, the unit tests pin the wording.
// Vectors are in wire form (node ID -> counter); the rules mirror the
// agent's decide() in internal/transfer/versions.go.

import type {
  FileSyncState,
  FileVersion,
  NodeFileVersion,
  VersionDecision,
  VersionRule,
  VersionVector,
  WinnerBy,
} from "../api/shares";

export type Order = "equal" | "before" | "after" | "concurrent";

/** Orders a against b like api/v1 VersionVector.Compare. */
export function compareVectors(a: VersionVector = {}, b: VersionVector = {}): Order {
  let less = false;
  let more = false;
  for (const k of new Set([...Object.keys(a), ...Object.keys(b)])) {
    const x = a[k] ?? 0;
    const y = b[k] ?? 0;
    if (x > y) more = true;
    else if (x < y) less = true;
  }
  if (less && more) return "concurrent";
  if (less) return "before";
  if (more) return "after";
  return "equal";
}

function sameContent(a: FileVersion, b: FileVersion): boolean {
  if (a.deleted || b.deleted) return !!a.deleted === !!b.deleted;
  return a.kind === b.kind && (a.kind !== "file" || a.hash === b.hash);
}

/** How a copy relates to a reference copy, as shown in the versions view. */
export type CopyRelation = "same" | "ancestor" | "newer" | "concurrent";

export function relationTo(copy: FileVersion, ref: FileVersion): CopyRelation {
  const o = compareVectors(copy.version, ref.version);
  if (o === "equal") return sameContent(copy, ref) ? "same" : "concurrent";
  if (o === "before") return "ancestor";
  if (o === "after") return "newer";
  return "concurrent";
}

export const relationText: Record<CopyRelation, string> = {
  same: "Equal",
  ancestor: "Ancestor (older)",
  newer: "Descends (newer)",
  concurrent: "Concurrent",
};

export const stateText: Record<FileSyncState, string> = {
  in_sync: "In sync",
  behind: "Catching up",
  concurrent: "Concurrent edits",
};

export const ruleText: Record<VersionRule, string> = {
  follows: "One follows the other",
  conflict: "Concurrent edits → conflict copy",
  edit_beats_delete: "Edit beats delete",
  merged: "Same change merges",
  mirror: "Receive-only mirror",
  restored: "Restore or resolution",
};

export const winnerByText: Record<WinnerBy, string> = {
  content_over_delete: "content beats a deletion",
  later_mtime: "the later saved file wins",
  larger_hash: "equal save times, so the larger content hash wins",
};

export interface VectorEntry {
  node: string;
  name: string;
  counter: number;
}

/** Vector entries by server name (then node ID). */
export function vectorEntries(v: VersionVector | undefined, nameOf: (id: string) => string): VectorEntry[] {
  return Object.entries(v ?? {})
    .filter(([, n]) => n > 0)
    .map(([node, counter]) => ({ node, name: nameOf(node), counter }))
    .sort((a, b) => a.name.localeCompare(b.name) || a.node.localeCompare(b.node));
}

/** "osl-01:3 · lis-02:2", or "empty". */
export function vectorText(v: VersionVector | undefined, nameOf: (id: string) => string): string {
  const es = vectorEntries(v, nameOf);
  return es.length ? es.map((e) => `${e.name}:${e.counter}`).join(" · ") : "empty";
}

/** UTC wall clock of an ISO time, e.g. "2026-12-20 09:14:37 UTC". */
export function utcTime(iso?: string): string {
  if (!iso) return "—";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? "—" : `${d.toISOString().slice(0, 19).replace("T", " ")} UTC`;
}

export interface Explanation {
  title: string;
  body: string;
}

/**
 * Explains a decision taken on member `self` at `path`. copyPath names the
 * conflict copy when there is one.
 */
export function explainDecision(d: VersionDecision, self: string, nameOf: (id: string) => string, copyPath?: string): Explanation {
  const me = nameOf(self);
  const peer = d.peer_node_id ? nameOf(d.peer_node_id) : "a peer";
  const why = d.winner_by ? winnerByText[d.winner_by] : "";
  switch (d.rule) {
    case "follows":
      if (d.peer_deleted)
        return {
          title: "Deletion propagated.",
          body: `${peer}'s deletion descends from the version ${me} held (its vector includes ${me}'s), so the deletion applied here. The file was kept as a retained version you can restore.`,
        };
      if (!d.local)
        return { title: "New file taken.", body: `${me} did not hold the file, so it took ${peer}'s version and its vector.` };
      return {
        title: "No conflict: one version followed the other.",
        body: `${peer}'s version descends from the one ${me} held: its vector includes every change of ${me}'s. The newer version replaced it; the replaced file was kept as a retained version.`,
      };
    case "conflict": {
      const times = d.winner_by === "later_mtime" && d.peer_mtime && d.local_mtime ? ` (${utcTime(d.peer_mtime)} vs ${utcTime(d.local_mtime)})` : "";
      return {
        title: "Concurrent edits: both versions kept.",
        body:
          `Neither change had seen the other: neither vector includes the other. Every server picks the same winner — ${why}${times} — so ${peer}'s version stays at the path. ` +
          `${me} first kept its own version as ${copyPath ? copyPath : "a conflict copy"}, a normal file that replicates too, then took the winner. Choose a resolution.`,
      };
    }
    case "edit_beats_delete":
      return {
        title: "The edit beat the deletion.",
        body: `${me} had deleted the file while ${peer} edited it concurrently. A concurrent edit always wins over a deletion, so ${me} took the file back from ${peer}. No conflict was opened.`,
      };
    case "merged":
      return {
        title: "Same change twice: histories merged.",
        body: `${me} and ${peer} made the same change on their own. Their vectors were merged and no conflict was opened.`,
      };
    case "mirror":
      return {
        title: "Mirrored the senders.",
        body: `${me} is receive-only: it takes the senders' version even when it does not follow from its own, so ${peer}'s version replaced it. The replaced file was retained.`,
      };
    case "restored":
      return {
        title: "Replaced by a restore or resolution.",
        body: `An operator restore or conflict resolution on ${me} replaced this version with a new local edit, which replicated to the other servers. It was retained first.`,
      };
  }
}

/** Index of the copy to compare others with: the first newest one. */
export function referenceIndex(copies: NodeFileVersion[]): number {
  const i = copies.findIndex((c) => c.relation === "latest");
  if (i >= 0) return i;
  const j = copies.findIndex((c) => c.relation === "concurrent");
  return Math.max(0, j);
}

/** "sha256:abcdef12…" → "abcdef12". */
export function shortHash(h?: string): string {
  return h ? h.replace(/^sha256:/, "").slice(0, 8) : "";
}
