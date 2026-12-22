// Share file upload (contract v45): pure helpers of the Files tab's upload
// queue. Paths are share-relative with "/"; the controller validates them
// (api/v1 ValidateShareFilePath), these checks only catch the obvious
// before any bytes are sent.

import { formatBytes } from "./model";

export const UPLOAD_LIMIT_KEY = "shares.upload_max_bytes";

export type UploadState = "queued" | "uploading" | "exists" | "done" | "failed" | "canceled";

export interface UploadItem {
  id: number;
  name: string;
  /** Share-relative destination. */
  path: string;
  size: number;
  state: UploadState;
  loaded: number;
  /** Overwrite an existing file (sent without If-None-Match). */
  replace: boolean;
  /** Failure text (the controller's message) or the server the file was written on. */
  note?: string;
}

/** "\\docs\\a//b/" -> "docs/a/b"; "" is the share's root folder. */
export function normalizeFolder(s: string): string {
  return s
    .replace(/\\/g, "/")
    .split("/")
    .map((x) => x.trim())
    .filter(Boolean)
    .join("/");
}

export const joinPath = (folder: string, name: string) => {
  const f = normalizeFolder(folder);
  return f ? `${f}/${name}` : name;
};

/** Why a path cannot be uploaded ("" when it looks fine). */
export function pathProblem(path: string): string {
  if (!path) return "The file has no name.";
  for (const seg of path.split("/")) {
    if (seg === "." || seg === "..") return `"${seg}" is not allowed in a path.`;
    if (seg.toLowerCase().startsWith(".eridian")) return `"${seg}" is a reserved name (.eridian*).`;
  }
  return "";
}

/** Every folder that holds one of paths, with its parents, sorted. */
export function foldersOf(paths: readonly string[]): string[] {
  const out = new Set<string>();
  for (const p of paths) {
    const segs = p.split("/");
    for (let i = 1; i < segs.length; i++) out.add(segs.slice(0, i).join("/"));
  }
  return [...out].sort((a, b) => a.localeCompare(b));
}

/** The upload limit in bytes from the cluster settings' effective values; null when unknown. */
export function uploadLimit(effective: readonly { key: string; value: unknown }[] | undefined): number | null {
  const v = effective?.find((e) => e.key === UPLOAD_LIMIT_KEY)?.value;
  return typeof v === "number" && v > 0 ? v : null;
}

/** Refusal text for a file above the limit ("" when it fits or the limit is unknown). */
export function tooLarge(size: number, limit: number | null): string {
  if (limit === null || size <= limit) return "";
  return `File is ${formatBytes(size)}; the upload limit is ${formatBytes(limit)} (setting ${UPLOAD_LIMIT_KEY}).`;
}

/** Queue entries for chosen files; oversized or badly named ones are listed as failed, never sent. */
export function queueFiles(files: readonly { name: string; size: number }[], folder: string, limit: number | null, firstId: number): UploadItem[] {
  return files.map((f, i) => {
    const path = joinPath(folder, f.name);
    const problem = pathProblem(path) || tooLarge(f.size, limit);
    return { id: firstId + i, name: f.name, path, size: f.size, loaded: 0, replace: false, state: problem ? "failed" : "queued", ...(problem ? { note: problem } : {}) };
  });
}

/** Whole percent sent, 0-100. */
export function percent(loaded: number, total: number): number {
  if (total <= 0) return loaded > 0 ? 100 : 0;
  return Math.max(0, Math.min(100, Math.floor((loaded / total) * 100)));
}

/** What the operator reads when an upload or delete fails: the controller's own text when it sent one. */
export function fileErrorText(e: { code: string; status: number; message: string }): string {
  if (e.status === 0 && e.code === "unavailable") return "Connection to the controller was lost; the file was not written. The file may be above the upload limit.";
  if (e.status === 413 && /^HTTP /.test(e.message)) return `File is above the upload limit (setting ${UPLOAD_LIMIT_KEY}).`;
  return e.message;
}

/** "2 uploaded · 1 failed · 1 waiting", for the queue header. */
export function queueSummary(items: readonly UploadItem[]): string {
  const n = (s: UploadState) => items.filter((i) => i.state === s).length;
  const parts: string[] = [];
  if (n("done")) parts.push(`${n("done")} uploaded`);
  if (n("uploading")) parts.push(`${n("uploading")} uploading`);
  if (n("queued")) parts.push(`${n("queued")} waiting`);
  if (n("exists")) parts.push(`${n("exists")} already exist`);
  if (n("failed")) parts.push(`${n("failed")} failed`);
  if (n("canceled")) parts.push(`${n("canceled")} canceled`);
  return parts.join(" · ");
}
