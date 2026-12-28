import { describe, expect, it } from "vitest";
import type { EridianEvent } from "../api/types";
import {
  actionJobOf,
  actionText,
  alertQueryOf,
  alertsHref,
  auditHref,
  auditListHref,
  auditQueryOf,
  emptyRuleForm,
  eventSummary,
  fieldRows,
  jobQueryOf,
  jobsHref,
  newLinkRuleHref,
  nodeAlertsHref,
  pendingSplit,
  ruleFormErrors,
  ruleFormOf,
  ruleSpecOf,
  ruleSummary,
  subjectHref,
  nameserverAlertHref,
} from "./model";

describe("subject navigation", () => {
  it("opens the page that shows each affected resource", () => {
    expect(subjectHref({ kind: "node", id: "node_a b" })).toBe("/servers/nodes/node_a%20b");
    expect(subjectHref({ kind: "share", id: "shr_1" })).toBe("/shares/shr_1");
    expect(subjectHref({ kind: "site", id: "site_1" })).toBe("/servers?site=site_1#inventory");
    expect(subjectHref({ kind: "cloud_provision", id: "cprov_1" })).toBe("/provisioning#jobs");
    expect(subjectHref({ kind: "remote_enrollment", id: "renr_1" })).toBe("/servers#enrollment");
    expect(subjectHref({ kind: "automation_rule", id: "arule_1" })).toBe("/automation?rule=arule_1#rules");
    expect(subjectHref({ kind: "alert", id: "alrt_1" })).toBe("/alerts?alert=alrt_1#alerts");
    expect(subjectHref({ kind: "job", id: "job_1" })).toBe("/operations?job=job_1#jobs");
    expect(subjectHref({ kind: "notification", id: "ntf_1" })).toBe("/alerts#inbox");
    expect(subjectHref({ kind: "unknown_kind", id: "x" })).toBe("");
    expect(subjectHref(undefined)).toBe("");
  });

  it("builds audit, alert and prefilled-rule links", () => {
    expect(auditHref("node", "node_1")).toBe("/operations?subject_kind=node&subject_id=node_1#audit");
    expect(nodeAlertsHref("node_1")).toBe("/alerts?node=node_1#alerts");
    expect(nodeAlertsHref("node_1", "")).toBe("/alerts?state=all&node=node_1#alerts");
    expect(newLinkRuleHref("node_a", "node_b")).toBe("/automation?rule=new&link=node_a%7Cnode_b#rules");
  });
});

describe("URL filters", () => {
  it("round-trips job filters and ignores unknown states", () => {
    const q = jobQueryOf("state=failed&type=ops.&job=job_1");
    expect(q).toEqual({ state: "failed", type: "ops.", job: "job_1" });
    expect(jobsHref(q)).toBe("/operations?state=failed&type=ops.&job=job_1#jobs");
    expect(jobQueryOf("state=bogus").state).toBe("");
  });

  it("round-trips audit filters", () => {
    const q = auditQueryOf("type=automation.&subject_kind=node&subject_id=node_1&user=usr_1");
    expect(auditListHref(q)).toBe("/operations?type=automation.&subject_kind=node&subject_id=node_1&user=usr_1#audit");
    expect(auditListHref({})).toBe("/operations#audit");
  });

  it("defaults alerts to open and keeps 'all' explicit", () => {
    expect(alertQueryOf("").state).toBe("open");
    expect(alertQueryOf("state=all").state).toBe("");
    expect(alertQueryOf("state=resolved&source=rule&node=node_1").source).toBe("rule");
    expect(alertQueryOf("source=nope").source).toBe("");
    expect(alertsHref({ state: "open", node: "node_1" })).toBe("/alerts?node=node_1#alerts");
    expect(alertsHref({ state: "", rule: "arule_1" })).toBe("/alerts?state=all&rule=arule_1#alerts");
    expect(alertsHref(alertQueryOf("state=resolved&alert=alrt_1"))).toBe("/alerts?state=resolved&alert=alrt_1#alerts");
  });
});

describe("rule editor", () => {
  it("starts new rules in dry run with the controller defaults", () => {
    const f = emptyRuleForm();
    expect(f.mode).toBe("dry_run");
    expect(ruleFormErrors(f)).toHaveProperty("name");
    const spec = ruleSpecOf({ ...f, name: " NYC links " });
    expect(spec).toMatchObject({ name: "NYC links", condition: "link_failing", target: "from", consecutive: 2, recovery: 2, cooldown_seconds: 300, budget: 3, max_actions_per_hour: 10 });
    expect(spec.scope).toEqual({});
    expect(spec.threshold_ms).toBeUndefined();
    expect(spec.threshold_seconds).toBeUndefined();
  });

  it("sends only the fields that apply to the condition", () => {
    const f = { ...emptyRuleForm(), name: "hb", condition: "node_heartbeat_overdue" as const, node_ids: ["node_1"], links: ["node_1|node_2"] };
    expect(ruleFormErrors(f).links).toBeTruthy();
    const spec = ruleSpecOf({ ...f, links: [] });
    expect(spec.target).toBeUndefined();
    expect(spec.threshold_seconds).toBe(300);
    expect(spec.scope).toEqual({ node_ids: ["node_1"] });
    const lat = ruleSpecOf({ ...emptyRuleForm(), name: "lat", condition: "link_high_latency", threshold_ms: "750", links: ["node_a|node_b"], target: "to" });
    expect(lat).toMatchObject({ threshold_ms: 750, target: "to", scope: { links: [{ from_node_id: "node_a", to_node_id: "node_b" }] } });
  });

  it("validates bounds like api/v1 AutomationRuleSpec.Validate", () => {
    const base = { ...emptyRuleForm(), name: "x" };
    expect(ruleFormErrors(base)).toEqual({});
    expect(ruleFormErrors({ ...base, consecutive: "0" }).consecutive).toBeTruthy();
    expect(ruleFormErrors({ ...base, cooldown_seconds: "4" }).cooldown_seconds).toBeTruthy();
    expect(ruleFormErrors({ ...base, budget: "21" }).budget).toBeTruthy();
    expect(ruleFormErrors({ ...base, max_actions_per_hour: "1.5" }).max_actions_per_hour).toBeTruthy();
    expect(ruleFormErrors({ ...base, require_approval: true }).require_approval).toBeTruthy();
    expect(ruleFormErrors({ ...base, require_approval: true, action: "drain" })).toEqual({});
    // Thresholds only matter for their condition.
    expect(ruleFormErrors({ ...base, threshold_ms: "0" })).toEqual({});
    expect(ruleFormErrors({ ...base, condition: "link_high_latency", threshold_ms: "0" }).threshold_ms).toBeTruthy();
    expect(ruleFormErrors({ ...base, condition: "node_heartbeat_overdue", threshold_seconds: "5" }).threshold_seconds).toBeTruthy();
  });

  it("round-trips a stored rule and summarizes it", () => {
    const spec = ruleSpecOf({ ...emptyRuleForm(), name: "drain", action: "drain", require_approval: true, mode: "enforce", site_ids: ["site_1"] });
    expect(ruleSpecOf(ruleFormOf(spec))).toEqual(spec);
    expect(ruleSummary(spec, "NYC")).toBe("NYC · Link failing for 2 samples → drain the sending server (after approval)");
  });

  it("handles agent-side actions like api/v1 (card 37b)", () => {
    const base = { ...emptyRuleForm(), name: "x" };
    // Link actions need a link condition with target to.
    expect(ruleFormErrors({ ...base, action: "redial", target: "from" }).target).toBeTruthy();
    expect(ruleFormErrors({ ...base, action: "redial", target: "to" })).toEqual({});
    expect(ruleFormErrors({ ...base, action: "alternate_path", condition: "node_failing" }).action).toBeTruthy();
    expect(ruleFormErrors({ ...base, action: "rescan", condition: "node_failing" })).toEqual({});
    // Rate and duration bounds.
    expect(ruleFormErrors({ ...base, action: "throttle", target: "to", throttle_mbps: "0.01" }).throttle_bytes_per_second).toBeTruthy();
    expect(ruleFormErrors({ ...base, action: "throttle", target: "to", throttle_mbps: "" }).throttle_bytes_per_second).toBeTruthy();
    expect(ruleFormErrors({ ...base, action: "throttle", target: "to", duration_seconds: "30" }).duration_seconds).toBeTruthy();
    expect(ruleFormErrors({ ...base, action: "drain", duration_seconds: "30", throttle_mbps: "" })).toEqual({});

    const th = ruleSpecOf({ ...base, action: "throttle", target: "to", throttle_mbps: "2.5", duration_seconds: "600" });
    expect(th).toMatchObject({ action: "throttle", target: "to", throttle_bytes_per_second: 2_500_000, duration_seconds: 600 });
    expect(ruleSpecOf(ruleFormOf(th))).toEqual(th);
    expect(ruleSummary(th, "Fleet")).toBe("Fleet · Link failing for 2 samples → throttle the link to 2.5 MB/s for 10 min");
    const alt = ruleSpecOf({ ...base, action: "alternate_path", target: "to" });
    expect(alt.duration_seconds).toBe(900);
    expect(alt.throttle_bytes_per_second).toBeUndefined();
    const rd = ruleSpecOf({ ...base, action: "redial", target: "to" });
    expect(rd.duration_seconds).toBeUndefined();
    expect(ruleSummary(rd, "Fleet")).toBe("Fleet · Link failing for 2 samples → redial the link from the receiving server");
    expect(ruleSummary(ruleSpecOf({ ...base, action: "rescan", condition: "node_failing" }), "Fleet")).toBe("Fleet · Server reports failing for 2 samples → rescan the server's shares");
  });

  it("describes action jobs with their peer", () => {
    const job = { type: "ops.action", payload: { action: "throttle", node_id: "node_b", peer_node_id: "node_a", rate_bytes_per_second: 5_000_000, duration_seconds: 900 } };
    const a = actionJobOf(job)!;
    expect(a).toEqual({ action: "throttle", node_id: "node_b", peer_node_id: "node_a", rate_bytes_per_second: 5_000_000, duration_seconds: 900 });
    expect(actionText(a.action, "B", "A", a.rate_bytes_per_second, a.duration_seconds)).toBe("Throttle A → B to 5 MB/s for 15 min");
    expect(actionJobOf({ type: "ops.email", payload: {} })).toBeNull();
    expect(actionJobOf({ type: "ops.action", payload: { action: "drain", node_id: "node_b" } })?.peer_node_id).toBeUndefined();
  });
});

describe("event wording", () => {
  const ev = (type: string, data?: Record<string, unknown>): EridianEvent => ({
    schema: "eridian.event/v1",
    id: "evt_1",
    seq: 1,
    time: "2026-12-18T00:00:00Z",
    type,
    source: { role: "controller" },
    actor: { kind: "system", id: "automation" },
    subject: { kind: "job", id: "job_1" },
    ...(data ? { data } : {}),
  });
  it("names operations events and flags failures", () => {
    expect(eventSummary(ev("job.failed", { attempts: 3, job_type: "ops.action" }))).toMatchObject({ title: "Failed", bad: true, detail: "attempt 3" });
    expect(eventSummary(ev("automation.action_failed", { error: "node is revoked" })).detail).toContain("error: node is revoked");
    expect(eventSummary(ev("alert.opened")).bad).toBe(false);
    expect(eventSummary(ev("something.custom_thing")).title).toBe("Something custom thing");
    expect(eventSummary(ev("node.online")).title).toBe("Server online");
    expect(eventSummary(ev("automation_rule.created")).title).toBe("Automation rule created");
    expect(eventSummary(ev("session.created")).title).toBe("Signed in"); // existing access wording wins
  });
});

describe("detail fields", () => {
  it("renders a document as rows without wire-format schema identifiers", () => {
    const rows = fieldRows({
      schema: "eridian.job/v1",
      node_id: "node_1",
      attempts: 2,
      nested: { schema: "eridian.node_action/v1", kind: "redial", empty: "" },
      ids: ["a", "b"],
      items: [{ name: "x" }],
      kind_ref: "eridian.alert/v1",
    });
    expect(rows).toEqual([
      { label: "Node id", value: "node_1" },
      { label: "Attempts", value: "2" },
      { label: "Nested › kind", value: "redial" },
      { label: "Ids", value: "a, b" },
      { label: "Items › 1 › name", value: "x" },
    ]);
    expect(JSON.stringify(rows)).not.toContain("/v1");
    expect(fieldRows("done")).toEqual([{ label: "Value", value: "done" }]);
    expect(fieldRows(null)).toEqual([]);
  });
});

describe("desired configuration", () => {
  it("splits servers behind the revision into ready and unreachable", () => {
    expect(
      pendingSplit([
        { state: "applied", conn: "online", applied_known: true },
        { state: "pending", conn: "online", applied_known: true },
        { state: "failed", conn: "online", applied_known: true },
        { state: "offline", conn: "offline", applied_known: true },
        { state: "offline", conn: "unknown", applied_known: false },
        { state: "pending", conn: "stale", applied_known: false },
      ]),
    ).toEqual({ ready: 2, unreachable: 3, unknown: 2 });
    expect(pendingSplit([])).toEqual({ ready: 0, unreachable: 0, unknown: 0 });
  });
});
// Access log alerts (contract v47, api/v1/edge_log.go): a built-in source like zone_dns.
import { builtinSource as sourceText, conditionLabel as kindText, serviceLogHref } from "./model";

describe("access log alerts", () => {
  it("have a plain title and source", () => {
    expect(kindText("access_log_dropped")).toBe("Access log lines dropped");
    expect(sourceText("access_log")).toBe("Access logs");
    expect(sourceText("zone_dns")).toBe("Zone DNS records");
    expect(sourceText("heartbeat")).toBe("Heartbeat");
  });
  it("link to a service's page with its access log open", () => {
    expect(serviceLogHref("svc_1")).toBe("/delivery?service=svc_1&tool=log#services");
  });
});

describe("DNS hosting alerts (source dns, contract v48)", () => {
  it("are labeled DNS hosting, not Heartbeat", () => {
    expect(sourceText("dns")).toBe("DNS hosting");
    expect(kindText("dns_nameserver_down")).toBe("Nameserver not serving");
    expect(kindText("dns_copy_stale")).toBe("Nameserver copy out of date");
  });
  it("label the nameserver name alerts and link to where the records are taken over (v50)", () => {
    expect(kindText("dns_nameserver_clash")).toBe("Nameserver name used by other records");
    expect(kindText("dns_nameserver_record")).toBe("Nameserver address records not kept");
    expect(nameserverAlertHref({ source: "dns", condition: "dns_nameserver_clash" })).toBe("/dns/servers");
    expect(nameserverAlertHref({ source: "dns", condition: "dns_nameserver_record" })).toBe("/dns/servers");
    expect(nameserverAlertHref({ source: "dns", condition: "dns_nameserver_down" })).toBe("");
    expect(nameserverAlertHref({ source: "rule", condition: "dns_nameserver_clash" })).toBe("");
  });
  it("keep source=dns in the URL filter", () => {
    expect(alertQueryOf("?source=dns").source).toBe("dns");
    expect(alertQueryOf("?source=bogus").source).toBe("");
    expect(alertsHref({ source: "dns" })).toContain("source=dns");
  });
});

describe("geolocation database alerts", () => {
  it("have a plain title and source", () => {
    expect(kindText("geoip_missing")).toBe("Country and location database missing");
    expect(kindText("geoip_stale")).toBe("Country and location database out of date");
    expect(sourceText("geoip")).toBe("IP geolocation database");
  });
});
