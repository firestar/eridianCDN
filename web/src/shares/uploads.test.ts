import { describe, expect, it } from "vitest";
import { filePathSegments } from "../api/shares";
import { fileErrorText, foldersOf, joinPath, normalizeFolder, pathProblem, percent, queueFiles, queueSummary, tooLarge, uploadLimit, type UploadItem } from "./uploads";

describe("upload paths", () => {
  it("normalizes the folder and joins the file name", () => {
    expect(normalizeFolder("")).toBe("");
    expect(normalizeFolder("/")).toBe("");
    expect(normalizeFolder("\\docs\\a//b/ ")).toBe("docs/a/b");
    expect(joinPath("", "a.txt")).toBe("a.txt");
    expect(joinPath("/docs/", "a.txt")).toBe("docs/a.txt");
  });

  it("encodes each segment and keeps the slashes", () => {
    expect(filePathSegments("docs/a b/ü#1?.txt")).toBe("docs/a%20b/%C3%BC%231%3F.txt");
  });

  it("refuses dot segments and Eridian's own names before sending", () => {
    expect(pathProblem("docs/a.txt")).toBe("");
    expect(pathProblem("")).not.toBe("");
    expect(pathProblem("docs/../a.txt")).toContain("..");
    expect(pathProblem("docs/.Eridian-tmp/a")).toContain("reserved");
  });

  it("lists every folder of the known files", () => {
    expect(foldersOf(["index.html", "docs/guide.txt", "releases/v1/readme", "docs/index.html"])).toEqual(["docs", "releases", "releases/v1"]);
  });
});

describe("upload limit", () => {
  it("reads the limit from the effective settings", () => {
    expect(uploadLimit([{ key: "smtp.port", value: 25 }, { key: "shares.upload_max_bytes", value: 1048576 }])).toBe(1048576);
    expect(uploadLimit([{ key: "shares.upload_max_bytes", value: "x" }])).toBeNull();
    expect(uploadLimit(undefined)).toBeNull();
  });

  it("refuses files above the limit and names the setting", () => {
    expect(tooLarge(10, null)).toBe("");
    expect(tooLarge(1024, 1024)).toBe("");
    expect(tooLarge(2048, 1024)).toContain("shares.upload_max_bytes");
  });

  it("queues files into the folder and fails oversized ones without sending", () => {
    const q = queueFiles(
      [
        { name: "a.txt", size: 10 },
        { name: "big.bin", size: 5000 },
      ],
      "docs/",
      1000,
      7,
    );
    expect(q.map((i) => [i.id, i.path, i.state])).toEqual([
      [7, "docs/a.txt", "queued"],
      [8, "docs/big.bin", "failed"],
    ]);
    expect(q[0]!.replace).toBe(false);
    expect(q[1]!.note).toContain("upload limit");
  });
});

describe("upload progress and errors", () => {
  it("clamps the percentage", () => {
    expect(percent(0, 0)).toBe(0);
    expect(percent(5, 0)).toBe(100);
    expect(percent(50, 200)).toBe(25);
    expect(percent(300, 200)).toBe(100);
  });

  it("shows the controller's own error text", () => {
    const msg = "no member of the share can write: node-b: receive_only; node-c: offline";
    expect(fileErrorText({ code: "failed_precondition", status: 422, message: msg })).toBe(msg);
    expect(fileErrorText({ code: "invalid_argument", status: 413, message: "file is 9 bytes; the upload limit is 5 (setting shares.upload_max_bytes)" })).toContain("upload limit is 5");
    expect(fileErrorText({ code: "invalid_argument", status: 413, message: "HTTP 413 Request Entity Too Large" })).toContain("shares.upload_max_bytes");
    expect(fileErrorText({ code: "unavailable", status: 0, message: "controller unreachable" })).toContain("not written");
  });

  it("summarizes the queue", () => {
    const item = (state: UploadItem["state"]): UploadItem => ({ id: 1, name: "a", path: "a", size: 1, loaded: 0, replace: false, state });
    expect(queueSummary([item("done"), item("done"), item("exists"), item("failed"), item("queued")])).toBe("2 uploaded · 1 waiting · 1 already exist · 1 failed");
    expect(queueSummary([])).toBe("");
  });
});
