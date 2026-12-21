// Automation section (card 38, v25 design): rule rows with inline preview,
// edit, enable/disable and delete; the rule editor dialog with a dry-run
// preview of affected servers; the safeguards that bound automation; the
// approval queue and cluster-wide alert/automation settings. Rules act on
// directional link and server conditions; new rules start in dry run.
// ?rule=<id>|new opens the editor; ?link=from|to or ?node=<id> prefill a
// new rule's scope (links from Network and server pages).

import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent, type Ref } from "react";
import { can } from "../access";
import type { ApiError } from "../api/client";
import type { EridianEvent, Page, Session } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { MultiPick } from "../delivery/MultiPick";
import type { Section } from "../nav";
import { useNodeNames, type NodeNames } from "../network/NetworkPage";
import { Card, Dialog, EntryList, EntryRow, PageHeader, ReviewDialog, StatusBadge, useToast } from "../ui";
import { navigate, useLocation } from "../router";
import { ConfirmButton, nodePath, useLabels, usePoll, when, type Labels } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { ops, type Action, type Approval, type ApprovalState, type AutomationRule, type Delivery, type DryRun, type OpsSettings } from "./api";
import {
  ACTIONS,
  alertsHref,
  APPROVAL_STATES,
  approvalTone,
  auditHref,
  auditListHref,
  AUTOMATION,
  CONDITIONS,
  DELIVERIES,
  deliveryLabel,
  duration,
  emptyRuleForm,
  isLinkCondition,
  isPeerAction,
  isTimedAction,
  jobsHref,
  linkHref,
  OUTCOMES,
  mbps,
  ruleFormErrors,
  ruleFormOf,
  ruleSpecOf,
  ruleSummary,
  type RuleForm,
  THROTTLE_MAX,
  THROTTLE_MIN,
} from "./model";
import { Badge, EventList, Link, MoreButton, Notice, Tabs, usePaged } from "./ui";

const tabs = [
  { id: "rules", title: "Rules" },
  { id: "approvals", title: "Approvals" },
  { id: "settings", title: "Settings" },
] as const;

const approvalVerb: Record<Action, string> = {
  alert: "Alert for",
  maintenance: "Maintenance for",
  drain: "Drain",
  redial: "Redial the link to",
  alternate_path: "Route around the link to",
  throttle: "Throttle the link to",
  rescan: "Rescan",
};

/** "Throttle the link to B from A": the acting server and, for link actions, the sending peer. */
function approvalHead(a: Approval, name: (id: string) => string) {
  return (
    <>
      {approvalVerb[a.action] ?? a.action} <Link to={nodePath(a.node_id)}>{name(a.node_id)}</Link>
      {a.peer_node_id ? (
        <>
          {" from "}
          <Link to={nodePath(a.peer_node_id)}>{name(a.peer_node_id)}</Link>
        </>
      ) : null}
    </>
  );
}

export function AutomationPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const labels = useLabels();
  const names = useNodeNames();
  const tab = tabs.find((t) => t.id === loc.hash)?.id ?? "rules";
  const p = new URLSearchParams(loc.search);
  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      <Tabs label="Automation views" tabs={tabs} current={tab} hrefOf={(id) => `${AUTOMATION}#${id}`} />
      {labels.error ? <ErrorState error={labels.error} onRetry={labels.reload} /> : null}
      {tab === "rules" ? (
        <RulesView session={session} labels={labels} names={names} open={p.get("rule") ?? ""} prefillLink={p.get("link") ?? ""} prefillNode={p.get("node") ?? ""} />
      ) : null}
      {tab === "approvals" ? <ApprovalsView session={session} names={names} /> : null}
      {tab === "settings" ? <SettingsView session={session} /> : null}
    </>
  );
}

function scopeText(r: AutomationRule["scope"], labels: Labels, names: NodeNames): string {
  const parts: string[] = [];
  if (r.site_ids?.length) parts.push(r.site_ids.map((id) => labels.siteName(id)).join(", "));
  if (r.group_ids?.length) parts.push(r.group_ids.map((id) => labels.groupName(id)).join(", "));
  if (r.node_ids?.length) parts.push(r.node_ids.length > 2 ? `${r.node_ids.length} servers` : r.node_ids.map((id) => names.name(id)).join(", "));
  if (r.links?.length) parts.push(r.links.length > 1 ? `${r.links.length} links` : r.links.map((l) => `${names.name(l.from_node_id)} → ${names.name(l.to_node_id)}`).join(""));
  return parts.length ? parts.join(" + ") : "Whole fleet";
}

// ---- rules ----

function RulesView({
  session,
  labels,
  names,
  open,
  prefillLink,
  prefillNode,
}: {
  session: Session;
  labels: Labels;
  names: NodeNames;
  open: string;
  prefillLink: string;
  prefillNode: string;
}) {
  const edit = can(session, "cluster.edit");
  const audit = can(session, "audit.read");
  const toast = useToast();
  const [rules, setRules] = useState<AutomationRule[] | null>(null);
  const [settings, setSettings] = useState<OpsSettings | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(""); // rule ID being changed, or "pause"
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [preview, setPreview] = useState<{ rule: AutomationRule; dry: DryRun | null; error: ApiError | null } | null>(null);
  const [removing, setRemoving] = useState<AutomationRule | null>(null);
  const [pauseAsk, setPauseAsk] = useState(false);
  useEffect(() => {
    const ctl = new AbortController();
    ops.rules(ctl.signal).then(
      (r) => {
        if (ctl.signal.aborted) return;
        setRules(r.sort((a, b) => a.name.localeCompare(b.name)));
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    // Safeguards are shown when readable; the rule list does not depend on them.
    ops.settings(ctl.signal).then((s) => !ctl.signal.aborted && setSettings(s), () => undefined);
    return () => ctl.abort();
  }, [nonce]);
  const reload = () => setNonce((n) => n + 1);
  const ruleHref = (id: string) => (id ? `${AUTOMATION}?rule=${encodeURIComponent(id)}#rules` : `${AUTOMATION}#rules`);
  const openRule = (id: string) => navigate(ruleHref(id));

  const act = async (key: string, fn: () => Promise<string>) => {
    setBusy(key);
    setOpError(null);
    setNotice("");
    try {
      const msg = await fn();
      setNotice(msg);
      toast({ tone: "good", title: msg });
      setRemoving(null);
      setPauseAsk(false);
      reload();
    } catch (e) {
      const ae = toApiError(e);
      setOpError(ae);
      if (ae.code === "revision_mismatch") reload();
    } finally {
      setBusy("");
    }
  };
  const toggle = (r: AutomationRule) =>
    act(r.id, async () => {
      const saved = await ops.updateRule(r.id, r.revision, ruleSpecOf({ ...ruleFormOf(r), enabled: !r.enabled }));
      return `Rule “${saved.name}” ${saved.enabled ? "enabled" : "disabled"}.`;
    });
  const remove = (r: AutomationRule) =>
    act(r.id, async () => {
      await ops.deleteRule(r.id, r.revision);
      return `Rule “${r.name}” deleted.`;
    });
  const togglePause = () =>
    act("pause", async () => {
      if (!settings) return "";
      const s = await ops.putSettings({ ...settings, automation_paused: !settings.automation_paused });
      setSettings(s);
      return s.automation_paused ? "Rules paused." : "Rules resumed.";
    });
  const openPreview = (r: AutomationRule) => {
    setPreview({ rule: r, dry: null, error: null });
    ops.dryRunRule(r.id).then(
      (dry) => setPreview((p) => (p && p.rule.id === r.id ? { ...p, dry } : p)),
      (e: unknown) => setPreview((p) => (p && p.rule.id === r.id ? { ...p, error: toApiError(e) } : p)),
    );
  };

  const current = open && open !== "new" ? rules?.find((r) => r.id === open) : undefined;
  const paused = settings?.automation_paused ?? false;
  // Saved or deleted: back to the list, where the row shows the result.
  const editorDone = (msg: string) => {
    setNotice(msg);
    toast({ tone: "good", title: msg });
    reload();
    openRule("");
  };
  return (
    <div className="stack wide">
      <Card
        title={settings ? `Rules · ${paused ? "Paused" : "Enabled"}` : "Rules"}
        titleId="area-rules"
        meta={rules?.length ? `${rules.filter((r) => r.enabled).length} of ${rules.length} enabled` : undefined}
        flush
        actions={
          edit ? (
            <>
              {settings ? (
                <button type="button" disabled={!!busy} onClick={() => setPauseAsk(true)}>
                  {paused ? "Resume rules" : "Pause rules"}
                </button>
              ) : null}
              <button type="button" className="primary" onClick={() => openRule("new")}>
                New rule
              </button>
            </>
          ) : undefined
        }
      >
        <div className="ops-pad">
          <p className="muted ops-summary">
            A rule acts after enough consecutive samples of its condition. Cooldown, budget and hourly limits bound how often it acts; new rules start in dry run.
          </p>
          {paused ? (
            <p className="notice" role="status">
              Automation is paused: rules keep evaluating and opening alerts, but no automated action runs.
            </p>
          ) : null}
          <Notice text={notice} />
          <InlineError error={removing || pauseAsk ? null : opError} />
          {error ? <ErrorState error={error} onRetry={reload} /> : null}
        </div>
        {!rules && !error ? <Loading label="Loading rules" /> : null}
        {open && open !== "new" && rules && !current ? (
          <Empty title="Rule not found" action={<button type="button" onClick={() => openRule("")}>Back to rules</button>}>
            It may have been deleted.
          </Empty>
        ) : null}
        {rules && !rules.length ? (
          <Empty title="No automation rules yet">
            {edit ? "Create a rule; it starts in dry run so you can see what it would do before it acts." : "An operator with edit access can create rules."}
          </Empty>
        ) : null}
        {rules?.length ? (
          <EntryList label="Automation rules">
            {rules.map((r) => (
              <EntryRow
                key={r.id}
                tone={!r.enabled ? "muted" : r.mode === "dry_run" ? "warn" : "good"}
                primary={r.name}
                to={ruleHref(r.id)}
                secondary={
                  <>
                    {ruleSummary(r, scopeText(r.scope, labels, names))} · {duration(r.cooldown_seconds)} cooldown · budget {r.budget} · {r.max_actions_per_hour}/h ·{" "}
                    {deliveryLabel(r.delivery)} · <Link to={alertsHref({ rule: r.id, state: "" })}>Alerts</Link>
                    {audit ? (
                      <>
                        {" · "}
                        <Link to={auditHref("automation_rule", r.id)}>History</Link>
                      </>
                    ) : null}
                  </>
                }
                meta={
                  <span className="ops-row-meta">
                    {r.enabled ? null : <StatusBadge>Disabled</StatusBadge>}
                    {r.mode === "dry_run" ? <StatusBadge tone="warn">Dry run</StatusBadge> : <StatusBadge tone="good">Enforcing</StatusBadge>}
                    {r.require_approval ? <StatusBadge>Needs approval</StatusBadge> : null}
                  </span>
                }
                actions={
                  <>
                    <button type="button" aria-label={`Preview matches of rule ${r.name}`} onClick={() => openPreview(r)}>
                      Preview matches
                    </button>
                    <button type="button" aria-label={`${edit ? "Edit" : "View"} rule ${r.name}`} onClick={() => openRule(r.id)}>
                      {edit ? "Edit" : "View"}
                    </button>
                    {edit ? (
                      <>
                        <button type="button" disabled={!!busy} aria-label={`${r.enabled ? "Disable" : "Enable"} rule ${r.name}`} onClick={() => void toggle(r)}>
                          {r.enabled ? "Disable" : "Enable"}
                        </button>
                        <button
                          type="button"
                          className="danger"
                          disabled={!!busy}
                          aria-label={`Delete rule ${r.name}`}
                          onClick={() => {
                            setOpError(null);
                            setRemoving(r);
                          }}
                        >
                          Delete
                        </button>
                      </>
                    ) : null}
                  </>
                }
              />
            ))}
          </EntryList>
        ) : null}
      </Card>

      <div className="ops-grid">
        {settings ? (
          <Card title="Safeguards" actions={<Link to={`${AUTOMATION}#settings`}>{edit ? "Change" : "View settings"}</Link>}>
            <dl className="ops-facts">
              <dt>Automated actions</dt>
              <dd>{paused ? <StatusBadge tone="warn">Paused</StatusBadge> : <StatusBadge tone="good">Enabled</StatusBadge>}</dd>
              <dt>Fleet limit, all rules</dt>
              <dd>{settings.max_actions_per_hour.toLocaleString()} actions per hour</dd>
              <dt>Approvals expire after</dt>
              <dd>{duration(settings.approval_ttl_seconds)}</dd>
              <dt>Notification emails</dt>
              <dd>{settings.email_configured ? `${settings.max_emails_per_hour.toLocaleString()} per hour` : "Email not configured"}</dd>
            </dl>
            <p className="muted small">Each rule adds its own cooldown, per-server budget and hourly limit, shown on its row.</p>
          </Card>
        ) : null}
        {audit ? <ActivityCard names={names} rules={rules ?? []} nonce={nonce} /> : null}
      </div>

      {open === "new" && edit ? (
        <RuleEditor
          key={`new-${prefillLink}-${prefillNode}`}
          rule={null}
          session={session}
          labels={labels}
          names={names}
          prefillLink={prefillLink}
          prefillNode={prefillNode}
          onDone={editorDone}
          onClose={() => openRule("")}
        />
      ) : null}
      {current ? (
        <RuleEditor
          key={`${current.id}-${current.revision}`}
          rule={current}
          session={session}
          labels={labels}
          names={names}
          prefillLink=""
          prefillNode=""
          onDone={editorDone}
          onClose={() => openRule("")}
          onStale={reload}
        />
      ) : null}

      <Dialog open={!!preview} title={preview ? `Preview matches · ${preview.rule.name}` : "Preview matches"} size="lg" onClose={() => setPreview(null)}>
        {preview?.error ? <ErrorState error={preview.error} onRetry={() => openPreview(preview.rule)} /> : null}
        {preview && !preview.dry && !preview.error ? <Loading label="Evaluating the rule" /> : null}
        {preview?.dry ? <DryRunResult dry={preview.dry} names={names} /> : null}
      </Dialog>
      <ReviewDialog
        open={!!removing}
        title="Delete rule"
        changes={removing ? [{ label: "Rule", before: removing.name, after: "Deleted" }] : []}
        impact="Open alerts from this rule resolve and its pending approvals are rejected. This cannot be undone."
        confirmLabel="Delete rule"
        danger
        busy={!!busy}
        error={removing && opError ? opError.message : undefined}
        onConfirm={() => removing && void remove(removing)}
        onClose={() => setRemoving(null)}
      />
      <ReviewDialog
        open={pauseAsk}
        title={paused ? "Resume rules" : "Pause rules"}
        changes={[{ label: "Automated actions", before: paused ? "Paused" : "Enabled", after: paused ? "Enabled" : "Paused" }]}
        impact={
          paused
            ? "Enforcing rules act again on their next matching sample, within their cooldowns and budgets."
            : "Every rule keeps evaluating and opening alerts; no server is put into maintenance, drained or told to act while paused."
        }
        confirmLabel={paused ? "Resume rules" : "Pause rules"}
        busy={busy === "pause"}
        error={pauseAsk && opError ? opError.message : undefined}
        onConfirm={() => void togglePause()}
        onClose={() => setPauseAsk(false)}
      />
    </div>
  );
}

/** Latest automation events (triggers, actions, approvals) beside the rules. */
function ActivityCard({ names, rules, nonce }: { names: NodeNames; rules: AutomationRule[]; nonce: number }) {
  const [events, setEvents] = useState<EridianEvent[] | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    ops.audit({ type: "automation." }, undefined, ctl.signal).then(
      (p) => !ctl.signal.aborted && setEvents((p.items ?? []).slice(0, 8)),
      () => !ctl.signal.aborted && setEvents([]),
    );
    return () => ctl.abort();
  }, [nonce]);
  return (
    <Card title="Event log" actions={<Link to={auditListHref({ type: "automation." })}>Audit log</Link>} flush>
      {events === null ? <Loading label="Loading automation events" /> : null}
      {events && !events.length ? <p className="ops-pad muted">No automated activity recorded yet.</p> : null}
      {events?.length ? (
        <EventList
          events={events}
          label="Latest automation events"
          subjectName={(s) => (s.kind === "node" ? names.name(s.id) : s.kind === "automation_rule" ? rules.find((r) => r.id === s.id)?.name : undefined)}
        />
      ) : null}
    </Card>
  );
}

function linkKey(from: string, to: string) {
  return `${from}|${to}`;
}

function RuleEditor({
  rule,
  session,
  labels,
  names,
  prefillLink,
  prefillNode,
  onDone,
  onClose,
  onStale,
}: {
  rule: AutomationRule | null;
  session: Session;
  labels: Labels;
  names: NodeNames;
  prefillLink: string;
  prefillNode: string;
  onDone: (msg: string, openId?: string) => void;
  onClose: () => void;
  onStale?: () => void;
}) {
  const edit = can(session, "cluster.edit");
  const [lf, lt] = prefillLink.split("|");
  // Suggested name for a prefilled rule; node names may arrive after the editor opens.
  const suggested = rule ? "" : lf && lt ? `${names.name(lf)} → ${names.name(lt)} failing` : prefillNode ? `${names.name(prefillNode)} heartbeat` : "";
  const [f, setF] = useState<RuleForm>(() => {
    if (rule) return ruleFormOf(rule);
    const base = emptyRuleForm();
    if (lf && lt) return { ...base, name: suggested, links: [linkKey(lf, lt)] };
    if (prefillNode) return { ...base, condition: "node_heartbeat_overdue", name: suggested, node_ids: [prefillNode] };
    return base;
  });
  const lastSuggested = useRef(suggested);
  useEffect(() => {
    if (suggested === lastSuggested.current) return;
    setF((x) => (x.name === lastSuggested.current ? { ...x, name: suggested } : x));
    lastSuggested.current = suggested;
  }, [suggested]);
  const [touched, setTouched] = useState(false);
  const [busy, setBusy] = useState(false);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [dry, setDry] = useState<DryRun | null>(null);
  const [dryError, setDryError] = useState<ApiError | null>(null);
  const [dryBusy, setDryBusy] = useState(false);
  const [linkFrom, setLinkFrom] = useState("");
  const [linkTo, setLinkTo] = useState("");
  const formId = useId();

  const errors = ruleFormErrors(f);
  const shown = touched ? errors : {};
  const ok = Object.keys(errors).length === 0;
  const link = isLinkCondition(f.condition);
  const set = <K extends keyof RuleForm>(k: K, v: RuleForm[K]) => setF((x) => ({ ...x, [k]: v }));
  const err = (k: string) => shown[k] || (opError?.field === k || opError?.field?.startsWith(`${k}[`) || opError?.field?.startsWith(`scope.${k}`) ? opError.message : undefined);
  const nodeLabel = names.name;
  const scopeSummary = scopeText(ok ? ruleSpecOf(f).scope : {}, labels, names);

  const save = async (e: FormEvent) => {
    e.preventDefault();
    setTouched(true);
    if (!ok || !edit) return;
    setBusy(true);
    setOpError(null);
    try {
      const spec = ruleSpecOf(f);
      const saved = rule ? await ops.updateRule(rule.id, rule.revision, spec) : await ops.createRule(spec);
      onDone(rule ? `Rule “${saved.name}” saved.` : `Rule “${saved.name}” created${saved.mode === "dry_run" ? " in dry run" : ""}.`, saved.id);
    } catch (x) {
      const ae = toApiError(x);
      setOpError(ae);
      if (ae.code === "revision_mismatch") onStale?.();
    } finally {
      setBusy(false);
    }
  };
  const runDry = useCallback(async () => {
    setTouched(true);
    if (!ok) return;
    setDryBusy(true);
    setDryError(null);
    try {
      setDry(await ops.dryRun(ruleSpecOf(f)));
    } catch (x) {
      setDryError(toApiError(x));
    } finally {
      setDryBusy(false);
    }
  }, [f, ok]);
  const runStored = async () => {
    if (!rule) return;
    setDryBusy(true);
    setDryError(null);
    try {
      setDry(await ops.dryRunRule(rule.id));
    } catch (x) {
      setDryError(toApiError(x));
    } finally {
      setDryBusy(false);
    }
  };
  const remove = async () => {
    if (!rule) return;
    setBusy(true);
    setOpError(null);
    try {
      await ops.deleteRule(rule.id, rule.revision);
      onDone(`Rule “${rule.name}” deleted. Its open alerts were resolved and pending approvals rejected.`);
    } catch (x) {
      const ae = toApiError(x);
      setOpError(ae);
      if (ae.code === "revision_mismatch") onStale?.();
    } finally {
      setBusy(false);
    }
  };
  const addLink = () => {
    if (!linkFrom || !linkTo || linkFrom === linkTo) return;
    const k = linkKey(linkFrom, linkTo);
    if (!f.links.includes(k)) set("links", [...f.links, k]);
    setLinkFrom("");
    setLinkTo("");
  };

  const siteOpts = labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id }));
  const groupOpts = labels.groups.map((g) => ({ value: g.id, label: g.name, hint: g.id }));
  const num = (k: keyof RuleForm, label: string, hint: string, min: number, max: number) => (
    <Field label={label} hint={hint} error={err(k as string)}>
      {(p) => (
        <input {...p} type="number" inputMode="numeric" min={min} max={max} step={1} value={f[k] as string} disabled={!edit} onChange={(e) => set(k, e.target.value as never)} />
      )}
    </Field>
  );

  return (
    <Dialog
      open
      title={rule ? (edit ? `Edit rule · ${rule.name}` : `Rule · ${rule.name}`) : "New automation rule"}
      onClose={onClose}
      size="lg"
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={() => void runDry()} disabled={dryBusy}>
            {dryBusy ? "Evaluating…" : "Preview affected servers"}
          </button>
          {rule ? (
            <button type="button" onClick={() => void runStored()} disabled={dryBusy} title="Uses the saved rule with its live samples, cooldowns and budgets">
              Preview saved rule
            </button>
          ) : null}
          {edit && rule ? (
            <ConfirmButton
              label="Delete rule"
              confirmLabel="Delete this rule"
              message="Open alerts from it resolve and pending approvals are rejected."
              disabled={busy}
              onConfirm={() => void remove()}
            />
          ) : null}
          <button type="button" onClick={onClose} disabled={busy}>
            {edit ? "Cancel" : "Close"}
          </button>
          {edit ? (
            <button type="submit" form={formId} className="primary" disabled={busy}>
              {busy ? "Saving…" : rule ? "Save rule" : "Create rule"}
            </button>
          ) : null}
        </>
      }
    >
      {rule ? (
        <p className="muted small">
          Revision {rule.revision} · updated {when(rule.updated_at)}
          {rule.updated_by ? ` by ${rule.updated_by}` : ""}
        </p>
      ) : null}
      <form id={formId} className="form-grid" onSubmit={save} noValidate aria-describedby="rule-review">
        <Field label="Name" error={err("name")}>
          {(p) => <input {...p} value={f.name} maxLength={128} disabled={!edit} onChange={(e) => set("name", e.target.value)} />}
        </Field>
        <Field label="When" error={err("condition")}>
          {(p) => (
            <select
              {...p}
              value={f.condition}
              disabled={!edit}
              onChange={(e) => {
                const c = e.target.value as RuleForm["condition"];
                setF((x) => ({ ...x, condition: c, links: isLinkCondition(c) ? x.links : [] }));
              }}
            >
              {CONDITIONS.map((c) => (
                <option key={c.value} value={c.value}>
                  {c.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        {f.condition === "link_high_latency" ? num("threshold_ms", "Latency threshold (ms)", "Mean time to headers at or above this.", 1, 60000) : null}
        {f.condition === "node_heartbeat_overdue" ? num("threshold_seconds", "Silence threshold (seconds)", "No heartbeat for at least this long.", 10, 86400) : null}
        <Field label="Then" error={err("action")}>
          {(p) => (
            <select
              {...p}
              value={f.action}
              disabled={!edit}
              onChange={(e) => {
                const a = e.target.value as RuleForm["action"];
                setF((x) => ({ ...x, action: a, require_approval: a === "alert" ? false : x.require_approval, target: isPeerAction(a) ? "to" : x.target }));
              }}
            >
              {ACTIONS.map((a) => (
                <option key={a.value} value={a.value}>
                  {a.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        {link ? (
          <Field
            label="Act on"
            hint={isPeerAction(f.action) ? "This action runs on the receiving server, against the sending peer." : "Which end of the failing link the action applies to."}
            error={err("target")}
          >
            {(p) => (
              <select {...p} value={f.target} disabled={!edit} onChange={(e) => set("target", e.target.value as "from" | "to")}>
                <option value="from" disabled={isPeerAction(f.action)}>
                  Sending server (link source)
                </option>
                <option value="to">Receiving server (measures the link)</option>
              </select>
            )}
          </Field>
        ) : null}
        {f.action === "throttle" ? (
          <Field label="Throttle rate (MB/s)" hint={`Cap on bytes the receiver pulls from the peer (${mbps(THROTTLE_MIN)}–${mbps(THROTTLE_MAX)} MB/s).`} error={err("throttle_bytes_per_second")}>
            {(p) => (
              <input {...p} type="number" inputMode="decimal" min={0.065536} max={10000} step="any" value={f.throttle_mbps} disabled={!edit} onChange={(e) => set("throttle_mbps", e.target.value)} />
            )}
          </Field>
        ) : null}
        {isTimedAction(f.action) ? num("duration_seconds", "Duration (seconds)", "How long the effect lasts on the server (60–86400).", 60, 86400) : null}
        <fieldset className="field form-wide">
          <legend>Scope</legend>
          <p className="field-hint">Leave everything empty to watch the whole fleet. A server is in scope when listed, in a listed site or in a listed group.</p>
          <div className="form-grid">
            <div className="field">
              <label htmlFor="rule-sites">Sites</label>
              {edit ? <MultiPick id="rule-sites" label="sites" values={f.site_ids} options={siteOpts} onChange={(v) => set("site_ids", v)} placeholder="Search sites" /> : <p>{f.site_ids.map(labels.siteName).join(", ") || "—"}</p>}
            </div>
            <div className="field">
              <label htmlFor="rule-groups">Groups</label>
              {edit ? <MultiPick id="rule-groups" label="groups" values={f.group_ids} options={groupOpts} onChange={(v) => set("group_ids", v)} placeholder="Search groups" /> : <p>{f.group_ids.map(labels.groupName).join(", ") || "—"}</p>}
            </div>
            <div className="field">
              <label htmlFor="rule-nodes">Servers</label>
              {edit ? <MultiPick id="rule-nodes" label="servers" values={f.node_ids} options={names.options} onChange={(v) => set("node_ids", v)} placeholder="Search servers" max={256} /> : <p>{f.node_ids.map((id) => nodeLabel(id)).join(", ") || "—"}</p>}
            </div>
          </div>
          {link ? (
            <div className="stack">
              <p className="label-like" id="rule-links-label">
                Specific directional links
              </p>
              {f.links.length ? (
                <ul className="chips chips-edit" aria-labelledby="rule-links-label">
                  {f.links.map((k) => {
                    const [a, b] = k.split("|");
                    const text = `${nodeLabel(a)} → ${nodeLabel(b)}`;
                    return (
                      <li key={k}>
                        <Link to={linkHref(a ?? "", b ?? "")}>{text}</Link>
                        {edit ? (
                          <button type="button" className="chip-x" aria-label={`Remove link ${text}`} onClick={() => set("links", f.links.filter((x) => x !== k))}>
                            ×
                          </button>
                        ) : null}
                      </li>
                    );
                  })}
                </ul>
              ) : (
                <p className="muted small">None — every link touching a server in scope.</p>
              )}
              {edit ? (
                <div className="form-row">
                  <div className="field">
                    <label htmlFor="rule-link-from">From server</label>
                    <Combobox id="rule-link-from" value={linkFrom} options={names.options} onChange={setLinkFrom} placeholder="Sending server" />
                  </div>
                  <div className="field">
                    <label htmlFor="rule-link-to">To server</label>
                    <Combobox id="rule-link-to" value={linkTo} options={names.options.filter((o) => o.value !== linkFrom)} onChange={setLinkTo} placeholder="Receiving server" />
                  </div>
                  <button type="button" onClick={addLink} disabled={!linkFrom || !linkTo || linkFrom === linkTo}>
                    Add link
                  </button>
                </div>
              ) : null}
              {err("links") ? <p className="field-error">{err("links")}</p> : null}
            </div>
          ) : null}
        </fieldset>
        {num("consecutive", "Consecutive samples", "Samples the condition must hold before acting (1–60).", 1, 60)}
        {num("recovery", "Recovery samples", "Clear samples before the alert resolves (1–60).", 1, 60)}
        {num("cooldown_seconds", "Cooldown (seconds)", "Least time between two actions on one server.", 5, 86400)}
        {num("budget", "Budget per server", "Actions on one server until it recovers (1–20).", 1, 20)}
        {num("max_actions_per_hour", "Actions per hour", "Across every server this rule acts on (1–1000).", 1, 1000)}
        <Field label="Notify" error={err("delivery")}>
          {(p) => (
            <select {...p} value={f.delivery} disabled={!edit} onChange={(e) => set("delivery", e.target.value as Delivery)}>
              {DELIVERIES.map((d) => (
                <option key={d.value} value={d.value}>
                  {d.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Mode" hint="Dry run records what the rule would do without acting or notifying." error={err("mode")}>
          {(p) => (
            <select {...p} value={f.mode} disabled={!edit} onChange={(e) => set("mode", e.target.value as RuleForm["mode"])}>
              <option value="dry_run">Dry run (record only)</option>
              <option value="enforce">Enforce (act)</option>
            </select>
          )}
        </Field>
        <div className="field">
          <span className="label-like">Options</span>
          <label className="check">
            <input type="checkbox" checked={f.enabled} disabled={!edit} onChange={(e) => set("enabled", e.target.checked)} />
            Enabled
          </label>
          <label className="check">
            <input
              type="checkbox"
              checked={f.require_approval}
              disabled={!edit || f.action === "alert"}
              aria-describedby="rule-approval-hint"
              onChange={(e) => set("require_approval", e.target.checked)}
            />
            Require approval before acting
          </label>
          <p id="rule-approval-hint" className="field-hint">
            {f.action === "alert" ? "Applies to every action except alert." : "Each action waits in Approvals; the alert still opens at once."}
          </p>
          {err("require_approval") ? <p className="field-error">{err("require_approval")}</p> : null}
        </div>
        <p id="rule-review" className="form-wide notice" role="status">
          {ok ? ruleSummary(ruleSpecOf(f), scopeSummary) : "Fix the highlighted fields to review the rule."}
          {ok && f.mode === "enforce" && f.action !== "alert" && !f.require_approval ? (
            <strong className="bad-text"> Acts on servers without asking.</strong>
          ) : null}
        </p>
        <InlineError error={opError} />
        {opError?.code === "revision_mismatch" ? <p className="muted small">Someone else changed this rule; the editor reloaded the latest version.</p> : null}
      </form>
      {dryError ? <ErrorState error={dryError} /> : null}
      {dry ? <DryRunResult dry={dry} names={names} /> : null}
    </Dialog>
  );
}

function DryRunResult({ dry, names }: { dry: DryRun; names: NodeNames }) {
  const ref = useRef<HTMLHeadingElement>(null);
  useEffect(() => ref.current?.focus(), [dry]);
  const acting = dry.matches.filter((m) => m.outcome === "would_act" || m.outcome === "needs_approval").length;
  return (
    <section className="stack dry-run" aria-labelledby="dry-run-h">
      <h4 id="dry-run-h" tabIndex={-1} ref={ref}>
        Dry run result {dry.rule_id ? "(saved rule)" : "(draft)"} · {when(dry.evaluated_at)}
      </h4>
      <p className="muted small">Evaluated against the current fleet state. Nothing was changed and nobody was notified.</p>
      <dl className="stats">
        <div>
          <dt>In scope</dt>
          <dd>{dry.candidates}</dd>
        </div>
        <div>
          <dt>Matching now</dt>
          <dd>{dry.matches.length}</dd>
        </div>
        <div>
          <dt>Would act</dt>
          <dd>{acting}</dd>
        </div>
        <div>
          <dt>Actions left this hour</dt>
          <dd>{dry.actions_left_this_hour}</dd>
        </div>
      </dl>
      {dry.truncated ? <p className="badge badge-warn">Only the first {dry.matches.length} matches are listed.</p> : null}
      {dry.matches.length ? (
        <div className="table-wrap">
          <table className="table">
            <caption className="visually-hidden">Matching targets</caption>
            <thead>
              <tr>
                <th scope="col">Server acted on</th>
                <th scope="col">Link</th>
                <th scope="col">Observed</th>
                <th scope="col">Outcome</th>
              </tr>
            </thead>
            <tbody>
              {dry.matches.map((m, i) => (
                <tr key={`${m.node_id}-${m.from_node_id ?? ""}-${m.to_node_id ?? ""}-${i}`}>
                  <td>
                    <Link to={nodePath(m.node_id)}>{names.name(m.node_id)}</Link>
                  </td>
                  <td>
                    {m.from_node_id && m.to_node_id ? (
                      <Link to={linkHref(m.from_node_id, m.to_node_id)}>
                        {names.name(m.from_node_id)} → {names.name(m.to_node_id)}
                      </Link>
                    ) : (
                      "—"
                    )}
                  </td>
                  <td className="break small">{m.detail}</td>
                  <td>
                    <Badge tone={OUTCOMES[m.outcome]?.tone ?? "muted"}>{OUTCOMES[m.outcome]?.label ?? m.outcome}</Badge>
                    {m.samples ? <span className="muted small"> · {m.samples} samples</span> : null}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <Empty title="Nothing matches right now">The rule would not act at this moment.</Empty>
      )}
    </section>
  );
}

// ---- approvals ----

function ApprovalsView({ session, names }: { session: Session; names: NodeNames }) {
  const edit = can(session, "cluster.edit");
  const [state, setState] = useState<ApprovalState | "">("pending");
  const paged = usePaged<Approval, Page<Approval>>((before, signal) => ops.approvals(state, before, signal), [state]);
  const [busy, setBusy] = useState("");
  // New requests arrive while the page is open; keep the first page fresh.
  usePoll(() => paged.reload(true), 15_000, !paged.cursor && !busy);
  const [notes, setNotes] = useState<Record<string, string>>({});
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");
  const [rules, setRules] = useState<AutomationRule[]>([]);
  useEffect(() => {
    const ctl = new AbortController();
    ops.rules(ctl.signal).then((r) => !ctl.signal.aborted && setRules(r), () => undefined);
    return () => ctl.abort();
  }, []);
  const ruleName = (id: string) => rules.find((r) => r.id === id)?.name ?? id;

  const decide = async (a: Approval, approve: boolean) => {
    setBusy(a.id);
    setOpError(null);
    setNotice("");
    try {
      const out = await ops.decide(a.id, approve, (notes[a.id] ?? "").trim());
      setNotice(approve ? `Approved: ${a.action} on ${names.name(a.node_id)}${out.job_id ? " (job queued)" : ""}.` : `Rejected: ${a.action} on ${names.name(a.node_id)}.`);
      paged.reload(true);
    } catch (e) {
      setOpError(toApiError(e));
      paged.reload(true);
    } finally {
      setBusy("");
    }
  };

  return (
    <div className="stack wide">
      <Card title="Approvals" titleId="area-approvals">
        <p className="muted ops-summary">Actions from rules that require approval wait here until approved, rejected or expired.</p>
        <div className="filters" role="search" aria-label="Filter approvals">
          <Field label="State">
            {(p) => (
              <select {...p} value={state} onChange={(e) => setState(e.target.value as ApprovalState | "")}>
                {APPROVAL_STATES.map((s) => (
                  <option key={s.value} value={s.value}>
                    {s.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
        </div>
        <Notice text={notice} />
        <InlineError error={opError} />
        {paged.error ? <ErrorState error={paged.error} onRetry={() => paged.reload()} /> : null}
        {paged.loading ? <Loading label="Loading approvals" /> : null}
        {!paged.loading && !paged.error && !paged.items.length ? <Empty title={state === "pending" ? "Nothing waiting for approval" : "No approvals"} /> : null}
        {paged.items.length ? (
          <ul className="jobs" aria-label="Approvals">
            {paged.items.map((a) => (
              <li key={a.id} className="job">
                <div className="row-between">
                  <p>
                    <strong>
                      {approvalHead(a, names.name)}
                    </strong>{" "}
                    <Badge tone={approvalTone(a.state)}>{a.state}</Badge>
                  </p>
                  <span className="muted small">
                    requested {when(a.requested_at)}
                    {a.state === "pending" ? ` · expires ${when(a.expires_at)}` : ""}
                  </span>
                </div>
                <p className="small">{a.reason}</p>
                <p className="small muted">
                  Rule <Link to={`${AUTOMATION}?rule=${encodeURIComponent(a.rule_id)}#rules`}>{ruleName(a.rule_id)}</Link>
                  {a.alert_id ? (
                    <>
                      {" · "}
                      <Link to={alertsHref({ alert: a.alert_id, state: "" })}>alert</Link>
                    </>
                  ) : null}
                  {a.job_id ? (
                    <>
                      {" · "}
                      <Link to={jobsHref({ job: a.job_id })}>action job</Link>
                    </>
                  ) : null}
                  {a.decided_by ? ` · decided by ${a.decided_by} ${when(a.decided_at)}` : ""}
                  {a.note ? ` · “${a.note}”` : ""}
                </p>
                {a.state === "pending" && edit ? (
                  <div className="form-row">
                    <div className="field">
                      <label htmlFor={`note-${a.id}`}>Note (optional, audited)</label>
                      <input id={`note-${a.id}`} maxLength={256} value={notes[a.id] ?? ""} onChange={(e) => setNotes((n) => ({ ...n, [a.id]: e.target.value }))} />
                    </div>
                    <button type="button" className="primary" disabled={!!busy} onClick={() => void decide(a, true)} aria-label={`Approve ${a.action} on ${names.name(a.node_id)}${a.peer_node_id ? ` from ${names.name(a.peer_node_id)}` : ""}`}>
                      Approve
                    </button>
                    <button type="button" className="danger" disabled={!!busy} onClick={() => void decide(a, false)} aria-label={`Reject ${a.action} on ${names.name(a.node_id)}${a.peer_node_id ? ` from ${names.name(a.peer_node_id)}` : ""}`}>
                      Reject
                    </button>
                  </div>
                ) : null}
              </li>
            ))}
          </ul>
        ) : null}
        <MoreButton paged={paged} label="approvals" />
      </Card>
    </div>
  );
}

// ---- settings ----

function SettingsView({ session }: { session: Session }) {
  const edit = can(session, "cluster.edit");
  const [cur, setCur] = useState<OpsSettings | null>(null);
  const [f, setF] = useState<OpsSettings | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState("");
  const [nonce, setNonce] = useState(0);
  const [testJob, setTestJob] = useState("");
  useEffect(() => {
    const ctl = new AbortController();
    ops.settings(ctl.signal).then(
      (s) => {
        if (ctl.signal.aborted) return;
        setCur(s);
        setF(s);
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [nonce]);
  const dirty = useMemo(() => !!cur && !!f && JSON.stringify(cur) !== JSON.stringify(f), [cur, f]);

  if (error) return <ErrorState error={error} onRetry={() => setNonce((n) => n + 1)} />;
  if (!f || !cur) return <Loading label="Loading settings" />;
  const set = (patch: Partial<OpsSettings>) => setF((x) => (x ? { ...x, ...patch } : x));
  const setHb = (patch: Partial<OpsSettings["heartbeat"]>) => setF((x) => (x ? { ...x, heartbeat: { ...x.heartbeat, ...patch } } : x));
  const intIn = (v: number, lo: number, hi: number) => Number.isInteger(v) && v >= lo && v <= hi;
  const errs: Record<string, string> = {};
  if (!intIn(f.heartbeat.overdue_seconds, 10, 3600)) errs.overdue = "From 10 to 3600 seconds.";
  if (!intIn(f.max_actions_per_hour, 1, 1000)) errs.actions = "From 1 to 1000.";
  if (!intIn(f.max_emails_per_hour, 1, 10000)) errs.emails = "From 1 to 10000.";
  if (!intIn(f.approval_ttl_seconds, 300, 604800)) errs.ttl = "From 300 seconds (5 min) to 604800 (7 days).";
  const valid = Object.keys(errs).length === 0;
  const fieldErr = (k: string, server: string) => errs[k] ?? (opError?.field === server ? opError.message : undefined);

  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (!valid || !edit) return;
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      const s = await ops.putSettings(f);
      setCur(s);
      setF(s);
      setNotice("Settings saved.");
    } catch (x) {
      const ae = toApiError(x);
      setOpError(ae);
      if (ae.code === "revision_mismatch") setNonce((n) => n + 1);
    } finally {
      setBusy(false);
    }
  };
  const test = async () => {
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      const j = await ops.testEmail();
      setTestJob(j.id);
      setNotice("Test email queued to your address.");
    } catch (x) {
      setOpError(toApiError(x));
    } finally {
      setBusy(false);
    }
  };
  const numInput = (v: number, onChange: (n: number) => void, lo: number, hi: number) => (p: { id: string; "aria-describedby"?: string; "aria-invalid"?: boolean }) => (
    <input {...p} type="number" inputMode="numeric" min={lo} max={hi} step={1} value={Number.isNaN(v) ? "" : v} disabled={!edit} onChange={(e) => onChange(e.target.value === "" ? NaN : Number(e.target.value))} />
  );

  return (
    <div className="stack wide">
      <Card
        title="Alert and automation settings"
        titleId="area-settings"
        meta={cur.revision ? `revision ${cur.revision} · updated ${when(cur.updated_at)}${cur.updated_by ? ` by ${cur.updated_by}` : ""}` : "built-in defaults"}
      >
        <form className="form-grid" onSubmit={save} noValidate>
          <fieldset className="field form-wide">
            <legend>Automation</legend>
            <label className="check">
              <input type="checkbox" checked={f.automation_paused} disabled={!edit} onChange={(e) => set({ automation_paused: e.target.checked })} />
              Pause every automated action
            </label>
            <p className="field-hint">Rules keep evaluating and opening alerts; no server is put into maintenance or drained while paused.</p>
            {f.automation_paused ? <p className="badge badge-warn">Automation is paused cluster-wide.</p> : null}
          </fieldset>
          <Field label="Automated actions per hour (all rules)" error={fieldErr("actions", "max_actions_per_hour")}>
            {numInput(f.max_actions_per_hour, (n) => set({ max_actions_per_hour: n }), 1, 1000)}
          </Field>
          <Field label="Approval expiry (seconds)" hint={intIn(f.approval_ttl_seconds, 300, 604800) ? `Pending approvals expire after ${duration(f.approval_ttl_seconds)}.` : undefined} error={fieldErr("ttl", "approval_ttl_seconds")}>
            {numInput(f.approval_ttl_seconds, (n) => set({ approval_ttl_seconds: n }), 300, 604800)}
          </Field>
          <fieldset className="field form-wide">
            <legend>Heartbeat alerts</legend>
            <p className="field-hint">An approved server that stops sending heartbeats opens one alert, resolved when heartbeats resume.</p>
            <label className="check">
              <input type="checkbox" checked={f.heartbeat.enabled} disabled={!edit} onChange={(e) => setHb({ enabled: e.target.checked })} />
              Alert on overdue heartbeats
            </label>
            <label className="check">
              <input type="checkbox" checked={f.heartbeat.include_maintenance} disabled={!edit || !f.heartbeat.enabled} onChange={(e) => setHb({ include_maintenance: e.target.checked })} />
              Include servers in maintenance
            </label>
          </fieldset>
          <Field label="Overdue after (seconds)" error={fieldErr("overdue", "heartbeat.overdue_seconds")}>
            {numInput(f.heartbeat.overdue_seconds, (n) => setHb({ overdue_seconds: n }), 10, 3600)}
          </Field>
          <Field label="Heartbeat alert notification" error={opError?.field === "heartbeat.delivery" ? opError.message : undefined}>
            {(p) => (
              <select {...p} value={f.heartbeat.delivery} disabled={!edit || !f.heartbeat.enabled} onChange={(e) => setHb({ delivery: e.target.value as Delivery })}>
                {DELIVERIES.map((d) => (
                  <option key={d.value} value={d.value}>
                    {d.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
          <fieldset className="field form-wide">
            <legend>Email</legend>
            <p className={cur.email_configured ? "ok-text small" : "muted small"}>
              {cur.email_configured ? "Email is set up on the controller. " : "Email is off: notifications stay in the console inbox. "}
              <Link to="/settings/smtp">{cur.email_configured ? "Change it or send a test email in Settings › Email (SMTP)" : "Set it up in Settings › Email (SMTP)"}</Link>
              {cur.email_configured ? "." : " (applies at once, no restart)."}
            </p>
          </fieldset>
          <Field label="Emails per hour" hint="Beyond this, notifications stay in-app only." error={fieldErr("emails", "max_emails_per_hour")}>
            {numInput(f.max_emails_per_hour, (n) => set({ max_emails_per_hour: n }), 1, 10000)}
          </Field>
          <Notice text={notice} />
          <InlineError error={opError} />
          {edit ? (
            <div className="form-actions">
              <button type="submit" className="primary" disabled={busy || !dirty || !valid}>
                {busy ? "Saving…" : "Save settings"}
              </button>
              <button type="button" disabled={busy || !dirty} onClick={() => setF(cur)}>
                Discard changes
              </button>
              <button type="button" disabled={busy || !cur.email_configured} onClick={() => void test()} title={cur.email_configured ? undefined : "SMTP is not configured"}>
                Send test email
              </button>
              {testJob ? <Link to={jobsHref({ job: testJob })}>View test email job</Link> : null}
            </div>
          ) : (
            <p className="muted small form-wide">Changing these settings needs the cluster edit permission.</p>
          )}
        </form>
      </Card>
    </div>
  );
}
