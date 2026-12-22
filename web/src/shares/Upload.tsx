// Share file upload and delete (contract v45): the Files tab's upload
// area (button and drag and drop into a folder of the share) with a queue
// showing progress per file, and the delete confirmation. The controller
// streams each file to one writing member; replication carries it on.

import { useEffect, useId, useRef, useState, type DragEvent } from "react";
import type { ApiError } from "../api/client";
import { shares as sharesApi } from "../api/shares";
import { settingsApi } from "../settings/api";
import { Field, InlineError, toApiError } from "../setup";
import { Dialog, StatusBadge, type Tone } from "../ui";
import { formatBytes } from "./model";
import type { ShareCtx } from "./ShareDetail";
import { fileErrorText, foldersOf, normalizeFolder, percent, queueFiles, queueSummary, uploadLimit, type UploadItem, type UploadState } from "./uploads";

const stateText: Record<UploadState, string> = {
  queued: "Waiting",
  uploading: "Uploading",
  exists: "Already exists",
  done: "Uploaded",
  failed: "Failed",
  canceled: "Canceled",
};
const stateTone: Record<UploadState, Tone> = { queued: "muted", uploading: "accent", exists: "warn", done: "good", failed: "bad", canceled: "muted" };

/** Files dropped or chosen, without dropped folders (a folder has no bytes to send). */
function droppedFiles(e: DragEvent): File[] {
  const items = Array.from(e.dataTransfer.items ?? []);
  if (!items.length) return Array.from(e.dataTransfer.files);
  const out: File[] = [];
  for (const it of items) {
    if (it.kind !== "file" || it.webkitGetAsEntry?.()?.isDirectory) continue;
    const f = it.getAsFile();
    if (f) out.push(f);
  }
  return out;
}

type NameOf = (nodeId: string) => string;

export function Uploader({ ctx, paths, nameOf, onChanged }: { ctx: ShareCtx; paths: readonly string[]; nameOf: NameOf; onChanged: () => void }) {
  const { share } = ctx;
  const [folder, setFolder] = useState("");
  const [items, setItems] = useState<UploadItem[]>([]);
  const [over, setOver] = useState(false);
  const [limit, setLimit] = useState<number | null>(null);
  const blobs = useRef(new Map<number, File>());
  const nextId = useRef(1);
  const running = useRef<{ id: number; ctl: AbortController } | null>(null);
  const listId = useId();

  // The limit only refuses big files before sending; without it the controller still does.
  useEffect(() => {
    const ctl = new AbortController();
    settingsApi.cluster(ctl.signal).then(
      (s) => !ctl.signal.aborted && setLimit(uploadLimit(s.effective)),
      () => undefined,
    );
    return () => ctl.abort();
  }, []);
  useEffect(() => () => running.current?.ctl.abort(), []);

  const patch = (id: number, p: Partial<UploadItem>) => setItems((list) => list.map((i) => (i.id === id ? { ...i, ...p } : i)));
  const add = (files: File[]) => {
    if (!files.length) return;
    const queued = queueFiles(files, folder, limit, nextId.current);
    nextId.current += files.length;
    queued.forEach((q, i) => q.state === "queued" && blobs.current.set(q.id, files[i]!));
    setItems((list) => [...list, ...queued]);
  };

  const next = items.some((i) => i.state === "uploading") ? undefined : items.find((i) => i.state === "queued");
  useEffect(() => {
    if (!next || running.current) return;
    const file = blobs.current.get(next.id);
    if (!file) return;
    const ctl = new AbortController();
    const { id } = next;
    running.current = { id, ctl };
    patch(id, { state: "uploading", loaded: 0 });
    sharesApi
      .uploadFile(share.id, next.path, file, {
        replace: next.replace,
        ...(file.lastModified ? { mtime: new Date(file.lastModified) } : {}),
        onProgress: (loaded) => patch(id, { loaded }),
        signal: ctl.signal,
      })
      .then(
        (res) => {
          blobs.current.delete(id);
          patch(id, { state: "done", loaded: res.size, note: `${res.replaced ? "Replaced" : "Written"} on ${nameOf(res.member_node_id)}` });
          onChanged();
        },
        (err: unknown) => {
          const e = toApiError(err);
          if (e.code === "canceled") patch(id, { state: "canceled" });
          else if (e.code === "already_exists") patch(id, { state: "exists", loaded: 0, note: "A file is already at this path. Replace it with the one you chose?" });
          else patch(id, { state: "failed", note: fileErrorText(e) });
        },
      )
      .finally(() => {
        running.current = null;
      });
  }, [next?.id]); // eslint-disable-line react-hooks/exhaustive-deps

  const cancel = (i: UploadItem) => {
    if (running.current?.id === i.id) running.current.ctl.abort();
    else patch(i.id, { state: "canceled" });
  };
  const drop = (i: UploadItem) => {
    blobs.current.delete(i.id);
    setItems((list) => list.filter((x) => x.id !== i.id));
  };
  const busy = items.some((i) => i.state === "uploading" || i.state === "queued");
  const finished = items.filter((i) => i.state === "done" || i.state === "canceled" || i.state === "failed");
  const folders = foldersOf(paths);
  const target = normalizeFolder(folder);

  return (
    <section className="sh-upload" aria-label="Upload files">
      <div
        className={`sh-drop${over ? " over" : ""}`}
        onDragOver={(e) => {
          if (!Array.from(e.dataTransfer.types).includes("Files")) return;
          e.preventDefault();
          setOver(true);
        }}
        onDragLeave={() => setOver(false)}
        onDrop={(e) => {
          e.preventDefault();
          setOver(false);
          add(droppedFiles(e));
        }}
      >
        <Field label="Folder" hint="Folder of the share the files go into; empty: the share's root. New folders are created.">
          {(p) => <input {...p} value={folder} list={listId} spellCheck={false} placeholder="/ (share root)" onChange={(e) => setFolder(e.target.value)} />}
        </Field>
        <datalist id={listId}>
          {folders.map((f) => (
            <option key={f} value={f} />
          ))}
        </datalist>
        <div className="sh-drop-act">
          {/* The label is the button: the file input stays focusable and named for keyboards and screen readers. */}
          <label className="button primary sh-upload-btn">
            Upload files
            <input
              type="file"
              multiple
              className="visually-hidden"
              aria-label="Upload files"
              onChange={(e) => {
                add(Array.from(e.target.files ?? []));
                e.target.value = "";
              }}
            />
          </label>
          <p className="muted small">
            or drop files here to upload them into <span className="mono">/{target}</span>
            {limit ? ` · up to ${formatBytes(limit)} each` : ""}
          </p>
        </div>
      </div>
      {items.length ? (
        <div className="sh-queue">
          <div className="sh-queue-head">
            <p className="small" role="status">
              {queueSummary(items)}
            </p>
            {finished.length && !busy ? (
              <button type="button" className="small-btn" onClick={() => finished.forEach(drop)}>
                Clear list
              </button>
            ) : null}
          </div>
          <ul className="sh-queue-list" aria-label="Uploads">
            {items.map((i) => {
              const pct = i.state === "done" ? 100 : percent(i.loaded, i.size);
              return (
                <li key={i.id}>
                  <div className="sh-queue-main">
                    <span className="mono sh-queue-path">{i.path}</span>
                    <span className="muted small">
                      {i.state === "uploading" ? `${formatBytes(i.loaded)} of ${formatBytes(i.size)} · ${pct}%` : formatBytes(i.size)}
                      {i.state === "uploading" && pct === 100 ? " · waiting for the server to verify" : ""}
                    </span>
                    {i.state === "uploading" || i.state === "queued" ? (
                      <progress className="sh-progress" value={pct} max={100} aria-label={`Upload progress of ${i.path}`} />
                    ) : null}
                    {i.note ? <span className={`small ${i.state === "failed" || i.state === "exists" ? `tone-${stateTone[i.state]}` : "muted"}`}>{i.note}</span> : null}
                  </div>
                  <div className="sh-row-actions sh-wrap">
                    <StatusBadge tone={stateTone[i.state]}>{stateText[i.state]}</StatusBadge>
                    {i.state === "exists" ? (
                      <>
                        <button type="button" className="danger" aria-label={`Replace ${i.path}`} onClick={() => patch(i.id, { state: "queued", replace: true, note: "" })}>
                          Replace
                        </button>
                        <button type="button" aria-label={`Keep the existing ${i.path}`} onClick={() => drop(i)}>
                          Keep existing
                        </button>
                      </>
                    ) : null}
                    {i.state === "uploading" || i.state === "queued" ? (
                      <button type="button" aria-label={`Cancel upload of ${i.path}`} onClick={() => cancel(i)}>
                        Cancel
                      </button>
                    ) : null}
                    {i.state === "failed" && blobs.current.has(i.id) ? (
                      <button type="button" aria-label={`Retry upload of ${i.path}`} onClick={() => patch(i.id, { state: "queued", loaded: 0, note: "" })}>
                        Retry
                      </button>
                    ) : null}
                  </div>
                </li>
              );
            })}
          </ul>
        </div>
      ) : null}
    </section>
  );
}

/** Confirms deleting one file: the deletion replicates to every member. */
export function DeleteFileDialog({ ctx, path, nameOf, onClose, onDeleted }: { ctx: ShareCtx; path: string; nameOf: NameOf; onClose: () => void; onDeleted: () => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const n = ctx.members.length;
  const del = async () => {
    setBusy(true);
    setError(null);
    try {
      const res = await sharesApi.deleteFile(ctx.share.id, path);
      ctx.notify(`Deleted ${path} on ${nameOf(res.member_node_id)}`);
      onDeleted();
      onClose();
    } catch (e) {
      const err = toApiError(e);
      setError(Object.assign(err, { message: fileErrorText(err) }));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      open
      title="Delete file"
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy} data-autofocus="">
            Cancel
          </button>
          <button type="button" className="danger" onClick={() => void del()} aria-disabled={busy || undefined} aria-busy={busy || undefined}>
            {busy ? <span className="spinner" aria-hidden="true" /> : null}
            Delete on every member
          </button>
        </>
      }
    >
      <div className="sh-dialog-body">
        <p>
          Delete <strong className="mono">{path}</strong> from share {ctx.share.name}?
        </p>
        <p>
          The file is removed on one writing member and the deletion replicates to every member of the share
          {n ? ` (${n} ${n === 1 ? "server" : "servers"})` : ""}. Each server keeps the removed file only as long as the share's version retention allows.
        </p>
        <InlineError error={error} />
      </div>
    </Dialog>
  );
}
