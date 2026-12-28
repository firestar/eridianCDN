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
  domainOptions,
  foundText,
  isNameserverDomainRefusal,
  nameChanges,
  nameSourceText,
  NAMES_BY_HAND,
  ownerHref,
  recordStateDetail,
  recordStateView,
  takeOverBlocker,
  takeOverPlan,
  takeOverRefusal,
  type StagedMap,
} from "./model";
import { ERIDIAN_PROVIDER_NAME } from "./UseForZones";
import type { DnsDomain, DnsNameserver, DnsRecordSet } from "./types";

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

describe("automatic nameserver names", () => {
  const ns = (id: string, extra: Partial<DnsNameserver> = {}): DnsNameserver => ({ node_id: id, node_name: id, supported: true, enabled: true, ...extra });
  const dom = (id: string, name: string, extra: Partial<DnsDomain> = {}): DnsDomain => ({ schema: "", id, name, backend: "eridian", soa: {}, record_sets: 0, created_at: "", revision: 1, ...extra });

  it("lists the domains by name with the empty choice first, and never drops a chosen value", () => {
    const list = [dom("dnsd_b", "b.example", { backend: "provider" }), dom("dnsd_a", "a.example")];
    const opts = domainOptions(list, "dnsd_a", true, NAMES_BY_HAND);
    expect(opts.map((o) => o.value)).toEqual(["", "dnsd_a", "dnsd_b"]);
    expect(opts[0]!.label).toBe("None (type names by hand)");
    expect(opts[1]).toEqual({ value: "dnsd_a", label: "a.example", hint: "On your servers" });
    expect(opts[2]!.hint).toBe("At a DNS provider");
    // No ID is ever a label.
    expect(opts.some((o) => o.label.startsWith("dnsd_"))).toBe(false);
    expect(domainOptions(list, "dnsd_gone", true).at(-1)).toEqual({ value: "dnsd_gone", label: "A domain that no longer exists" });
    expect(domainOptions([], "dnsd_a", false).at(-1)!.label).toBe("Loading…");
    expect(domainOptions(list, "", true)[0]!.label).toBe("None");
  });

  it("says where a name comes from", () => {
    expect(nameSourceText(ns("a", { public_name: "ns2.example.com", public_name_source: "auto", number: 2 }), "example.com")).toBe("Automatic, number 2 in example.com");
    expect(nameSourceText(ns("a", { public_name: "dns.other.net", public_name_source: "manual", number: 3 }), "example.com")).toMatch(/by hand.*ns3\.example\.com/);
    expect(nameSourceText(ns("a", { public_name: "ns1.example.com", public_name_source: "manual", number: 1 }), "example.com")).toBe("Set by hand on this server");
    // Off: nothing new is said (older controllers send no source either).
    expect(nameSourceText(ns("a", { public_name: "ns1.example.com" }), "")).toBe("");
    expect(nameSourceText(ns("a"), "example.com")).toMatch(/No name yet/);
  });

  it("words every record state and shows the controller's error text", () => {
    expect(recordStateView(ns("a", { record_state: "in_sync" }))).toEqual({ tone: "good", text: "Address records in sync" });
    expect(recordStateView(ns("a", { record_state: "pending" }))!.tone).toBe("warn");
    expect(recordStateView(ns("a", { record_state: "clash" }))!.tone).toBe("bad");
    expect(recordStateView(ns("a", { record_state: "error" }))!.tone).toBe("bad");
    expect(recordStateView(ns("a"))).toBeNull();
    expect(recordStateDetail(ns("a", { record_state: "in_sync" }))).toBe("");
    expect(recordStateDetail(ns("a", { record_state: "error", record_error: "the provider refused" }))).toBe("the provider refused");
    expect(recordStateDetail(ns("a", { record_state: "pending" }))).toMatch(/up to a minute/);
    expect(recordStateDetail(ns("a", { record_state: "clash", public_name: "ns2.example.com" }))).toMatch(/^ns2\.example\.com already has records/);
  });

  it("describes what was found at a name and why it cannot be replaced", () => {
    expect(foundText({ type: "A", values: ["203.0.113.7", "203.0.113.8"], owner: "user" })).toBe("A 203.0.113.7, 203.0.113.8");
    expect(foundText({ type: "A", values: ["203.0.113.7"], proxied: true })).toBe("A 203.0.113.7 (proxied)");
    expect(foundText({ type: "CNAME", values: ["edge.example.net"], owner: "zone", owner_ref: "zone_1" })).toBe("CNAME edge.example.net (kept by a zone)");
    expect(foundText({ type: "A", values: ["203.0.113.7"], read_only: true })).toMatch(/read only at the provider/);
    expect(takeOverBlocker([{ type: "CNAME", values: ["x.example.net"] }])).toMatch(/A CNAME record holds this name/);
    expect(takeOverBlocker([{ type: "A", values: ["203.0.113.7"], owner: "zone" }])).toMatch(/zone/);
    expect(takeOverBlocker([{ type: "A", values: ["203.0.113.7"], read_only: true }])).toMatch(/provider/);
    // No server ID or reason code reaches the reader.
    expect(takeOverBlocker([{ type: "A", values: [], owner: "zone", owner_ref: "zone_1" }])).not.toMatch(/zone_1/);
  });

  it("says exactly which records a take-over replaces", () => {
    const found = [
      { type: "A", values: ["203.0.113.7"] },
      { type: "AAAA", values: ["2001:db8::7"] },
    ];
    expect(takeOverPlan(found, ["203.0.113.12"])).toEqual([
      { type: "A", from: ["203.0.113.7"], to: ["203.0.113.12"] },
      { type: "AAAA", from: ["2001:db8::7"], to: [] },
    ]);
    expect(takeOverPlan([{ type: "A", values: ["203.0.113.7"] }], ["203.0.113.12", "2001:db8::12"])).toEqual([
      { type: "A", from: ["203.0.113.7"], to: ["203.0.113.12"] },
      { type: "AAAA", from: [], to: ["2001:db8::12"] },
    ]);
    expect(takeOverPlan(undefined, undefined)).toEqual([]);
  });

  it("maps every take-over refusal to a sentence", () => {
    const refused = (reason: string, details: Record<string, string> = {}) => takeOverRefusal({ code: "failed_precondition", message: `raw ${reason}`, details: { reason, ...details } });
    for (const reason of ["feature_off", "no_record_name", "duplicate_public_name", "no_public_address", "not_replaceable"]) {
      const text = refused(reason);
      expect(text).not.toMatch(/raw|_/);
      expect(text.length).toBeGreaterThan(30);
    }
    expect(refused("feature_off")).toMatch(/turned off/);
    expect(refused("no_public_address")).toMatch(/no public address/);
    expect(refused("not_replaceable", { type: "CNAME", owner: "user" })).toMatch(/A CNAME record holds this name/);
    expect(refused("not_replaceable", { type: "A", owner: "zone", owner_ref: "zone_1" })).toMatch(/A zone keeps a record/);
    expect(refused("not_replaceable", { type: "A", owner: "user" })).toMatch(/provider stores this record/);
    expect(takeOverRefusal({ code: "revision_mismatch", message: "raw" })).toMatch(/changed just now/);
    // Anything else (the provider's own error) is shown as the controller said it.
    expect(takeOverRefusal({ code: "unavailable", message: "The provider cannot be reached." })).toBe("The provider cannot be reached.");
  });

  it("previews the renames of another nameserver domain", () => {
    const servers = [
      ns("lax", { public_name: "ns2.old.example", public_name_source: "auto", number: 2 }),
      ns("sfo", { public_name: "ns1.old.example", public_name_source: "auto", number: 1 }),
      ns("own", { public_name: "dns.own.example", public_name_source: "manual", number: 3 }),
      ns("off", { enabled: false }),
    ];
    expect(nameChanges(servers, "new.example")).toEqual([
      { server: "sfo", from: "ns1.old.example", to: "ns1.new.example" },
      { server: "lax", from: "ns2.old.example", to: "ns2.new.example" },
    ]);
    expect(nameChanges(servers, "").map((c) => c.to)).toEqual(["", ""]);
    expect(nameChanges(servers, "old.example")).toEqual([]);
    // A name typed by hand on another server equals a new automatic name: flagged, since the two would clash.
    const typed = [...servers, ns("byhand", { public_name: "ns2.new.example", public_name_source: "manual" })];
    expect(nameChanges(typed, "new.example")).toEqual([
      { server: "sfo", from: "ns1.old.example", to: "ns1.new.example" },
      { server: "lax", from: "ns2.old.example", to: "ns2.new.example", takenBy: "byhand" },
    ]);
    expect(nameChanges(typed, "").some((c) => c.takenBy)).toBe(false);
  });

  it("knows the refused delete of the nameserver domain and the new record owner", () => {
    expect(isNameserverDomainRefusal({ code: "failed_precondition", details: { reason: "nameserver_domain", settings: "dns.nameserver_domain" } })).toBe(true);
    expect(isNameserverDomainRefusal({ code: "failed_precondition", details: { reason: "in_use" } })).toBe(false);
    const kept: DnsRecordSet = { name: "ns1", type: "A", values: ["203.0.113.11"], owner: "nameserver", owner_ref: "node_1" };
    expect(lockReason(kept)).toMatch(/nameserver/);
    expect(lockReason(kept)).not.toMatch(/node_1/);
    expect(ownerHref(kept)).toBe("/dns/servers");
  });
});
describe("use for zones", () => {
  it("creates the eridian provider under a name the controller accepts", () => {
    // api/v1 provider names: a letter, then letters, digits, '_' or '-' (1-64).
    expect(ERIDIAN_PROVIDER_NAME).toMatch(/^[A-Za-z][A-Za-z0-9_-]{0,63}$/);
  });
});