// Add server (v25): choose a direction — Incoming (the server calls
// Eridian with a single-use invitation), Outgoing (Eridian connects to a
// configured target) or Cloud (hands off to Provisioning) — then four
// steps: connect, verify the identity by fingerprint, assign site, groups
// and shares, review and approve. Delivery stays disabled unless the
// operator chooses otherwise in the last step. Direction is relative to
// Eridian. Uses the existing invitation and remote-enrollment APIs.

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import { shares as shareApi } from "../api/shares";
import {
  remoteTerminal,
  TOKEN_PLACEHOLDER,
  type FleetNode,
  type Invitation,
  type NodeIdentity,
  type RemoteEnrollment,
  type RemoteTarget,
  type Session,
  type SetupWizard,
  type ShareRole,
} from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { ErrorState, Loading } from "../components/States";
import { MultiPick } from "../delivery/MultiPick";
import { linkHandler, navigate } from "../router";
import { CommandBlock, CopyButton, Field, InlineError, toApiError } from "../setup";
import { roleText } from "../shares/model";
import { Card, ChoiceCard, ChoiceGroup, PageHeader, ReviewDialog, StatusBadge, Stepper } from "../ui";
import { addServerLink, canEdit, inventoryLink, nodePath, normFingerprint, SERVERS, usePoll, when, type Labels } from "./common";
import { InvitationList, RemoteJobRow, RemoteJobs, remoteStateText, remoteStateTone } from "./Enrollment";
import { ReachEnrollPanel } from "./Reach";
import { enrollStateText, reachApi, type ReachEnrollment } from "./reach";
import { osName } from "./Inventory";
import { Pairs } from "./parts";

type Mode = "incoming" | "outgoing";
const STEPS = [
  { id: "connect", label: "Connect" },
  { id: "verify", label: "Verify identity" },
  { id: "assign", label: "Assign" },
  { id: "review", label: "Review and approve" },
] as const;

const lifetimes: [number, string][] = [
  [900, "15 minutes"],
  [3600, "1 hour"],
  [86400, "24 hours"],
  [604800, "7 days"],
];

type ChoiceId = Mode | "cloud";
const choices: { id: ChoiceId; eyebrow: string; title: string; help: string }[] = [
  {
    id: "incoming",
    eyebrow: "Install",
    title: "Install a server",
    help: "Run the install commands yourself. On the controller's LAN the server checks in with an invitation; elsewhere the controller dials it.",
  },
  { id: "outgoing", eyebrow: "Outgoing", title: "Eridian → Server", help: "Eridian connects to a configured target: a preinstalled agent, or a remote install over SSH or WinRM." },
  { id: "cloud", eyebrow: "Cloud", title: "Provision new server", help: "Through a connected cloud account · Review capacity and cost." },
];

export function AddServer({ session, labels, search, headingRef }: { session: Session; labels: Labels; search: string; headingRef: Ref<HTMLHeadingElement> }) {
  const edit = canEdit(session);
  const q = new URLSearchParams(search);
  const add = q.get("add");
  const mode: Mode | null = edit && (add === "incoming" || add === "outgoing") ? add : null;
  const resumeNode = q.get("node") ?? "";
  const resumeJob = q.get("job") ?? "";
  const [pending, setPending] = useState<number | null>(null);
  const [setup, setSetup] = useState<SetupWizard | null>(null);
  const [choice, setChoice] = useState<ChoiceId>("incoming");
  const refreshPending = useCallback(() => {
    api.fleet({ membership: "pending" }, undefined, 1).then((p) => setPending(p.matching), () => undefined);
  }, []);
  useEffect(() => {
    const ctl = new AbortController();
    refreshPending();
    api.wizard(ctl.signal).then((w) => !ctl.signal.aborted && setSetup(w), () => undefined);
    return () => ctl.abort();
  }, [refreshPending]);
  usePoll(refreshPending, 10_000);

  const pendingHref = inventoryLink({ membership: "pending" });
  return (
    <>
      <PageHeader
        ref={headingRef}
        title={mode === "incoming" ? "Add server · Install" : mode === "outgoing" ? "Add server · Outgoing" : "Add server"}
        back={mode ? { to: addServerLink(), label: "Add server" } : { to: SERVERS, label: "Servers" }}
        summary="Direction is relative to Eridian. New servers start with delivery disabled: approve the identity, then release when ready."
      />
      <h2 id="area-enrollment" tabIndex={-1} className="visually-hidden">
        Enrollment
      </h2>
      {mode ? (
        <Wizard key={`${mode}:${resumeNode}:${resumeJob}`} mode={mode} resumeNode={resumeNode} resumeJob={resumeJob} labels={labels} setup={setup} />
      ) : (
        <div className="sv-page">
          {pending ? (
            <div className="notice row-between" role="status">
              <span>
                <strong>{pending.toLocaleString()}</strong> server{pending === 1 ? "" : "s"} awaiting identity approval.
              </span>
              <a className="button" href={pendingHref} onClick={linkHandler(pendingHref)}>
                Review pending servers
              </a>
            </div>
          ) : null}
          {edit ? (
            <>
              <ChoiceGroup label="Choose a connection method" columns={3}>
                {choices.map((c) => (
                  <ChoiceCard key={c.id} eyebrow={c.eyebrow} title={c.title} description={c.help} selected={choice === c.id} onSelect={() => setChoice(c.id)} />
                ))}
              </ChoiceGroup>
              <div className="actions">
                <button type="button" className="primary" onClick={() => navigate(choice === "cloud" ? "/provisioning" : addServerLink(choice))}>
                  {choice === "cloud" ? "Continue to Provisioning" : "Continue"}
                </button>
              </div>
            </>
          ) : (
            <p className="notice">Your access can follow enrollments but not add servers.</p>
          )}
          <InvitationList edit={edit} />
          <RemoteJobs edit={edit} />
          <ReachEnrollPanel edit={edit} labels={labels} />
        </div>
      )}
    </>
  );
}

// ---- wizard ----

interface ShareRow {
  share_id: string;
  role: ShareRole;
  path: string;
}

interface Plan {
  siteId: string;
  groupIds: string[];
  shares: ShareRow[];
  release: boolean;
}

interface Outcome {
  done: string[];
  failed?: { what: string; error: ApiError };
}

function Wizard({ mode, resumeNode, resumeJob, labels, setup }: { mode: Mode; resumeNode: string; resumeJob: string; labels: Labels; setup: SetupWizard | null }) {
  const [nodeId, setNodeId] = useState(resumeNode);
  const [job, setJob] = useState<RemoteEnrollment | null>(null);
  const [step, setStep] = useState(resumeNode ? 1 : 0);
  const [node, setNode] = useState<NodeIdentity | null>(null);
  const [nodeError, setNodeError] = useState<ApiError | null>(null);
  const [verified, setVerified] = useState("");
  const [plan, setPlan] = useState<Plan>({ siteId: "", groupIds: [], shares: [], release: false });
  const [busy, setBusy] = useState(false);
  const [outcome, setOutcome] = useState<Outcome | null>(null);
  const [rejecting, setRejecting] = useState(false);
  const [rejectError, setRejectError] = useState<ApiError | null>(null);

  useEffect(() => {
    if (!nodeId) return;
    const ctl = new AbortController();
    api.node(nodeId, ctl.signal).then(
      (n) => {
        if (ctl.signal.aborted) return;
        setNode(n);
        setNodeError(null);
        setPlan((p) => ({ ...p, siteId: n.site_id ?? "", groupIds: n.group_ids ?? [] }));
      },
      (e: unknown) => !ctl.signal.aborted && setNodeError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [nodeId]);

  const onNode = useCallback((id: string, j?: RemoteEnrollment) => {
    if (j) setJob(j);
    setNodeId(id);
    setStep((s) => (s === 0 ? 1 : s));
  }, []);

  const approve = async () => {
    if (!node) return;
    setBusy(true);
    const done: string[] = [];
    let what = "Read the server";
    try {
      let cur = await api.node(node.id);
      if (normFingerprint(cur.fingerprint) !== verified) throw new Error("The server's key changed after it was verified. Verify the identity again.");
      what = "Approve identity";
      if (cur.membership === "pending") cur = await api.approveNode(cur.id, cur.revision, cur.fingerprint);
      done.push("Identity approved");
      const sameGroups = [...(cur.group_ids ?? [])].sort().join() === [...plan.groupIds].sort().join();
      if ((cur.site_id ?? "") !== plan.siteId || !sameGroups) {
        what = "Assign site and groups";
        cur = await api.setAssignment(cur.id, cur.revision, plan.siteId, plan.groupIds);
        done.push("Site and groups assigned");
      }
      for (const s of plan.shares) {
        what = `Add to share ${labels.shareName(s.share_id)}`;
        await shareApi.putMember(s.share_id, cur.id, 0, { role: s.role, path: s.path.trim() });
        done.push(`Added to ${labels.shareName(s.share_id)}`);
      }
      if (plan.release) {
        what = "Release for delivery";
        cur = await api.node(cur.id);
        await api.setDelivery(cur.id, cur.revision, "active");
        done.push("Released for delivery");
      } else {
        done.push("Delivery kept disabled");
      }
      setOutcome({ done });
    } catch (e) {
      setOutcome({ done, failed: { what, error: toApiError(e) } });
    } finally {
      setBusy(false);
      setStep(4);
    }
  };
  const reject = async () => {
    if (!node) return;
    setBusy(true);
    setRejectError(null);
    try {
      const cur = await api.node(node.id);
      await api.revokeNode(cur.id, cur.revision);
      navigate(addServerLink());
    } catch (e) {
      setRejectError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };

  const already = node && node.membership !== "pending" && step < 4;
  return (
    <div className="sv-wizard">
      <Stepper steps={STEPS} current={STEPS[Math.min(step, STEPS.length - 1)]!.id} label="Add server steps" />
      {step === 0 ? mode === "incoming" ? <ConnectIncoming setup={setup} onNode={onNode} /> : <ConnectOutgoing resumeJob={resumeJob} onNode={onNode} /> : null}
      {step > 0 && nodeError ? <ErrorState error={nodeError} /> : null}
      {step > 0 && !node && !nodeError ? <Loading label="Loading server" /> : null}
      {already && node ? (
        <Card title={node.name} actions={<StatusBadge tone={node.membership === "approved" ? "good" : "bad"}>{node.membership === "approved" ? "Approved" : "Not pending"}</StatusBadge>}>
          <p>This server is no longer awaiting approval. Manage it from its page.</p>
          <div className="sv-card-foot">
            <a className="button primary" href={nodePath(node.id)} onClick={linkHandler(nodePath(node.id))}>
              Open server
            </a>
          </div>
        </Card>
      ) : null}
      {node && !already && step === 1 ? (
        <Verify
          node={node}
          mode={mode}
          job={job}
          busy={busy}
          onReject={() => setRejecting(true)}
          onVerified={(fp) => {
            setVerified(fp);
            setStep(2);
          }}
        />
      ) : null}
      {node && !already && step === 2 ? <Assign node={node} plan={plan} setPlan={setPlan} labels={labels} onBack={() => setStep(1)} onNext={() => setStep(3)} /> : null}
      {node && !already && step === 3 ? (
        <Review node={node} mode={mode} job={job} plan={plan} setPlan={setPlan} labels={labels} busy={busy} onBack={() => setStep(2)} onApprove={() => void approve()} />
      ) : null}
      {node && step === 4 && outcome ? <Status node={node} outcome={outcome} release={plan.release} /> : null}
      {node ? (
        <ReviewDialog
          open={rejecting}
          title={`Reject ${node.name}`}
          changes={[{ label: "Enrollment", before: "Awaiting approval", after: "Rejected" }]}
          impact="This key can never enroll again. Use this when the fingerprint does not match."
          confirmLabel="Reject enrollment"
          danger
          busy={busy}
          error={rejectError?.message}
          onConfirm={() => void reject()}
          onClose={() => setRejecting(false)}
        />
      ) : null}
    </div>
  );
}

function Proof({ node, mode, job }: { node: NodeIdentity; mode: Mode; job: RemoteEnrollment | null }) {
  const how = mode === "incoming" ? "Installed by you" : `${job ? (job.transport === "agent" ? "Preinstalled agent" : `${job.transport.toUpperCase()} install`) : "Outgoing"} · Eridian → Server`;
  return (
    <div className="sv-proof">
      <b>
        {node.name} · {osName(node.platform.os)} {node.platform.arch}
      </b>
      <span>{how}</span>
      <code>{node.fingerprint}</code>
    </div>
  );
}

// ---- step 1: connect ----

type Where = "lan" | "elsewhere";

/**
 * Incoming servers (card PD4): ask where the server is first. On the
 * controller's LAN it connects with an invitation as before; anywhere else
 * it is installed with a control listener and the controller dials it, so
 * it is never given a controller URL and nothing connects to the controller.
 */
function ConnectIncoming({ setup, onNode }: { setup: SetupWizard | null; onNode: (id: string) => void }) {
  const [where, setWhere] = useState<Where>("lan");
  return (
    <div className="stack">
      <Card title="Where is the server?">
        <Field
          label="Server location"
          hint={
            where === "lan"
              ? "On the controller's network: the server connects to the controller with a one-use invitation."
              : "Anywhere else (a cloud, another site): the controller connects to the server. The server never needs to reach the controller."
          }
        >
          {(p) => (
            <select {...p} value={where} onChange={(e) => setWhere(e.target.value as Where)}>
              <option value="lan">On the controller's network (LAN)</option>
              <option value="elsewhere">Elsewhere (cloud, another site)</option>
            </select>
          )}
        </Field>
      </Card>
      {where === "lan" ? <ConnectInvitation setup={setup} onNode={onNode} /> : <ConnectElsewhere setup={setup} onNode={onNode} />}
    </div>
  );
}

const addrRe = /^(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9.-]+):([0-9]{1,5})$/;
const keyRe = /^sha256:[0-9a-f]{64}$/i;

/** A server elsewhere: install with a control listener, then the controller dials it (reach enrollment). */
function ConnectElsewhere({ setup, onNode }: { setup: SetupWizard | null; onNode: (id: string) => void }) {
  const [platform, setPlatform] = useState<"linux" | "windows">("linux");
  const [pin, setPin] = useState(setup?.ca_pin ?? "");
  const [form, setForm] = useState({ address: "", host_key: "", name: "", public: true });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [enr, setEnr] = useState<ReachEnrollment | null>(null);

  useEffect(() => {
    if (pin) return;
    const ctl = new AbortController();
    reachApi.enrollments(ctl.signal).then((l) => !ctl.signal.aborted && setPin(l.ca_pin), () => undefined);
    return () => ctl.abort();
  }, [pin]);

  const check = useCallback(() => {
    if (!enr) return;
    reachApi.enrollments().then(
      (l) => {
        const cur = l.items.find((x) => x.id === enr.id);
        if (!cur) return;
        setEnr(cur);
        if (cur.state === "enrolled" && cur.node_id) onNode(cur.node_id);
      },
      () => undefined,
    );
  }, [enr, onNode]);
  usePoll(check, 3_000, !!enr && enr.state === "dialing");

  const commands = (setup?.commands ?? [])
    .filter((c) => c.purpose === "enroll" && c.location === "elsewhere" && c.platform === platform)
    .map((c) => ({ ...c, command: pin ? c.command.split("<cluster-ca-fingerprint>").join(pin) : c.command }));
  const addrOK = addrRe.test(form.address.trim());
  const keyOK = !form.host_key.trim() || keyRe.test(form.host_key.trim());

  const start = async (e: FormEvent) => {
    e.preventDefault();
    if (!addrOK || !keyOK) return;
    setBusy(true);
    setError(null);
    try {
      setEnr(await reachApi.startEnrollment({ address: form.address.trim(), public: form.public, host_key: form.host_key.trim().toLowerCase(), name: form.name.trim(), group_ids: [] }));
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const cancel = async () => {
    if (!enr) return;
    try {
      setEnr(await reachApi.cancelEnrollment(enr.id));
    } catch (err) {
      setError(toApiError(err));
    }
  };

  const status = enr ? (enr.state === "dialing" ? (enr.dial.last_error ? "Not reached yet" : "Dialing") : enrollStateText[enr.state]) : "Draft";
  return (
    <Card title="Eridian → Server" actions={<StatusBadge tone={enr ? (enr.state === "enrolled" ? "good" : enr.state === "dialing" ? "warn" : "muted") : "muted"}>{status}</StatusBadge>}>
      <div className="sv-form">
        <div className="sv-inner">
          <div>
            <h3>1. Install with a control listener</h3>
            <p className="muted">
              The server listens on port 7405 for this controller only (pinned to the cluster CA) and is never given the controller's address.
              Let the controller reach that port; the controller needs no inbound port.
            </p>
          </div>
          <Field label="Server operating system">
            {(p) => (
              <select {...p} value={platform} onChange={(e) => setPlatform(e.target.value as "linux" | "windows")}>
                <option value="linux">Linux (.deb / .rpm)</option>
                <option value="windows">Windows (MSI, PowerShell as Administrator)</option>
              </select>
            )}
          </Field>
          {commands.length ? (
            <ol className="cmds" aria-label="Install commands for a server elsewhere">
              {commands.map((c) => (
                <CommandBlock key={c.id} cmd={c} />
              ))}
            </ol>
          ) : (
            <p className="muted">Loading commands…</p>
          )}
        </div>
        {!enr || enr.state !== "dialing" ? (
          <form className="sv-inner" onSubmit={start} aria-label="Dial and enroll the server">
            <div>
              <h3>2. Let the controller dial it</h3>
              <p className="muted">The controller connects, hands over a one-use invitation and collects the server's key over that connection.</p>
            </div>
            <div className="sv-grid">
              <Field label="Server address and control port" hint="host:port the controller dials, e.g. 203.0.113.9:7405." error={form.address && !addrOK ? "Use host:port, for example 203.0.113.9:7405." : undefined}>
                {(p) => <input {...p} className="mono" required value={form.address} placeholder="203.0.113.9:7405" spellCheck={false} onChange={(e) => setForm({ ...form, address: e.target.value })} />}
              </Field>
              <Field label="Server key (recommended)" hint="From the identity command above. Only that key can enroll." error={keyOK ? undefined : "Use sha256:<64 hex>."}>
                {(p) => <input {...p} className="mono" value={form.host_key} placeholder="sha256:…" spellCheck={false} onChange={(e) => setForm({ ...form, host_key: e.target.value })} />}
              </Field>
              <Field label="Name (optional)">{(p) => <input {...p} value={form.name} maxLength={128} onChange={(e) => setForm({ ...form, name: e.target.value })} />}</Field>
            </div>
            <label className="inline-check">
              <input type="checkbox" checked={form.public} onChange={(e) => setForm({ ...form, public: e.target.checked })} /> The address is public (reached over the internet)
            </label>
            <InlineError error={error} />
            {enr && enr.state !== "dialing" ? (
              <p className="muted" role="status">
                The last attempt was {enrollStateText[enr.state].toLowerCase()}. Start again when the server is ready.
              </p>
            ) : null}
            <div className="actions">
              <button type="submit" className="primary" disabled={busy || !addrOK || !keyOK}>
                Dial and enroll
              </button>
            </div>
          </form>
        ) : (
          <div className="sv-inner" aria-label="Controller dialing">
            <div className="row-between">
              <h3>
                Dialing <span className="mono">{enr.address}</span>
              </h3>
              <span className="muted">Until {when(enr.expires_at)}</span>
            </div>
            <p className="muted" role="status">
              {enr.dial.last_error
                ? `Last attempt: ${enr.dial.last_error}. The controller keeps trying; check the address, the server's service and that the controller can reach port ${enr.address.split(":").pop()}.`
                : "This page continues by itself when the server enrolled. You can leave it; the controller keeps dialing."}
            </p>
            {enr.fingerprint ? (
              <p className="muted">
                Key seen: <span className="mono">{enr.fingerprint}</span>
              </p>
            ) : null}
            <InlineError error={error} />
            <div className="actions">
              <button type="button" onClick={() => void cancel()}>
                Stop dialing
              </button>
            </div>
          </div>
        )}
      </div>
    </Card>
  );
}

/** A LAN server: a one-use invitation it uses to connect to the controller. */
function ConnectInvitation({ setup, onNode }: { setup: SetupWizard | null; onNode: (id: string) => void }) {
  const [label, setLabel] = useState("");
  const [ttl, setTtl] = useState(3600);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [issued, setIssued] = useState<Invitation | null>(null);
  const [state, setState] = useState<Invitation["state"]>("active");
  const [platform, setPlatform] = useState<"linux" | "windows">("linux");
  const [waiting, setWaiting] = useState<FleetNode[]>([]);
  const [pick, setPick] = useState("");

  useEffect(() => {
    const ctl = new AbortController();
    api.fleet({ membership: "pending" }, undefined, 200, ctl.signal).then((p) => !ctl.signal.aborted && setWaiting(p.items), () => undefined);
    return () => ctl.abort();
  }, []);

  // After the invitation is issued, wait for the agent to use it.
  const check = useCallback(() => {
    if (!issued) return;
    api.invitations().then(
      (l) => {
        const cur = l.find((i) => i.id === issued.id);
        if (!cur) return;
        setState(cur.state);
        if (cur.node_id) onNode(cur.node_id);
      },
      () => undefined,
    );
  }, [issued, onNode]);
  usePoll(check, 3_000, !!issued && state === "active");

  const create = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const inv = await api.createInvitation(label.trim(), ttl);
      setIssued(inv);
      setState("active");
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const cancel = async () => {
    if (!issued) return;
    try {
      await api.revokeInvitation(issued.id);
      setIssued(null);
    } catch (err) {
      setError(toApiError(err));
    }
  };

  const commands = (setup?.commands ?? [])
    .filter((c) => c.purpose === "enroll" && c.location !== "elsewhere" && c.platform === platform)
    .map((c) => ({ ...c, command: issued?.token ? c.command.split(TOKEN_PLACEHOLDER).join(issued.token) : c.command }));
  const waitingOpts: ComboOption[] = waiting.map((f) => ({ value: f.node.id, label: f.node.name, hint: `${f.node.hostname} · enrolled ${when(f.node.enrolled_at)}` }));

  return (
    <Card title="Server → Eridian" actions={<StatusBadge tone={issued ? "warn" : "muted"}>{issued ? (state === "active" ? "Waiting for check-in" : state === "used" ? "Checked in" : state === "expired" ? "Expired" : "Revoked") : "Draft"}</StatusBadge>}>
      <div className="sv-form">
        {setup && !setup.node_listener ? (
          <p className="notice notice-bad" role="alert">
            Servers cannot check in yet: the controller has no node listener. Set the node listener in{" "}
            <a href="/settings/listen" onClick={linkHandler("/settings/listen")}>
              Settings › Listen addresses
            </a>{" "}
            (applies without a restart).
          </p>
        ) : null}
        {!issued ? (
          <form className="sv-inner" onSubmit={create}>
            <div>
              <h3>One-use invitation</h3>
              <p className="muted">The agent connects to this controller with the invitation and keeps the connection open.</p>
            </div>
            <div className="sv-grid">
              <Field label="Label (optional)" hint="Shown in the invitation list, e.g. the hostname.">
                {(p) => <input {...p} value={label} maxLength={128} onChange={(e) => setLabel(e.target.value)} placeholder="e.g. sfo rack 7" />}
              </Field>
              <Field label="Invitation expires after">
                {(p) => (
                  <select {...p} value={ttl} onChange={(e) => setTtl(Number(e.target.value))}>
                    {lifetimes.map(([v, l]) => (
                      <option key={v} value={v}>
                        {l}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
            </div>
            <InlineError error={error} />
            <div className="actions">
              <button type="submit" className="primary" disabled={busy}>
                Create invitation
              </button>
            </div>
          </form>
        ) : (
          <div className="sv-inner" aria-label="New invitation">
            <div className="row-between">
              <h3>{state === "active" ? "Waiting for check-in" : state === "used" ? "Checked in" : "Invitation ended"}</h3>
              <span className="muted">Expires {when(issued.expires_at)}</span>
            </div>
            {issued.token ? (
              <Field label="Invitation token" hint="Single use. Shown once; copy it now.">
                {(p) => (
                  <div className="cmd-row">
                    <input {...p} className="mono" readOnly value={issued.token ?? ""} onFocus={(e) => e.currentTarget.select()} />
                    <CopyButton text={issued.token ?? ""} label="invitation token" />
                  </div>
                )}
              </Field>
            ) : null}
            <Field label="Server operating system">
              {(p) => (
                <select {...p} value={platform} onChange={(e) => setPlatform(e.target.value as "linux" | "windows")}>
                  <option value="linux">Linux (.deb / .rpm)</option>
                  <option value="windows">Windows (MSI, PowerShell as Administrator)</option>
                </select>
              )}
            </Field>
            {commands.length ? (
              <ol className="cmds" aria-label="Enrollment commands">
                {commands.map((c) => (
                  <CommandBlock key={c.id} cmd={c} />
                ))}
              </ol>
            ) : null}
            <p className="muted" role="status">
              {state === "active"
                ? "This page continues by itself when the agent checks in. You can leave it; the server then waits under pending servers."
                : state === "used"
                  ? "The agent checked in."
                  : "This invitation can no longer be used. Create a new one."}
            </p>
            <InlineError error={error} />
            <div className="actions">
              {state === "active" ? (
                <button type="button" onClick={() => void cancel()}>
                  Revoke invitation
                </button>
              ) : (
                <button type="button" className="primary" onClick={() => setIssued(null)}>
                  New invitation
                </button>
              )}
            </div>
          </div>
        )}
        {waitingOpts.length ? (
          <div className="sv-inner">
            <div>
              <h3>Already checked in?</h3>
              <p className="muted">
                {waiting.length} server{waiting.length === 1 ? " is" : "s are"} waiting for identity approval. Choose one to continue with it.
              </p>
            </div>
            <div className="form-row">
              <Field label="Pending server">{(p) => <Combobox id={p.id} value={pick} options={waitingOpts} onChange={setPick} placeholder="Search pending servers" />}</Field>
              <button type="button" disabled={!pick} onClick={() => onNode(pick)}>
                Continue with this server
              </button>
            </div>
          </div>
        ) : null}
      </div>
    </Card>
  );
}

function ConnectOutgoing({ resumeJob, onNode }: { resumeJob: string; onNode: (id: string, j?: RemoteEnrollment) => void }) {
  const [targets, setTargets] = useState<RemoteTarget[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [formError, setFormError] = useState<ApiError | null>(null);
  const [target, setTarget] = useState("");
  const [name, setName] = useState("");
  const [attempts, setAttempts] = useState(3);
  const [busy, setBusy] = useState(false);
  const [jobId, setJobId] = useState(resumeJob);
  const [job, setJob] = useState<RemoteEnrollment | null>(null);

  useEffect(() => {
    const ctl = new AbortController();
    api.remoteTargets(ctl.signal).then(
      (t) => !ctl.signal.aborted && setTargets(t.sort((a, b) => a.name.localeCompare(b.name))),
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, []);

  const check = useCallback(() => {
    if (!jobId) return;
    api.remoteEnrollments().then(
      (l) => {
        const cur = l.find((j) => j.id === jobId);
        if (!cur) return;
        setJob(cur);
        if (cur.node_id && (cur.state === "awaiting_approval" || cur.state === "approved")) onNode(cur.node_id, cur);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  }, [jobId, onNode]);
  useEffect(check, [check]);
  usePoll(check, 2_000, !!jobId && (!job || !remoteTerminal(job.state)));

  const start = async (e: FormEvent) => {
    e.preventDefault();
    if (!target) return;
    setBusy(true);
    setFormError(null);
    try {
      const j = await api.createRemoteEnrollment(target, name.trim(), attempts);
      setJob(j);
      setJobId(j.id);
    } catch (err) {
      setFormError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };

  const targetOptions = useMemo(
    () =>
      (targets ?? []).map((t) => ({
        value: t.name,
        label: t.name,
        hint: `${t.transport === "agent" ? "Preinstalled agent" : `Remote install via ${t.transport.toUpperCase()}`} · ${t.address}${t.platform ? ` · ${osName(t.platform.os)}` : ""}`,
      })),
    [targets],
  );
  const sel = targets?.find((t) => t.name === target);
  const method = sel ? (sel.transport === "agent" ? "Connect to preinstalled agent" : `Remote install via ${sel.transport.toUpperCase()}`) : "";

  return (
    <Card title="Eridian → Server" actions={<StatusBadge tone={job ? remoteStateTone(job.state) : "muted"}>{job ? remoteStateText[job.state] : "Draft"}</StatusBadge>}>
      <div className="sv-form">
        <p className="muted">Eridian verifies the host identity before anything is installed. The agent then connects back and waits for approval.</p>
        {error ? <ErrorState error={error} /> : null}
        {!targets && !error ? <Loading label="Loading targets" /> : null}
        {targets && targets.length === 0 && !jobId ? (
          <p className="notice">
            No targets yet. Add hosts with their pinned host key and a stored credential in{" "}
            <a href="/settings/remote" onClick={linkHandler("/settings/remote")}>
              Settings &rsaquo; Remote enrollment
            </a>
            ; they appear here at once. Only listed targets can be enrolled, so a typo or a spoofed host cannot receive credentials.
          </p>
        ) : null}
        {!jobId && targets && targets.length > 0 ? (
          <form className="sv-form" onSubmit={start}>
            <div className="sv-grid">
              <Field label="Target" hint={sel ? `${sel.address} · host identity pinned` : `${targets.length} configured target${targets.length === 1 ? "" : "s"}`}>
                {(p) => <Combobox id={p.id} value={target} options={targetOptions} onChange={setTarget} placeholder="Search targets" />}
              </Field>
              <Field label="Server name (optional)">{(p) => <input {...p} value={name} maxLength={128} onChange={(e) => setName(e.target.value)} />}</Field>
            </div>
            {sel ? (
              <Pairs
                label="Target"
                rows={[
                  ["Connection method", method],
                  sel.platform ? ["Operating system", `${osName(sel.platform.os)} ${sel.platform.arch}`] : null,
                  ["Pinned host identity", <span className="mono">{sel.host_key}</span>],
                ]}
              />
            ) : null}
            <div className="sv-grid">
              <Field label="Attempts">
                {(p) => (
                  <select {...p} value={attempts} onChange={(e) => setAttempts(Number(e.target.value))}>
                    {Array.from({ length: 10 }, (_, i) => i + 1).map((n) => (
                      <option key={n} value={n}>
                        {n}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
            </div>
            <InlineError error={formError} />
            <div className="actions">
              <button type="submit" className="primary" disabled={busy || !target}>
                {sel && sel.transport !== "agent" ? `Connect via ${sel.transport.toUpperCase()}` : "Connect to agent"}
              </button>
            </div>
          </form>
        ) : null}
        {jobId && !job && !error ? <Loading label="Loading enrollment" /> : null}
        {job ? (
          <>
            <ul className="sv-list" aria-label="This enrollment">
              <RemoteJobRow j={job} edit onChanged={check} resume={false} />
            </ul>
            <p className="muted" role="status">
              {remoteTerminal(job.state)
                ? job.state === "failed" || job.state === "canceled"
                  ? "Check the target and retry, or start again."
                  : ""
                : "This page continues by itself when the server has enrolled. You can leave it; the job keeps running."}
            </p>
            {job.state === "failed" || job.state === "canceled" || job.state === "rejected" ? (
              <div className="actions">
                <button
                  type="button"
                  onClick={() => {
                    setJob(null);
                    setJobId("");
                  }}
                >
                  Start again
                </button>
              </div>
            ) : null}
          </>
        ) : null}
      </div>
    </Card>
  );
}

// ---- step 2: verify identity ----

function Verify({
  node,
  mode,
  job,
  busy,
  onReject,
  onVerified,
}: {
  node: NodeIdentity;
  mode: Mode;
  job: RemoteEnrollment | null;
  busy: boolean;
  onReject: () => void;
  onVerified: (fingerprint: string) => void;
}) {
  // Outgoing: Eridian read the agent's fingerprint over the host connection
  // it verified first, so that is the expected value. Incoming: the
  // operator reads it on the server.
  const reported = mode === "outgoing" && job?.fingerprint ? job.fingerprint : "";
  const [typed, setTyped] = useState("");
  const expected = reported || typed;
  const received = normFingerprint(node.fingerprint);
  const match = expected !== "" && normFingerprint(expected) === received;
  const mismatch = expected !== "" && !match;
  return (
    <Card
      title="Verify server identity"
      actions={<StatusBadge tone={match ? "good" : mismatch ? "bad" : "muted"}>{match ? "Match" : mismatch ? "Mismatch" : "Not compared"}</StatusBadge>}
    >
      <div className="sv-form">
        <p>
          <b>{node.hostname}</b> · {osName(node.platform.os)} {node.platform.arch}
        </p>
        <p className="muted">Compare hostname, operating system and fingerprint with the agent on the server. Reject any mismatch.</p>
        <div className="sv-fp-compare">
          {reported ? (
            <div className="field">
              <span className="label-like">Expected · read by Eridian over the verified host connection</span>
              <code className="sv-fp">{reported}</code>
            </div>
          ) : (
            <Field label="Expected · fingerprint printed on the server" hint="From eridian enroll or eridian identity on that host.">
              {(p) => <input {...p} className="mono" value={typed} onChange={(e) => setTyped(e.target.value)} spellCheck={false} autoComplete="off" />}
            </Field>
          )}
          <div className="field">
            <span className="label-like">Received · key that enrolled</span>
            <code className="sv-fp">{node.fingerprint}</code>
          </div>
        </div>
        {mismatch ? (
          <p className="bad-text" role="alert">
            Identity differs. Do not approve; reject it and check the server before retrying.
          </p>
        ) : null}
        <div className="sv-nav">
          <button type="button" className="danger" disabled={busy} onClick={onReject}>
            Reject
          </button>
          <button type="button" className="primary" disabled={busy || !match} onClick={() => onVerified(received)}>
            Verify identity
          </button>
        </div>
      </div>
    </Card>
  );
}

// ---- step 3: assign ----

function planProblems(plan: Plan): string {
  if (plan.shares.some((s) => !s.share_id)) return "Choose a share for each assignment, or remove it.";
  if (plan.shares.some((s) => !s.path.trim())) return "Enter a local folder for each share.";
  if (new Set(plan.shares.map((s) => s.share_id)).size !== plan.shares.length) return "Each share can be assigned once.";
  if (new Set(plan.shares.map((s) => s.path.trim().toLowerCase())).size !== plan.shares.length) return "Use a separate folder for each share.";
  return "";
}

function Assign({
  node,
  plan,
  setPlan,
  labels,
  onBack,
  onNext,
}: {
  node: NodeIdentity;
  plan: Plan;
  setPlan: (f: (p: Plan) => Plan) => void;
  labels: Labels;
  onBack: () => void;
  onNext: () => void;
}) {
  const [tried, setTried] = useState(false);
  const win = node.platform.os === "windows";
  const siteOpts: ComboOption[] = [{ value: "", label: "No site" }, ...labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.description ?? "" }))];
  const groupOpts: ComboOption[] = labels.groups.map((g) => ({ value: g.id, label: g.name }));
  const shareOpts: ComboOption[] = labels.shares.map((s) => ({ value: s.id, label: s.name, hint: s.paused ? "paused" : "" }));
  const row = (i: number, patch: Partial<ShareRow>) => setPlan((p) => ({ ...p, shares: p.shares.map((s, j) => (j === i ? { ...s, ...patch } : s)) }));
  const problem = planProblems(plan);
  return (
    <Card title="Server settings">
      <form
        className="sv-form"
        onSubmit={(e) => {
          e.preventDefault();
          setTried(true);
          if (!problem) onNext();
        }}
      >
        <div className="sv-grid">
          <Field label="Site">{(p) => <Combobox id={p.id} value={plan.siteId} options={siteOpts} onChange={(v) => setPlan((x) => ({ ...x, siteId: v }))} placeholder="Search sites" />}</Field>
          <Field label="Groups">
            {(p) => <MultiPick id={p.id} label="groups" values={plan.groupIds} options={groupOpts} onChange={(v) => setPlan((x) => ({ ...x, groupIds: v }))} placeholder="Search groups to add" />}
          </Field>
        </div>
        <h3 className="sv-sub">Share assignments</h3>
        {plan.shares.length ? (
          <ul className="sv-list" aria-label="Share assignments">
            {plan.shares.map((s, i) => (
              <li key={i} className="sv-row">
                <div className="sv-grid" style={{ flex: "1 1 520px" }}>
                  <Field label={`Share ${i + 1}`}>{(p) => <Combobox id={p.id} value={s.share_id} options={shareOpts} onChange={(v) => row(i, { share_id: v })} placeholder="Search shares" />}</Field>
                  <Field label="Role">
                    {(p) => (
                      <select {...p} value={s.role} onChange={(e) => row(i, { role: e.target.value as ShareRole })}>
                        {(Object.keys(roleText) as ShareRole[]).map((r) => (
                          <option key={r} value={r}>
                            {roleText[r]}
                          </option>
                        ))}
                      </select>
                    )}
                  </Field>
                  <Field label="Local folder">{(p) => <input {...p} className="mono" value={s.path} autoComplete="off" spellCheck={false} onChange={(e) => row(i, { path: e.target.value })} />}</Field>
                </div>
                <button type="button" aria-label={`Remove share assignment ${i + 1}`} onClick={() => setPlan((p) => ({ ...p, shares: p.shares.filter((_, j) => j !== i) }))}>
                  Remove
                </button>
              </li>
            ))}
          </ul>
        ) : (
          <p className="muted">No shares assigned. The server joins no share until you add it to one.</p>
        )}
        <div className="actions">
          <button
            type="button"
            disabled={plan.shares.length >= 16 || labels.shares.length === 0}
            onClick={() => setPlan((p) => ({ ...p, shares: [...p.shares, { share_id: "", role: "receive_only", path: win ? "D:\\eridian\\" : "/srv/eridian/" }] }))}
          >
            Add share assignment
          </button>
        </div>
        <p className="muted">Site and group policies apply automatically. Membership never publishes content; services do.</p>
        {tried && problem ? (
          <p className="bad-text" role="alert">
            {problem}
          </p>
        ) : null}
        <div className="sv-nav">
          <button type="button" onClick={onBack}>
            Back
          </button>
          <button type="submit" className="primary">
            Review enrollment
          </button>
        </div>
      </form>
    </Card>
  );
}

// ---- step 4: review and approve ----

function Review({
  node,
  mode,
  job,
  plan,
  setPlan,
  labels,
  busy,
  onBack,
  onApprove,
}: {
  node: NodeIdentity;
  mode: Mode;
  job: RemoteEnrollment | null;
  plan: Plan;
  setPlan: (f: (p: Plan) => Plan) => void;
  labels: Labels;
  busy: boolean;
  onBack: () => void;
  onApprove: () => void;
}) {
  return (
    <Card title="Review enrollment">
      <div className="sv-form">
        <Proof node={node} mode={mode} job={job} />
        <Pairs
          label="Enrollment"
          rows={[
            ["Site", plan.siteId ? labels.siteName(plan.siteId) : "No site"],
            ["Groups", plan.groupIds.length ? plan.groupIds.map(labels.groupName).join(", ") : "None"],
            ...plan.shares.map((s, i): [string, string] => [`Share ${i + 1}`, `${labels.shareName(s.share_id)} · ${roleText[s.role]} · ${s.path.trim()}`]),
            plan.shares.length ? null : ["Shares", "None"],
          ]}
        />
        <fieldset className="sv-radio">
          <legend>After approval</legend>
          <label>
            <input type="radio" name="sv-release" checked={!plan.release} onChange={() => setPlan((p) => ({ ...p, release: false }))} />
            <span>
              <b>Keep delivery disabled</b>
              <br />
              <span className="muted">The server syncs its shares but serves no traffic until you release it.</span>
            </span>
          </label>
          <label>
            <input type="radio" name="sv-release" checked={plan.release} onChange={() => setPlan((p) => ({ ...p, release: true }))} />
            <span>
              <b>Release for delivery</b>
              <br />
              <span className="muted">Services that target its site, groups or the server may use it as soon as their share is present.</span>
            </span>
          </label>
        </fieldset>
        <div className="sv-nav">
          <button type="button" disabled={busy} onClick={onBack}>
            Back to settings
          </button>
          <button type="button" className="primary" disabled={busy} onClick={onApprove}>
            {busy ? "Approving…" : "Approve enrollment"}
          </button>
        </div>
      </div>
    </Card>
  );
}

function Status({ node, outcome, release }: { node: NodeIdentity; outcome: Outcome; release: boolean }) {
  const failed = outcome.failed;
  return (
    <Card title={failed ? "Enrollment incomplete" : "Server added"} actions={<StatusBadge tone={failed ? "bad" : "good"}>{failed ? "Needs attention" : "Approved"}</StatusBadge>}>
      <div className="sv-form">
        <ul className="sv-checks" aria-label="Steps completed">
          {outcome.done.map((d) => (
            <li key={d}>
              <span className="ok-text" aria-hidden="true">
                ✓
              </span>{" "}
              {d}
            </li>
          ))}
          {failed ? (
            <li className="bad-text" role="alert">
              ✕ {failed.what}: {failed.error.message}
            </li>
          ) : null}
        </ul>
        <p className="muted">
          {failed
            ? "Earlier steps were applied and are not undone. Finish the rest on the server page."
            : release
              ? "Lookups select it once its share is present and health checks pass."
              : "Delivery is disabled. Open the server and choose Release for delivery to allow eligible services."}
        </p>
        <div className="sv-nav">
          <a className="button" href={addServerLink()} onClick={linkHandler(addServerLink())}>
            Add another server
          </a>
          <a className="button primary" href={nodePath(node.id)} onClick={linkHandler(nodePath(node.id))}>
            Open server
          </a>
        </div>
      </div>
    </Card>
  );
}
