// Every copy block in the provider guides is a valid document of its
// language (CS5): JSON parses, YAML has the shape the provider CLI reads,
// shell scripts pass `bash -n` (and the documents they write with heredocs
// are valid too). fingerprint() is the FNV-1a hash the browser walkthrough
// compares with the text it pasted from the clipboard after pressing Copy.

import { spawnSync } from "node:child_process";
import { describe, expect, it } from "vitest";
import { GUIDES } from "./index";

const providers = ["aws", "azure", "gcp"] as const;

/** FNV-1a 32-bit over the UTF-8 bytes, as hex (same as the walkthrough paste page). */
export function fingerprint(s: string): string {
  let h = 0x811c9dc5;
  for (const c of new TextEncoder().encode(s)) {
    h ^= c;
    h = Math.imul(h, 16777619) >>> 0;
  }
  return h.toString(16);
}

type Yaml = string | Yaml[] | { [k: string]: Yaml };

/**
 * Parses the YAML subset the guides use (block mappings, block sequences of
 * scalars or mappings, plain scalars) and throws on anything else, such as
 * tabs, bad indentation, flow syntax or a key without a value.
 */
export function parseYamlSubset(text: string): Yaml {
  const lines = text
    .split("\n")
    .map((raw, i) => ({ raw, n: i + 1 }))
    .filter((l) => l.raw.trim() !== "" && !l.raw.trim().startsWith("#"));
  let pos = 0;
  const indentOf = (s: string) => s.length - s.trimStart().length;
  const scalar = (s: string, n: number) => {
    if (/^[[{&*!|>%@`]/.test(s) || /\s#/.test(s)) throw new Error(`line ${n}: unsupported scalar ${s}`);
    if (/^["']/.test(s) && !(s.length > 1 && s.at(-1) === s[0])) throw new Error(`line ${n}: unterminated quote`);
    return s;
  };
  const block = (indent: number): Yaml => {
    const first = lines[pos]!;
    if (first.raw.includes("\t")) throw new Error(`line ${first.n}: tab`);
    if (first.raw.trimStart().startsWith("- ")) {
      const seq: Yaml[] = [];
      while (pos < lines.length && indentOf(lines[pos]!.raw) === indent && lines[pos]!.raw.trimStart().startsWith("- ")) {
        const l = lines[pos]!;
        const rest = l.raw.trimStart().slice(2);
        if (/^[A-Za-z_][\w.-]*:( |$)/.test(rest)) {
          // A mapping item: re-read it as a mapping indented past "- ".
          lines[pos] = { raw: " ".repeat(indent + 2) + rest, n: l.n };
          seq.push(block(indent + 2));
        } else {
          seq.push(scalar(rest, l.n));
          pos++;
        }
      }
      return seq;
    }
    const map: { [k: string]: Yaml } = {};
    while (pos < lines.length && indentOf(lines[pos]!.raw) === indent) {
      const l = lines[pos]!;
      if (l.raw.includes("\t")) throw new Error(`line ${l.n}: tab`);
      const m = /^([A-Za-z_][\w.-]*):(?: (.*))?$/.exec(l.raw.trim());
      if (!m) throw new Error(`line ${l.n}: not a mapping entry: ${l.raw}`);
      if (m[1]! in map) throw new Error(`line ${l.n}: duplicate key ${m[1]}`);
      pos++;
      if (m[2] !== undefined && m[2] !== "") {
        map[m[1]!] = scalar(m[2], l.n);
        continue;
      }
      if (pos >= lines.length) throw new Error(`line ${l.n}: ${m[1]} has no value`);
      const next = indentOf(lines[pos]!.raw);
      const isSeq = lines[pos]!.raw.trimStart().startsWith("- ");
      if (next > indent || (isSeq && next === indent)) map[m[1]!] = block(next);
      else throw new Error(`line ${l.n}: ${m[1]} has no value`);
    }
    return map;
  };
  if (lines.length === 0) throw new Error("empty document");
  if (indentOf(lines[0]!.raw) !== 0) throw new Error("document must start at column 0");
  const doc = block(0);
  if (pos !== lines.length) throw new Error(`line ${lines[pos]!.n}: bad indentation`);
  return doc;
}

/** Heredoc bodies (cat >file <<EOF ... EOF) in a script, by file name. */
function heredocs(script: string): Map<string, string> {
  const out = new Map<string, string>();
  const re = /cat >\s*(\S+) <<EOF\n([\s\S]*?)\nEOF/g;
  for (let m = re.exec(script); m; m = re.exec(script)) out.set(m[1]!, m[2]!);
  return out;
}

const bash = spawnSync("bash", ["--version"]).status === 0;

describe("copy blocks are valid documents (CS5)", () => {
  for (const p of providers) {
    for (const b of GUIDES[p].copyBlocks) {
      it(`${p} ${b.id} (${b.language}) is valid`, () => {
        // Printed for the browser walkthrough's clipboard comparison.
        console.log(`fingerprint ${p} ${b.id} ${b.text.length} ${fingerprint(b.text)}`);
        expect(b.text).not.toMatch(/\r|\t/);
        expect(b.text.endsWith("\n")).toBe(false);
        switch (b.language) {
          case "json":
            expect(() => JSON.parse(b.text)).not.toThrow();
            break;
          case "yaml":
            expect(() => parseYamlSubset(b.text)).not.toThrow();
            break;
          case "shell": {
            expect(b.text.startsWith("#!/usr/bin/env bash\n")).toBe(true);
            expect(b.text).toContain("set -euo pipefail");
            if (bash) {
              const r = spawnSync("bash", ["-n"], { input: b.text, encoding: "utf8" });
              expect(r.stderr).toBe("");
              expect(r.status).toBe(0);
            }
            break;
          }
        }
      });
    }
  }

  it("gcp role YAML parses to the role gcloud reads", () => {
    const doc = parseYamlSubset(GUIDES.gcp.copyBlocks.find((b) => b.id === "gcp-role")!.text) as Record<string, Yaml>;
    expect(Object.keys(doc)).toEqual(["title", "description", "stage", "includedPermissions"]);
    expect(doc.stage).toBe("GA");
    expect(doc.includedPermissions).toEqual(GUIDES.gcp.permissions);
  });

  it("azure script's heredoc roles are the role JSON blocks with the subscription and group filled in", () => {
    const script = GUIDES.azure.copyBlocks.find((b) => b.id === "azure-cli")!.text;
    const docs = heredocs(script);
    for (const [file, id] of [
      ["eridian-provisioner-rg.json", "azure-role-group"],
      ["eridian-catalog-reader.json", "azure-role-subscription"],
    ] as const) {
      const body = docs.get(file);
      expect(body, file).toBeDefined();
      const block = GUIDES.azure.copyBlocks.find((b) => b.id === id)!;
      expect(block.filename).toBe(file);
      // bash expands $SUB and $RG in the unquoted heredoc.
      const expanded = body!.replaceAll("$SUB", "00000000-0000-0000-0000-000000000000").replaceAll("$RG", "eridian-nodes");
      const doc = JSON.parse(expanded);
      expect(doc.Actions).toEqual(JSON.parse(block.text).Actions);
      expect(doc.AssignableScopes[0]).not.toMatch(/[<>]/);
    }
  });

  it("gcp key-exception heredoc is a valid org policy", () => {
    const script = GUIDES.gcp.copyBlocks.find((b) => b.id === "gcp-key-policy")!.text;
    const body = heredocs(script).get("eridian-key-policy.yaml");
    expect(body).toBeDefined();
    const doc = parseYamlSubset(body!.replaceAll("${PROJECT}", "eridian-demo")) as Record<string, Yaml>;
    expect(doc.name).toBe("projects/eridian-demo/policies/iam.disableServiceAccountKeyCreation");
    expect(doc.spec).toEqual({ rules: [{ enforce: "false" }] });
  });

  it("aws script reads the policy file the IAM policy block names", () => {
    const script = GUIDES.aws.copyBlocks.find((b) => b.id === "aws-cli")!.text;
    const policy = GUIDES.aws.copyBlocks.find((b) => b.id === "aws-policy")!;
    expect(script).toContain(`file://${policy.filename}`);
  });

  it("gcp script reads the role file the YAML block names", () => {
    const script = GUIDES.gcp.copyBlocks.find((b) => b.id === "gcp-cli")!.text;
    const role = GUIDES.gcp.copyBlocks.find((b) => b.id === "gcp-role")!;
    expect(script).toContain(`--file ${role.filename}`);
  });

  it("the YAML checker rejects malformed documents", () => {
    for (const bad of ["a: 1\n  b: 2", "a:\n\tb: 1", "a: [1, 2]", "a:", "- x\nb: 1", "a: 1\na: 2"]) {
      expect(() => parseYamlSubset(bad), bad).toThrow();
    }
  });
});
