import { describe, expect, it } from "vitest";
import {
  answerView,
  describe as words,
  formErrors,
  formFromSet,
  fullName,
  listRows,
  matchesRecord,
  nameserverWarnings,
  problemsByKey,
  relativeName,
  rowFromValue,
  setFromForm,
  stage,
  stageDelete,
  toChangeSet,
  valueFromRow,
  valueIndex,
  withStaged,
  zoneFileLines,
  fmtTTL,
  lockReason,
  unsupportedReason,
  type StagedMap,
} from "./model";
import { ERIDIAN_PROVIDER_NAME } from "./UseForZones";
import type { DnsNameserver, DnsRecordSet } from "./types";

const www: DnsRecordSet = { name: "www", type: "A", ttl: 300, values: ["192.0.2.1"], version: "v1" };
const mx: DnsRecordSet = { name: "@", type: "MX", values: ["10 mail.example.net"], version: "v2" };
const sets = new Map([
  ["www/A", www],
  ["@/MX", mx],
]);

describe("names", () => {
  it("relative and full names", () => {
    expect(relativeName("", "example.com")).toBe("@");
    expect(relativeName("WWW.example.com", "example.com")).toBe("www");
    expect(relativeName("example.com.", "example.com")).toBe("@");
    expect(relativeName("api.v2", "example.com")).toBe("api.v2");
    expect(fullName("@", "example.com")).toBe("example.com");
    expect(fullName("www", "example.com")).toBe("www.example.com");
  });
});

describe("staging", () => {
  it("edits, renames, deletes and drops no-op edits", () => {
    let m: StagedMap = {};
    m = stage(m, sets, www, { ...www, values: ["192.0.2.2"] });
    expect(m["www/A"]).toMatchObject({ base: www, after: { values: ["192.0.2.2"] } });
    // back to the original: nothing staged
    m = stage(m, sets, www, { ...www });
    expect(m).toEqual({});
    // rename: delete old key, create new
    m = stage(m, sets, www, { ...www, name: "web" });
    expect(Object.keys(m).sort()).toEqual(["web/A", "www/A"]);
    expect(m["www/A"]!.after).toBeUndefined();
    expect(m["web/A"]!.base).toBeUndefined();
    // deleting a new set drops it
    m = stageDelete(m, { ...www, name: "web" });
    expect(Object.keys(m)).toEqual(["www/A"]);
    m = stageDelete(m, mx);
    const cs = toChangeSet(m, 7, "tidy");
    expect(cs.expected_revision).toBe(7);
    expect(cs.comment).toBe("tidy");
    expect(cs.changes).toEqual([
      { op: "delete", name: "@", type: "MX", version: "v2" },
      { op: "delete", name: "www", type: "A", version: "v1" },
    ]);
    expect(cs.keys).toEqual(["@/MX", "www/A"]);
  });

  it("upserts carry ttl, proxied and the read version", () => {
    const m = stage({}, sets, www, { ...www, ttl: 60, proxied: true });
    expect(toChangeSet(m, 1).changes[0]).toEqual({ op: "upsert", name: "www", type: "A", ttl: 60, values: ["192.0.2.1"], proxied: true, version: "v1" });
  });

  it("maps problems to staged keys and value rows", () => {
    const by = problemsByKey(
      [
        { field: "changes[1].values[0]", code: "invalid_argument", message: "bad" },
        { code: "revision_mismatch", message: "moved" },
      ],
      ["@/MX", "www/A"],
    );
    expect(by["www/A"]![0]!.message).toBe("bad");
    expect(by[""]![0]!.code).toBe("revision_mismatch");
    expect(valueIndex("changes[1].values[2]")).toBe(2);
  });

  it("shows staged sets in the list", () => {
    const m = stage(stageDelete({}, mx), sets, undefined, { name: "api", type: "CNAME", values: ["www.example.com"] });
    const list = withStaged([mx, www], m);
    expect(list.map((s) => `${s.name}/${s.type}`)).toEqual(["@/MX", "api/CNAME", "www/A"]);
  });
});

describe("forms", () => {
  it("round-trips values per type", () => {
    for (const [t, v] of [
      ["MX", "10 mail.example.com"],
      ["SRV", "10 5 5060 sip.example.com"],
      ["CAA", '0 issue "letsencrypt.org"'],
      ["TXT", "v=spf1  -all"],
      ["A", "192.0.2.1"],
    ] as const) {
      expect(valueFromRow(t, rowFromValue(t, v))).toBe(v);
    }
  });

  it("checks fields per type", () => {
    const f = formFromSet(undefined);
    expect(formErrors(f, "example.com")).toMatchObject({ name: expect.any(String), "rows.0": expect.any(String) });
    f.name = "www";
    f.rows[0]!.text = "300.1.1.1";
    expect(formErrors(f, "example.com")["rows.0"]).toMatch(/192\.0\.2\.10/);
    f.rows[0]!.text = "192.0.2.1";
    expect(formErrors(f, "example.com")).toEqual({});
    f.type = "CNAME";
    f.name = "@";
    f.rows[0]!.text = "www.example.com";
    expect(formErrors(f, "example.com")["type"]).toMatch(/ALIAS/);
    f.type = "ALIAS";
    expect(formErrors(f, "example.com", { hosted: false })["type"]).toBeDefined();
    expect(formErrors(f, "example.com", { hosted: true })).toEqual({});
    const mxf = formFromSet({ name: "@", type: "MX", values: ["99999 mail"] });
    expect(formErrors(mxf, "example.com")).toMatchObject({ "rows.0.priority": expect.any(String), "rows.0": expect.any(String) });
    const srv = formFromSet({ name: "sip", type: "SRV", values: ["1 1 5060 sip.example.com"] });
    expect(formErrors(srv, "example.com")["name"]).toMatch(/_service/);
    const ttl = formFromSet(www);
    ttl.ttl = "custom";
    ttl.ttlCustom = "10";
    expect(formErrors(ttl, "example.com")["ttl"]).toBeDefined();
  });

  it("builds the set, proxied only where it applies", () => {
    const f = formFromSet(www);
    f.proxied = true;
    expect(setFromForm(f, "example.com", true)).toEqual({ name: "www", type: "A", ttl: 300, values: ["192.0.2.1"], proxied: true });
    expect(setFromForm(f, "example.com", false).proxied).toBeUndefined();
    expect(formFromSet({ ...www, ttl: 1234 }).ttl).toBe("custom");
  });
});

describe("wording", () => {
  it("describes records and TTLs plainly", () => {
    expect(words({ name: "@", type: "TXT", values: ["v=spf1 -all"] })).toBe("Who may send mail");
    expect(words({ name: "_dmarc", type: "TXT", values: ["v=DMARC1; p=none"] })).toBe("Mail policy");
    expect(fmtTTL(0, true, 3600)).toBe("Default (1 h)");
    expect(fmtTTL(0, false)).toBe("Automatic");
    expect(fmtTTL(300, true)).toBe("5 min");
    expect(fmtTTL(86400, true)).toBe("24 h");
    expect(lockReason({ ...www, owner: "zone", owner_ref: "zone_1" })).toMatch(/zone/);
    expect(lockReason({ ...www, read_only: true, read_only_reason: "flattened" })).toBe("flattened");
  });

  it("never claims a correct answer it did not see", () => {
    expect(answerView("checking", undefined).text).toBe("Checking…");
    expect(answerView("different", ["192.0.2.9"]).text).toMatch(/Wrong answer: 192\.0\.2\.9/);
    expect(answerView("unreachable", undefined, "read udp: i/o timeout").text).toMatch(/Unreachable/);
    expect(answerView("match", ["x"]).tone).toBe("good");
  });
});

describe("lists", () => {
  it("groups by name and filters by name, value and type", () => {
    const rows = listRows([mx, www, { ...www, type: "AAAA", values: ["2001:db8::1"] }]);
    expect(rows.map((r) => `${r.first ? "#" : ""}${r.key}`)).toEqual(["#@/MX", "#www/A", "www/AAAA"]);
    expect(matchesRecord(www, "www.example", "example.com", "")).toBe(true);
    expect(matchesRecord(www, "192.0.2", "example.com", "")).toBe(true);
    expect(matchesRecord(www, "", "example.com", "MX")).toBe(false);
  });

  it("counts zone file records", () => {
    expect(zoneFileLines("$ORIGIN example.com.\n; c\n@ IN A 192.0.2.1\n\nwww CNAME @\n")).toBe(2);
  });
});

describe("nameservers", () => {
  const ns = (id: string, extra: Partial<DnsNameserver> = {}): DnsNameserver => ({ node_id: id, node_name: id, supported: true, enabled: true, public_name: `${id}.example.com`, ...extra });
  it("warns for fewer than two and one site", () => {
    const site = (id: string) => (id === "c" ? "lax" : "sfo");
    expect(nameserverWarnings([], [], site)[0]!.level).toBe("bad");
    expect(nameserverWarnings(["a"], [ns("a")], site)[0]!.text).toMatch(/Only one/);
    expect(nameserverWarnings(["a", "b"], [ns("a"), ns("b")], site)[0]!.text).toMatch(/one site/);
    expect(nameserverWarnings(["a", "c"], [ns("a"), ns("c")], site)).toEqual([]);
    expect(nameserverWarnings(["a", "c"], [ns("a", { enabled: false }), ns("c")], site)[0]!.text).toMatch(/off/);
  });
  it("explains unsupported servers", () => {
    expect(unsupportedReason(ns("a", { supported: false, version: "1.2.1" }))).toMatch(/1\.2\.1/);
    expect(unsupportedReason(ns("a", { public_name: "" }))).toMatch(/public name/);
    expect(unsupportedReason(ns("a"))).toBe("");
  });
});

describe("use for zones", () => {
  it("creates the eridian provider under a name the controller accepts", () => {
    // api/v1 provider names: a letter, then letters, digits, '_' or '-' (1-64).
    expect(ERIDIAN_PROVIDER_NAME).toMatch(/^[A-Za-z][A-Za-z0-9_-]{0,63}$/);
  });
});