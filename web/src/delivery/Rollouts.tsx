// Rollouts (card 28 API, card 29 console): edit a service through a
// draft, preview every validation problem and per-server change, release
// it in stages with per-node apply acknowledgments, pause, advance or roll
// back, and reconcile drift.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { can } from "../access";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, Loading } from "../components/States";
import { linkHandler, navigate } from "../router";
import { ConfirmButton, nodePath, usePoll, when, type Labels } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import {
  delivery,
  neverRolledOut,
  rolloutActive,
  targetStateText,
  type DisconnectedPolicy,
  type RolloutAction,
  type RolloutPlan,
  type RolloutStage,
  type RolloutStrategy,
  type ServiceDraft,
  type ServiceDrift,
  type ServicePreview,
  type ServiceRollout,
} from "./api";
import type { DeliveryData } from "./DeliveryPage";
import { ServiceForm, useEdges } from "./ServiceForm";
import { fromRequest, neverServes, rolloutsHref, toRequest } from "./serviceModel";
import { MultiPick } from "./MultiPick";
import { failureStatement, firstStageNote, nextAction, planPresets, planPresetText, planSummary, stageCuts, stageFact, toleranceUsed, type PlanPreset } from "./rolloutPlan";
import { StageLine } from "./StageLine";
import { fieldAt, protectionName, unprotectFields } from "./edge/model";
import { UnprotectDialog } from "./edge/UnprotectDialog";
import { plainSiteError } from "./site/errors";
import { isSite, modeSwitch, siteProblemText } from "./site/model";
import { ModeSwitchDialog } from "./site/ModeSwitchDialog";
import { useDnsProviders } from "./ZoneDns";
import "./edge/edge.css";

const stateTone: Record<ServiceRollout["state"], string> = { running: "good", paused: "warn", completed: "muted", rolled_back: "warn", superseded: "muted" };
const stateText: Record<ServiceRollout["state"], string> = {
  running: "Running",
  paused: "Paused",
  completed: "Completed",
  rolled_back: "Rolled back",
  superseded: "Superseded",
};

export function RolloutsView({ session, labels, data, draftId, serviceId }: { session: Session; labels: Labels; data: DeliveryData; draftId: string; serviceId: string }) {
  const edit = can(session, "service.edit");
  const [drafts, setDrafts] = useState<ServiceDraft[]>([]);
  const [error, setError] = useState<ApiError | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  useEffect(() => {
    const ctl = new AbortController();
    delivery.drafts(undefined, ctl.signal).then(
      (d) => {
        if (ctl.signal.aborted) return;
        setDrafts(d.sort((a, b) => b.updated_at.localeCompare(a.updated_at)));
        setError(null);
        setLoaded(true);
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        setError(toApiError(e));
        setLoaded(true);
      },
    );
    return () => ctl.abort();
  }, [nonce]);
  const draft = drafts.find((d) => d.id === draftId);
  const svcName = (id: string) => data.services.find((s) => s.id === id)?.name ?? "new service";
  return (
    <div className="stack wide">
      <h2 id="area-rollouts" tabIndex={-1}>
        Rollouts
      </h2>
      <p className="muted">
        Every change to a published service is a draft: preview what it does to each server, then release it in stages. Servers not yet
        released keep the previous revision; rollback restores it everywhere at once.
      </p>
      <InlineError error={error} />
      <section className="panel stack wide" aria-labelledby="drafts-h">
        <h3 id="drafts-h">
          Drafts <span className="muted small">({drafts.length})</span>
        </h3>
        {!loaded ? <Loading label="Loading drafts" /> : null}
        {loaded && drafts.length === 0 ? <Empty title="No drafts">Use Edit service on a service to start one.</Empty> : null}
        {drafts.length ? (
          <ul className="service-list">
            {drafts.map((d) => {
              const href = rolloutsHref(d.id);
              return (
                <li key={d.id} className="service-row">
                  <div className="service-main">
                    <div>
                      <strong>{d.spec.name || svcName(d.service_id)}</strong>{" "}
                      <span className="muted small">
                        {d.base_revision ? `based on revision ${d.base_revision}` : "new service"} · updated {when(d.updated_at)}
                      </span>
                    </div>
                    <div className="actions">
                      <a className={`button${d.id === draftId ? " primary" : ""}`} href={href} onClick={linkHandler(href)} aria-current={d.id === draftId ? "true" : undefined}>
                        {d.id === draftId ? "Open" : "Open draft"}
                      </a>
                    </div>
                  </div>
                </li>
              );
            })}
          </ul>
        ) : null}
      </section>
      {draftId && loaded && !draft ? <Empty title="Draft not found">It was rolled out or discarded.</Empty> : null}
      {draft ? (
        <DraftPanel
          key={draft.id}
          draft={draft}
          labels={labels}
          data={data}
          edit={!!edit}
          onChanged={(d) => {
            setDrafts((ds) => ds.map((x) => (x.id === d.id ? d : x)));
          }}
          onGone={(serviceId) => {
            reload();
            data.reload();
            navigate(serviceId ? `/delivery?service=${encodeURIComponent(serviceId)}#rollouts` : "/delivery#rollouts");
          }}
        />
      ) : null}
      <ServiceRollouts labels={labels} data={data} edit={!!edit} focus={serviceId} nonce={nonce} />
    </div>
  );
}

function DraftPanel({
  draft,
  labels,
  data,
  edit,
  onChanged,
  onGone,
}: {
  draft: ServiceDraft;
  labels: Labels;
  data: DeliveryData;
  edit: boolean;
  onChanged: (d: ServiceDraft) => void;
  onGone: (serviceId?: string) => void;
}) {
  const edges = useEdges();
  const [d, setD] = useState(draft);
  // The spec as it was loaded into the form: fields in it that this controller does not know pass through on every save (delivery.updateDraft).
  const loaded = useRef(draft.spec);
  const [pv, setPv] = useState<ServicePreview | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  // A rollout that removes protection waits for a confirmation that names what becomes public (v47 section 13.3).
  const [unprotect, setUnprotect] = useState<{ fields: string[]; strategy: RolloutStrategy } | null>(null);
  // A rollout that changes the delivery mode of a live service waits for a confirmation that says what the switch does (v51 section 10).
  const [modeAsk, setModeAsk] = useState<RolloutStrategy | null>(null);
  const dnsProviders = useDnsProviders();
  // Reset the form only when the draft is replaced or rebased, not on each save.
  const initial = useMemo(() => fromRequest(d.spec), [d.id, d.base_revision]);
  const loadPreview = useCallback(async (id: string) => {
    try {
      setPv(await delivery.preview(id));
    } catch (e) {
      setError(toApiError(e));
    }
  }, []);
  useEffect(() => void loadPreview(d.id), [d.id, d.revision, loadPreview]);
  const act = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(plainSiteError(toApiError(e), { ...names, domains: d.spec.domains, site: isSite(d.spec) }));
    } finally {
      setBusy(false);
    }
  };
  const current = data.services.find((s) => s.id === d.service_id);
  // Zones and services this user may see, by name, for refusals that point at one.
  const names = useMemo(
    () => ({ zone: (id: string) => data.zones.find((z) => z.id === id)?.hostname, service: (id: string) => data.services.find((s) => s.id === id)?.name }),
    [data.zones, data.services],
  );
  // The preview with the contract's site-mode errors in plain words (v51), for the fields, the problem list and the switch confirmation.
  const plainPv = useMemo(
    () => (pv ? { ...pv, problems: pv.problems.map((p) => ({ ...p, message: siteProblemText(p, { ...names, domains: d.spec.domains, site: isSite(d.spec) }) })) } : null),
    [pv, names, d.spec],
  );
  const sw = modeSwitch(current, d.spec, {
    provider: (id) => dnsProviders.providers?.find((p) => p.id === id)?.name ?? id,
    zones: current ? data.zones.filter((z) => z.service_id === current.id).map((z) => z.hostname) : [],
  });
  const start = (strategy: RolloutStrategy, allow: boolean, modeOk = false) =>
    act(async () => {
      if (sw && !modeOk) {
        setModeAsk(strategy);
        return;
      }
      // What the preview says this draft removes. The server has the last word: it refuses such a rollout without the flag.
      const removed = [
        ...(pv?.protection?.removed ?? []),
        ...(pv?.problems.some((p) => p.details?.["reason"] === "unprotect" && fieldAt(p.field, "path_prefix")) ? ["path_prefix"] : []),
      ];
      if (!allow && removed.length) {
        setModeAsk(null);
        setUnprotect({ fields: removed, strategy });
        return;
      }
      try {
        const ro = await delivery.startRollout(d, strategy, allow);
        setUnprotect(null);
        setModeAsk(null);
        onGone(ro.service_id);
      } catch (e) {
        const lost = allow ? null : unprotectFields(toApiError(e));
        if (!lost) throw e;
        setModeAsk(null);
        setUnprotect({ fields: lost, strategy });
      }
    });
  return (
    <section className="panel stack wide" aria-labelledby="draft-h">
      <h3 id="draft-h">
        Draft · {d.spec.name || "new service"} <span className="muted small">draft revision {d.revision}</span>
      </h3>
      {edit ? (
        <ServiceForm
          idPrefix="draft"
          live={current}
          names={names}
          labels={labels}
          certificates={data.certificates}
          edges={edges.nodes}
          initial={initial}
          submitLabel="Save draft"
          busyLabel="Saving…"
          problems={plainPv?.problems ?? []}
          onSubmit={async (f) => {
            const nd = await delivery.updateDraft(d, toRequest(f), loaded.current);
            setD(nd);
            onChanged(nd);
          }}
          extraActions={
            <ConfirmButton
              label="Discard draft"
              message="Discard this draft? The service is not changed."
              disabled={busy}
              onConfirm={() =>
                act(async () => {
                  await delivery.deleteDraft(d);
                  onGone();
                })
              }
            />
          }
        />
      ) : null}
      {plainPv ? <Preview pv={plainPv} labels={labels} /> : <Loading label="Validating draft" />}
      {pv?.stale && current && edit ? (
        <div className="notice">
          The service changed since this draft (revision {pv.base_revision} → {pv.current_revision}).{" "}
          <button
            type="button"
            disabled={busy}
            onClick={() =>
              act(async () => {
                const nd = await delivery.rebaseDraft(d, current.revision);
                setD(nd);
                onChanged(nd);
              })
            }
          >
            Rebase onto revision {current.revision}
          </button>
        </div>
      ) : null}
      {edit && pv ? (
        <StrategyForm
          draft={d}
          // A draft that adds protection starts with "all at once": remount when that changes.
          key={pv.protection?.added?.length ? "protect" : "plain"}
          protect={!!pv.protection?.added?.length}
          disabled={busy || !pv.valid || !!pv.stale}
          labels={labels}
          after={Object.fromEntries(pv.targets.map((t) => [t.node_id, t.after ?? ""]))}
          // Edges meant to serve only: a lookup in a targeted site or an excluded server never receives the service.
          targets={pv.targets.filter((t) => !neverServes(t.after)).map((t) => ({ value: t.node_id, label: t.name, hint: labels.siteName(t.site_id) }))}
          onStart={(strategy) => void start(strategy, false)}
        />
      ) : null}
      <InlineError error={error ?? edges.error} />
      <UnprotectDialog
        fields={unprotect?.fields ?? null}
        service={d.spec.name || "this service"}
        action="Start rollout"
        busy={busy}
        error={unprotect && error ? error.message : undefined}
        onConfirm={() => unprotect && void start(unprotect.strategy, true, true)}
        onClose={() => {
          if (!busy) setUnprotect(null);
        }}
      />
      <ModeSwitchDialog
        open={!!modeAsk}
        sw={sw}
        current={current}
        next={d.spec}
        pv={plainPv}
        busy={busy}
        error={modeAsk && error ? error.message : undefined}
        onConfirm={() => modeAsk && void start(modeAsk, false, true)}
        onClose={() => {
          if (!busy) setModeAsk(null);
        }}
      />
    </section>
  );
}

const changeTone: Record<string, string> = { add: "good", remove: "bad", update: "warn", unchanged: "muted", none: "muted" };

function Preview({ pv, labels }: { pv: ServicePreview; labels: Labels }) {
  const [all, setAll] = useState(false);
  const shown = all ? pv.targets : pv.targets.slice(0, 50);
  return (
    <div className="stack" aria-live="polite">
      <h4>
        Preview{" "}
        {pv.valid ? <span className="badge badge-good">valid</span> : <span className="badge badge-bad">{pv.problems.filter((p) => p.severity === "error").length} problem(s)</span>}
      </h4>
      <p className="small">
        Changes: {pv.changes.length ? pv.changes.join(", ") : "none"} · {pv.summary.add} added · {pv.summary.update} updated · {pv.summary.remove} removed ·{" "}
        {pv.summary.unchanged} unchanged · {pv.summary.serving_after} serving after
      </p>
      {pv.protection?.added?.length ? (
        <p className="eg-fixed" role="note">
          Adds protection: {pv.protection.added.map((f) => protectionName[f] ?? f).join(", ")}. <strong>A new protection is complete only when the rollout is complete.</strong> Servers of
          later stages keep serving without it until their stage is released.
        </p>
      ) : null}
      {pv.protection?.removed?.length ? (
        <p className="eg-fixed" role="note">
          Removes protection: {pv.protection.removed.map((f) => protectionName[f] ?? f).join(", ")}. Starting the rollout asks you to confirm what becomes public.
        </p>
      ) : null}
      {pv.problems.length ? (
        <ul className="checks">
          {pv.problems.map((p, i) => (
            <li key={i}>
              <span className={`badge badge-${p.severity === "error" ? "bad" : "warn"}`}>{p.severity}</span> {p.field ? <code>{p.field}</code> : null} {p.message}
            </li>
          ))}
        </ul>
      ) : null}
      {pv.targets.length ? (
        <div className="table-wrap">
          <table className="table">
            <caption className="muted small">
              Servers selected before or after ({pv.targets.length}){shown.length < pv.targets.length ? `, first ${shown.length} shown` : ""}
            </caption>
            <thead>
              <tr>
                <th scope="col">Server</th>
                <th scope="col">Site</th>
                <th scope="col">Before</th>
                <th scope="col">After</th>
                <th scope="col">Change</th>
              </tr>
            </thead>
            <tbody>
              {shown.map((t) => (
                <tr key={t.node_id}>
                  <td>
                    <a href={nodePath(t.node_id)} onClick={linkHandler(nodePath(t.node_id))}>
                      {t.name}
                    </a>
                  </td>
                  <td>{labels.siteName(t.site_id)}</td>
                  <td>{t.before ? (targetStateText[t.before] ?? t.before) : "—"}</td>
                  <td>{t.after ? (targetStateText[t.after] ?? t.after) : "—"}</td>
                  <td>
                    <span className={`badge badge-${changeTone[t.change] ?? "muted"}`}>{t.change}</span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
      {pv.targets.length > 50 ? (
        <button type="button" onClick={() => setAll(!all)}>
          {all ? "Show first 50" : `Show all ${pv.targets.length}`}
        </button>
      ) : null}
    </div>
  );
}

interface StageRow {
  key: number;
  percent: string;
  nodes: string[];
}
let stageKey = 0;

/** Strategy form state -> RolloutStrategy (exported for tests). */
export function strategyOf(stages: { percent: string; nodes: string[] }[], o: { manual: boolean; bake: string; timeout: string; maxFailed: string; disconnected: DisconnectedPolicy }): RolloutStrategy {
  const n = (s: string) => (s.trim() ? Math.trunc(Number(s)) : 0);
  const st: RolloutStage[] = stages.map((s) => ({ percent: n(s.percent), ...(s.nodes.length ? { node_ids: [...s.nodes] } : {}) }));
  return {
    stages: st,
    ...(o.manual ? { manual: true } : {}),
    ...(n(o.bake) ? { bake_seconds: n(o.bake) } : {}),
    ...(n(o.timeout) ? { stage_timeout_seconds: n(o.timeout) } : {}),
    ...(n(o.maxFailed) ? { max_failed_nodes: n(o.maxFailed) } : {}),
    disconnected: o.disconnected,
  };
}

function StrategyForm({
  draft,
  disabled,
  targets,
  after,
  protect,
  onStart,
}: {
  draft: ServiceDraft;
  disabled: boolean;
  labels: Labels;
  targets: { value: string; label: string; hint: string }[];
  /** Each selected server's state after the change (preview), by node ID. */
  after: Record<string, string>;
  /** The draft adds a protection, which is complete only when every stage is released: "all at once" is preselected. */
  protect: boolean;
  onStart: (s: RolloutStrategy) => void;
}) {
  const [preset, setPreset] = useState<PlanPreset>(protect ? "all" : "canary");
  const [stages, setStages] = useState<StageRow[]>(() => planPresets[protect ? "all" : "canary"].map((p) => ({ key: ++stageKey, percent: String(p), nodes: [] })));
  const [manual, setManual] = useState(false);
  const [bake, setBake] = useState("60");
  const [timeout, setTimeoutS] = useState("");
  const [maxFailed, setMaxFailed] = useState("0");
  const [disconnected, setDisconnected] = useState<DisconnectedPolicy>("skip");
  const setStage = (k: number, p: Partial<StageRow>) => setStages((s) => s.map((x) => (x.key === k ? { ...x, ...p } : x)));
  const choosePreset = (p: PlanPreset) => {
    setPreset(p);
    if (p === "custom") return;
    // Keep canary servers by stage position; percentages come from the preset.
    setStages((cur) => planPresets[p].map((pc, i) => ({ key: cur[i]?.key ?? ++stageKey, percent: String(pc), nodes: cur[i]?.nodes ?? [] })));
  };
  const strategy = strategyOf(stages, { manual, bake: manual ? "" : bake, timeout, maxFailed, disconnected });
  const key = JSON.stringify(strategy);
  const [plan, setPlan] = useState<RolloutPlan | null>(null);
  const [planError, setPlanError] = useState<ApiError | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    const t = window.setTimeout(() => {
      delivery.rolloutPlan(draft, JSON.parse(key) as RolloutStrategy, ctl.signal).then(
        (p) => {
          if (ctl.signal.aborted) return;
          setPlan(p);
          setPlanError(null);
        },
        (e: unknown) => {
          if (ctl.signal.aborted) return;
          setPlan(null);
          setPlanError(toApiError(e));
        },
      );
    }, 250);
    return () => {
      ctl.abort();
      window.clearTimeout(t);
    };
  }, [draft.id, draft.revision, key]);
  const cuts = plan ? stageCuts(plan.nodes.map((n) => ({ id: n.node_id, name: n.name || n.node_id, stage: n.stage, named: n.named })), plan.stages.length) : [];
  const max = Math.max(0, Math.trunc(Number(maxFailed) || 0));
  const stageOne = plan ? firstStageNote(plan, after) : "";
  return (
    <form
      className="stack"
      aria-labelledby="strategy-h"
      onSubmit={(e) => {
        e.preventDefault();
        onStart(strategy);
      }}
    >
      <h4 id="strategy-h">Staged rollout</h4>
      <p className="muted small">
        Stages release cumulatively: the first percent of servers (rounded up) plus servers named for the stage, which go first (canaries). The
        last stage must be 100%.
      </p>
      <div className="form-grid">
        <Field label="Plan" hint={protect ? "This draft adds a protection. All at once is chosen, because servers of later stages serve without it until their stage is released." : undefined}>
          {(p) => (
            <select {...p} value={preset} onChange={(e) => choosePreset(e.target.value as PlanPreset)}>
              {(["canary", "two", "all", "custom"] as PlanPreset[]).map((k) => (
                <option key={k} value={k}>
                  {planPresetText[k]}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Release" hint={manual ? "Each stage waits for you to advance it." : "A complete stage advances by itself after the bake time."}>
          {(p) => (
            <select {...p} value={manual ? "manual" : "auto"} onChange={(e) => setManual(e.target.value === "manual")}>
              <option value="auto">Automatic, after bake</option>
              <option value="manual">Manual: advance each stage</option>
            </select>
          )}
        </Field>
        {!manual ? (
          <Field label="Bake time (s)" hint="Wait after a stage completes before the next.">
            {(p) => <input {...p} inputMode="numeric" value={bake} onChange={(e) => setBake(e.target.value)} />}
          </Field>
        ) : null}
        <Field label="Tolerated failed servers" hint="More failures pause the rollout.">
          {(p) => <input {...p} inputMode="numeric" value={maxFailed} onChange={(e) => setMaxFailed(e.target.value)} />}
        </Field>
      </div>
      <ol className="service-list" aria-label="Stages">
        {stages.map((s, i) => (
          <li key={s.key} className="service-row">
            <div className="form-grid">
              {preset === "custom" ? (
                <Field label={`Stage ${i + 1} percent`}>
                  {(p) => <input {...p} inputMode="numeric" value={s.percent} onChange={(e) => setStage(s.key, { percent: e.target.value })} />}
                </Field>
              ) : (
                <div className="field">
                  <span className="rl-label">Stage {i + 1}</span>
                  <strong>{s.percent}% of servers</strong>
                </div>
              )}
              <Field label={`Stage ${i + 1} canary servers`} hint="Optional; released first.">
                {(p) => <MultiPick id={p.id} label={`stage ${i + 1} servers`} values={s.nodes} onChange={(v) => setStage(s.key, { nodes: v })} options={targets} />}
              </Field>
              {preset === "custom" ? (
                <div className="form-actions">
                  <button type="button" disabled={stages.length <= 1} onClick={() => setStages(stages.filter((x) => x.key !== s.key))} aria-label={`Remove stage ${i + 1}`}>
                    Remove stage
                  </button>
                </div>
              ) : null}
            </div>
          </li>
        ))}
      </ol>
      {preset === "custom" ? (
        <div>
          <button type="button" disabled={stages.length >= 10} onClick={() => setStages([...stages, { key: ++stageKey, percent: "100", nodes: [] }])}>
            Add stage
          </button>
        </div>
      ) : null}
      <details className="dl-more-options">
        <summary>Timeout and disconnected servers</summary>
        <div className="form-grid">
          <Field label="Stage timeout (s)" hint="Late servers count as failed. Empty: 900.">
            {(p) => <input {...p} inputMode="numeric" value={timeout} placeholder="900" onChange={(e) => setTimeoutS(e.target.value)} />}
          </Field>
          <Field label="Disconnected servers">
            {(p) => (
              <select {...p} value={disconnected} onChange={(e) => setDisconnected(e.target.value as DisconnectedPolicy)}>
                <option value="skip">Skip (apply on reconnect)</option>
                <option value="wait">Wait (hold the stage)</option>
              </select>
            )}
          </Field>
        </div>
      </details>
      <section className="stack" aria-labelledby="plan-h" aria-live="polite">
        <h4 id="plan-h">Which servers land in each stage</h4>
        <InlineError error={planError} />
        {!plan && !planError ? <Loading label="Planning stages" /> : null}
        {plan ? (
          <>
            <p className="small">{planSummary(plan)}</p>
            <StageLine title="Planned stages" cuts={cuts} percents={plan.stages.map((s) => s.percent)} />
            <p className="rl-note">{failureStatement(max, plan.from_revision, plan.to_revision)}</p>
            {stageOne ? (
              <p className="rl-note tone-warn" role="status">
                {stageOne}
              </p>
            ) : null}
            {plan.blocked ? <p className="rl-note tone-bad">Cannot start yet: {plan.blocked}</p> : null}
            {plan.warnings?.map((w, i) => (
              <p key={i} className="rl-note tone-warn" role="status">
                {w}
              </p>
            ))}
            <p className="muted small">Computed by the controller from the current fleet; the rollout freezes this plan when it starts.</p>
          </>
        ) : null}
      </section>
      <div className="form-actions">
        <button type="submit" className="primary" disabled={disabled || !!planError}>
          Start rollout
        </button>
        {disabled ? <span className="muted small">Fix the problems above (or rebase) first.</span> : planError ? <span className="muted small">Fix the stages first.</span> : null}
      </div>
    </form>
  );
}

function ServiceRollouts({ labels, data, edit, focus, nonce }: { labels: Labels; data: DeliveryData; edit: boolean; focus: string; nonce: number }) {
  const [svc, setSvc] = useState(focus);
  useEffect(() => {
    if (focus) setSvc(focus);
  }, [focus]);
  return (
    <section className="panel stack wide" aria-labelledby="svc-rollout-h">
      <h3 id="svc-rollout-h">Service rollout and drift</h3>
      <Field label="Service">
        {(p) => (
          <Combobox
            id={p.id}
            value={svc}
            onChange={setSvc}
            placeholder="Search services…"
            options={data.services.map((s) => ({ value: s.id, label: s.name, hint: `rev ${s.revision} · ${s.domains.join(", ")}` }))}
          />
        )}
      </Field>
      {/* Remount on reload (e.g. a rollout just started) so the card reads the new rollout. */}
      {svc ? <RolloutCard key={`${svc}:${nonce}`} serviceId={svc} data={data} edit={edit} /> : <p className="muted small">Choose a service to see its latest rollout.</p>}
    </section>
  );
}

export function RolloutCard({ serviceId, data, edit }: { serviceId: string; data: DeliveryData; edit: boolean }) {
  const [resent, setResent] = useState<number | null>(null);
  const edges = useEdges();
  const nodeName = (id: string) => edges.nodes.find((n) => n.node.id === id)?.node.name ?? id;
  const [ro, setRo] = useState<ServiceRollout | null | undefined>(undefined);
  const [drift, setDrift] = useState<ServiceDrift | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [unprotect, setUnprotect] = useState<string[] | null>(null);
  // The service list says which services have a rollout: one that has none is not asked for (the 404 lands in the browser's log).
  const none = neverRolledOut(data.rollouts, serviceId);
  const load = useCallback(async () => {
    try {
      const [r, d] = await Promise.all([none ? null : delivery.rollout(serviceId), delivery.drift(serviceId)]);
      setRo(r);
      setDrift(d);
      setError(null);
    } catch (e) {
      setError(toApiError(e));
    }
  }, [serviceId, none]);
  useEffect(() => void load(), [load]);
  usePoll(() => void load(), 3000, rolloutActive(ro));
  const act = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      await load();
      data.reload();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const name = (id: string) => data.services.find((s) => s.id === serviceId)?.name ?? id;
  // A rollback to a revision without the protection is refused until the user confirms what becomes public (v47).
  const doAction =
    (a: RolloutAction, allow = false) =>
    () =>
      ro &&
      act(async () => {
        try {
          await delivery.rolloutAction(ro, a, allow);
          setUnprotect(null);
        } catch (e) {
          const lost = allow ? null : unprotectFields(toApiError(e));
          if (!lost) throw e;
          setUnprotect(lost);
        }
      });
  if (ro === undefined && !error) return <Loading label="Loading rollout" />;
  const nodes = ro?.nodes ?? [];
  return (
    <div className="stack" aria-live="polite">
      <InlineError error={error} />
      <UnprotectDialog
        fields={unprotect}
        service={name(serviceId)}
        action="Roll back"
        busy={busy}
        error={unprotect && error ? error.message : undefined}
        onConfirm={() => void doAction("rollback", true)()}
        onClose={() => {
          if (!busy) setUnprotect(null);
        }}
      />
      {ro === null ? <p className="muted small">{name(serviceId)} has never been rolled out (it was published directly).</p> : null}
      {ro ? (
        <>
          <div className="service-main">
            <div>
              <strong>
                Revision {ro.from_revision || "new"} → {ro.to_revision}
              </strong>{" "}
              <span className={`badge badge-${stateTone[ro.state]}`}>{stateText[ro.state]}</span>
              {ro.rollback_revision ? <span className="muted small"> · restored as revision {ro.rollback_revision}</span> : null}
              <div className="muted small">
                Stage {ro.stage + 1} of {ro.strategy.stages?.length ?? 1}
                {ro.strategy.manual ? " · manual" : ` · bake ${ro.strategy.bake_seconds ?? 0}s`} · started {when(ro.created_at)}
                {ro.message ? ` · ${ro.message}` : ""}
              </div>
              <div className="small">
                {ro.progress.applied} applied · {ro.progress.applying} applying · {ro.progress.pending} pending · {ro.progress.failed} failed ·{" "}
                {ro.progress.disconnected} disconnected · {ro.progress.skipped} skipped
                {ro.progress.unsupported ? ` · ${ro.progress.unsupported} need an upgrade and do not get the service` : ""}
              </div>
            </div>
            {edit ? (
              <div className="actions">
                {rolloutActive(ro) ? (
                  <button type="button" disabled={busy} onClick={doAction("advance")}>
                    Advance stage
                  </button>
                ) : null}
                {ro.state === "running" ? (
                  <button type="button" disabled={busy} onClick={doAction("pause")}>
                    Pause
                  </button>
                ) : null}
                {ro.state === "paused" ? (
                  <button type="button" disabled={busy} onClick={doAction("resume")}>
                    Resume
                  </button>
                ) : null}
                {ro.state !== "rolled_back" && ro.state !== "superseded" ? (
                  <ConfirmButton
                    label="Roll back"
                    name={`Roll back ${name(serviceId)}`}
                    message={ro.from_revision ? `Restore revision ${ro.from_revision} on every server at once?` : "Unpublish this new service on every server?"}
                    disabled={busy}
                    onConfirm={doAction("rollback")}
                  />
                ) : null}
              </div>
            ) : null}
          </div>
          <LiveStages ro={ro} nodeName={nodeName} />
          {nodes.length ? (
            <details className="dl-more-options">
              <summary>Revisions per server</summary>
              <div className="table-wrap">
                <table className="table">
                  <caption className="muted small">
                    Servers in the rollout ({nodes.length}){nodes.length > 200 ? ", first 200 shown" : ""}
                  </caption>
                  <thead>
                    <tr>
                      <th scope="col">Server</th>
                      <th scope="col">Stage</th>
                      <th scope="col">Status</th>
                      <th scope="col">Expected</th>
                      <th scope="col">Applied</th>
                    </tr>
                  </thead>
                  <tbody>
                    {nodes.slice(0, 200).map((n) => (
                      <tr key={n.node_id}>
                        <td>
                          <a href={nodePath(n.node_id)} onClick={linkHandler(nodePath(n.node_id))} className="mono small">
                            {nodeName(n.node_id)}
                          </a>
                        </td>
                        <td>{n.stage + 1}</td>
                        <td>
                          <span className={`badge badge-${n.status === "applied" ? "good" : n.status === "failed" ? "bad" : n.status === "pending" || n.status === "skipped" ? "muted" : "warn"}`}>
                            {n.status ?? "—"}
                          </span>
                          {n.error ? <span className="muted small"> {n.error}</span> : null}
                        </td>
                        <td>{n.expected_revision || "withdrawn"}</td>
                        <td>{n.applied_revision || "—"}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </details>
          ) : null}
        </>
      ) : null}
      {drift ? (
        <div className="stack">
          <h4>
            Drift <span className="muted small">{drift.in_sync} in sync · {drift.drifted} drifted</span>
          </h4>
          {drift.nodes.filter((n) => n.state !== "in_sync").length ? (
            <ul className="checks">
              {drift.nodes
                .filter((n) => n.state !== "in_sync")
                .slice(0, 50)
                .map((n) => (
                  <li key={n.node_id}>
                    <span className={`badge badge-${n.state === "failed" ? "bad" : "warn"}`}>{n.state}</span>{" "}
                    <a href={nodePath(n.node_id)} onClick={linkHandler(nodePath(n.node_id))} className="mono small">
                      {nodeName(n.node_id)}
                    </a>{" "}
                    wants revision {n.desired_revision}, applied {n.applied_revision || "none"} · {n.connectivity}
                    {n.error ? ` · ${n.error}` : ""}
                  </li>
                ))}
            </ul>
          ) : (
            <p className="muted small">Every server applied what the controller wants.</p>
          )}
          {edit && drift.drifted > 0 ? (
            <div>
              <button
                type="button"
                disabled={busy}
                onClick={() =>
                  act(async () => {
                    const r = await delivery.reconcile(serviceId);
                    setResent(r.redelivered?.length ?? 0);
                  })
                }
              >
                Re-send snapshots to drifted servers
              </button>
            </div>
          ) : null}
          {resent !== null ? (
            <p className="form-ok" role="status">
              Re-sent to {resent} server(s).
            </p>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

/** Live rollout (card PG5): current stage, tolerance used, next action and
 * the edge line with stage cuts and each server's state. */
function LiveStages({ ro, nodeName }: { ro: ServiceRollout; nodeName: (id: string) => string }) {
  const total = ro.strategy.stages?.length ?? 1;
  // A rollback or a superseding change stops the rollout where it was: later stages were never released.
  const fact = stageFact(ro);
  const tol = toleranceUsed(ro);
  const cuts = stageCuts(
    ro.nodes.map((n) => ({ id: n.node_id, name: nodeName(n.node_id), stage: n.stage, ...(n.status ? { state: n.status } : {}), ...(n.error ? { error: n.error } : {}) })),
    total,
  );
  const tone = ro.state === "paused" || tol.exceeded ? " tone-warn" : "";
  return (
    <section className="stack" aria-label="Rollout stages">
      <ul className="rl-facts">
        <li>
          {fact.label} <strong>{fact.value}</strong>
        </li>
        <li>
          Failures <strong>{tol.text}</strong>
        </li>
        <li>
          Release <strong>{ro.strategy.manual ? "manual" : `automatic, bake ${ro.strategy.bake_seconds ?? 0}s`}</strong>
        </li>
      </ul>
      <p className={`rl-note${tone}`} role="status">
        <strong>Next: </strong>
        {nextAction(ro)}
      </p>
      {ro.nodes.length ? (
        <StageLine
          title="Rollout stages and server states"
          cuts={cuts}
          percents={(ro.strategy.stages ?? [{ percent: 100 }]).map((s) => s.percent)}
          current={fact.reached}
          active={rolloutActive(ro)}
          live
        />
      ) : null}
    </section>
  );
}
