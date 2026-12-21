// Reachability (card PD1). The controller may sit on a private network
// that nothing can dial into: each server says who opens its control
// connection (it dials the controller, or the controller dials its control
// listener), where it is reached on the LAN and from the internet per
// port, and which controller URLs it uses. Addresses the controller only
// guessed from a connection's source are flagged. ReachEnrollPanel starts
// enrollments the controller performs by dialing a server.

import { useCallback, useEffect, useId, useRef, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { Field, InlineError, toApiError } from "../setup";
import { Card, DataTable, ReviewDialog, StatusBadge, type Column, type ReviewChange, type Tone } from "../ui";
import { ago, ConfirmButton, nodePath, usePoll, when, type Labels } from "./common";
import { Pairs } from "./parts";
import {
  draftErrors,
  enrollStateText,
  fromText,
  groupChanges,
  groupDraft,
  modeText,
  REACH_ROLES,
  reachApi,
  roleText,
  sameDraft,
  toDraft,
  type NodeReach,
  type ReachAddress,
  type ReachDirection,
  type ReachDraft,
  type ReachEnrollment,
  type ReachMode,
  type ReachReported,
  type ReachStatus,
  type LinkMode,
  type PeerLink,
} from "./reach";
import type { Exposure } from "../api/types";

function lastOK(d: ReachDirection, none: string) {
  return d.last_ok ? <span title={when(d.last_ok)}>{ago(d.last_ok)}</span> : <span className="muted">{none}</span>;
}

function addrText(a: ReachAddress) {
  return [a.lan ? `LAN ${a.lan}` : "", a.public ? `public ${a.public}` : ""].filter(Boolean).join(" · ");
}

// ---- card PD3: exposure and peer link directions ----

function exposureText(e?: Exposure): string {
  return e === "internal" ? "Internal (private-network clients only)" : e === "public" ? "Public" : "Group or site setting";
}

function exposureChoice(e: "" | Exposure, st: ReachStatus): string {
  return e ? exposureText(e) : `Inherit (now ${exposureText(st.record.exposure ? undefined : st.exposure).toLowerCase()})`;
}

const linkText: Record<LinkMode, string> = { direct: "Direct", reverse: "Reversed", none: "No path" };
const linkTone: Record<LinkMode, Tone> = { direct: "good", reverse: "warn", none: "bad" };

/** Links of this server that are not plain direct pulls: reversed (the serving side dials) or impossible. */
function LinksTable({ links }: { links: PeerLink[] }) {
  const cols: Column<PeerLink>[] = [
    {
      id: "peer",
      header: "Peer",
      rowHeader: true,
      cell: (l) => (
        <a
          className="mono"
          style={{ whiteSpace: "nowrap" }}
          title={l.peer_id}
          aria-label={`Server ${l.peer_id}`}
          href={nodePath(l.peer_id)}
          onClick={linkHandler(nodePath(l.peer_id))}
        >
          {l.peer_id.length > 14 ? `${l.peer_id.slice(0, 13)}…` : l.peer_id}
        </a>
      ),
    },
    {
      id: "pull",
      header: "This server pulls",
      cell: (l) => <StatusBadge tone={linkTone[l.pull ?? "direct"]}>{linkText[l.pull ?? "direct"]}</StatusBadge>,
    },
    {
      id: "serve",
      header: "Peer pulls from it",
      cell: (l) => <StatusBadge tone={linkTone[l.serve ?? "direct"]}>{linkText[l.serve ?? "direct"]}</StatusBadge>,
    },
    { id: "address", header: "Dials", cell: (l) => (l.address ? <span className="mono reach-addr">{l.address}</span> : <span className="muted">—</span>) },
    { id: "reason", header: "Why", cell: (l) => <span className="small reach-why">{l.reason ?? ""}</span> },
  ];
  const none = links.filter((l) => l.pull === "none" || l.serve === "none").length;
  return (
    <>
      <h3 className="sv-sub">Peer links</h3>
      <p className="field-hint">
        Replication and lookup reads normally dial the serving server. When only the other side can connect (private networks dial out
        only), the serving server dials instead and answers over that connection.
      </p>
      {none ? (
        <p className="notice notice-bad" role="note">
          {none} peer{none === 1 ? " has" : "s have"} no network path to this server in either direction: set a public address on one
          side, or move them onto the same network.
        </p>
      ) : null}
      <DataTable
        caption="Peer links"
        columns={cols}
        rows={links}
        rowKey={(l) => l.peer_id}
        compact
        empty={<p className="muted">Every link is direct: each server dials the one it pulls from.</p>}
      />
    </>
  );
}

/** One server's reachability: state, addresses in use and the editor. version: reload when it changes. */
export function NodeReachPanel({ id, edit, labels, version }: { id: string; edit: boolean; labels: Labels; version?: string }) {
  const [st, setSt] = useState<ReachStatus | null>(null);
  const [err, setErr] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const s = await reachApi.status(id, signal);
        if (signal?.aborted) return;
        setSt(s);
        setErr(null);
      } catch (e) {
        if (!signal?.aborted) setErr(toApiError(e));
      }
    },
    [id],
  );
  useEffect(() => {
    const ctl = new AbortController();
    setSt(null);
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  const first = useRef(true);
  useEffect(() => {
    if (first.current) {
      first.current = false;
      return;
    }
    void load();
  }, [version, load]);

  const cd = st?.controller_dials;
  const tone: Tone = !st ? "muted" : st.mode === "controller_dials" ? (cd?.connections ? "good" : "bad") : "muted";
  return (
    <Card
      title="Reachability"
      actions={st ? <StatusBadge tone={tone}>{modeText[st.mode]}</StatusBadge> : undefined}
      className="reach-card"
    >
      {err && !st ? <ErrorState error={err} onRetry={() => void load()} /> : null}
      {!st && !err ? <Loading label="Loading reachability" /> : null}
      {st ? (
        <>
          <Pairs
            label="Reachability"
            rows={[
              ["Control connection", <>{modeText[st.mode]} <span className="muted">· {fromText(st.mode_from, labels.groupName)}</span></>],
              st.control_listen ? ["Control listener", <span className="mono">{st.control_listen}</span>] : null,
              ["Server → controller", lastOK(st.node_dials, "No connection from the server")],
              st.mode === "controller_dials" || cd?.last_attempt
                ? [
                    "Controller → server",
                    <>
                      {lastOK(st.controller_dials, "Not connected yet")}
                      {cd ? <span className="muted"> · {cd.connections} open</span> : null}
                      {cd?.address ? <span className="muted mono"> · {cd.address}</span> : null}
                    </>,
                  ]
                : null,
              cd?.last_error
                ? [
                    "Last dial error",
                    <span className="bad-text">
                      {cd.last_error}
                      {cd.failures ? ` (${cd.failures} in a row)` : ""}
                    </span>,
                  ]
                : null,
              [
                "Controller URLs",
                st.controller_urls.length ? (
                  <>
                    <span className="mono">{st.controller_urls.join(", ")}</span>
                    <span className="muted"> · {fromText(st.controller_urls_from, labels.groupName)}</span>
                  </>
                ) : (
                  <span className="muted">The one it enrolled with</span>
                ),
              ],
              [
                "Network",
                st.on_lan ? (
                  <span title="It dials the controller or has a LAN address: it is on the controller's private network.">Private network (with the controller)</span>
                ) : (
                  <span title="The controller dials it and it has no LAN address: it is reached over the internet.">Internet (off the controller's network)</span>
                ),
              ],
              [
                "Edge exposure",
                <>
                  {exposureText(st.exposure)} <span className="muted">· {fromText(st.exposure_from, labels.groupName)}</span>
                </>,
              ],
            ]}
          />
          <InUse rows={st.reported} />
          <LinksTable links={st.peer_links ?? []} />
          {done ? (
            <p className="ok-line" role="status">
              {done}
            </p>
          ) : null}
          {edit ? <Editor key={st.record.revision} st={st} labels={labels} reload={() => load()} setDone={setDone} /> : null}
        </>
      ) : null}
    </Card>
  );
}

function InUse({ rows }: { rows: ReachReported[] }) {
  const cols: Column<ReachReported>[] = [
    { id: "role", header: "Port", cell: (r) => roleText[r.role] ?? r.role, rowHeader: true },
    { id: "address", header: "Address in use", cell: (r) => <span className="mono reach-addr">{r.address}</span> },
    {
      id: "source",
      header: "Source",
      cell: (r) =>
        r.guessed ? (
          <span title="The controller took the host from the connection's source address. Set the address explicitly below.">
            <StatusBadge tone="warn">Guessed</StatusBadge>
          </span>
        ) : (
          <span title="Set for this server, or configured with a specific host on the server.">
            <StatusBadge tone="good">Explicit</StatusBadge>
          </span>
        ),
    },
  ];
  const guessed = rows.filter((r) => r.guessed).length;
  return (
    <>
      <h3 className="sv-sub">Addresses in use</h3>
      {guessed ? (
        <p className="notice notice-warn" role="note">
          {guessed} address{guessed === 1 ? " was" : "es were"} guessed from the connection's source address. Behind NAT or a proxy that can
          be wrong: set the LAN and public addresses below.
        </p>
      ) : null}
      <DataTable caption="Addresses in use" columns={cols} rows={rows} rowKey={(r) => r.role} compact empty={<p className="muted">No addresses reported yet.</p>} />
    </>
  );
}

function Editor({ st, labels, reload, setDone }: { st: ReachStatus; labels: Labels; reload: () => Promise<void>; setDone: (s: string) => void }) {
  const rec = st.record;
  const [draft, setDraft] = useState<ReachDraft>(() => toDraft(rec));
  const [open, setOpen] = useState(false);
  const [review, setReview] = useState<"save" | "clear" | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const errs = draftErrors(draft, "node");
  const origin = toDraft(rec);
  const dirty = !sameDraft(draft, origin);
  const formId = useId();

  const setAddr = (i: number, a: Partial<ReachAddress>) => {
    const next = draft.addresses.map((x, j) => (j === i ? { ...x, ...a } : x));
    setDraft({ ...draft, addresses: next });
    setDone("");
  };
  const free = REACH_ROLES.filter((r) => !draft.addresses.some((a) => a.role === r));
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (Object.keys(errs).length || !dirty) return;
    setError(null);
    setReview("save");
  };
  const apply = async () => {
    setBusy(true);
    setError(null);
    try {
      if (review === "clear") await reachApi.clear("nodes", st.node_id, rec.revision);
      else await reachApi.put("nodes", st.node_id, rec.revision, draft);
      setDone(
        review === "clear"
          ? "Reset: this server inherits its group's reachability."
          : "Saved. Control connection, peer link directions and lookups follow within seconds.",
      );
      setReview(null);
      setOpen(false);
      await reload();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };

  const modeLabel = (m: "" | ReachMode) => (m ? modeText[m] : `Inherit (${modeText[st.mode]})`);
  const changes: ReviewChange[] = [];
  if (draft.mode !== origin.mode) changes.push({ label: "Control connection", before: modeLabel(origin.mode), after: modeLabel(draft.mode) });
  for (const r of REACH_ROLES) {
    const b = origin.addresses.find((a) => a.role === r);
    const a = draft.addresses.find((x) => x.role === r);
    const bt = b ? addrText(b) : "";
    const at = a ? addrText(a) : "";
    if (bt !== at) changes.push({ label: roleText[r], before: bt || "Not set", after: at || "Not set" });
  }
  if (origin.urls.join() !== draft.urls.join()) {
    changes.push({ label: "Controller URLs", before: origin.urls.join(", ") || "Inherit", after: draft.urls.filter(Boolean).join(", ") || "Inherit" });
  }
  if ((origin.exposure ?? "") !== (draft.exposure ?? "")) {
    changes.push({ label: "Edge exposure", before: exposureChoice(origin.exposure ?? "", st), after: exposureChoice(draft.exposure ?? "", st) });
  }
  const moving = draft.mode !== origin.mode || changes.some((c) => c.label === roleText.control || c.label === "Controller URLs");

  return (
    <div className="reach-edit">
      {!open ? (
        <div className="sv-card-foot">
          <button type="button" onClick={() => setOpen(true)}>
            Edit reachability
          </button>
          {rec.revision > 0 ? (
            <button type="button" onClick={() => setReview("clear")}>
              Reset to inherited
            </button>
          ) : null}
        </div>
      ) : (
        <form id={formId} className="sv-form stack" onSubmit={submit} aria-label="Edit reachability">
          <Field label="Who opens the control connection" hint={`Inherit uses the server's groups, else the server dials (now: ${fromText(st.mode_from, labels.groupName)}).`}>
            {(p) => (
              <select {...p} value={draft.mode} onChange={(e) => setDraft({ ...draft, mode: e.target.value as "" | ReachMode })}>
                <option value="">Inherit ({modeText[st.mode]})</option>
                <option value="node_dials">{modeText.node_dials}</option>
                <option value="controller_dials">{modeText.controller_dials}</option>
              </select>
            )}
          </Field>
          <Field
            label="Edge exposure"
            hint="Internal edges serve only clients on private networks: lookups never send public clients to them. Inherit uses the server's groups, then its site."
          >
            {(p) => (
              <select {...p} value={draft.exposure ?? ""} onChange={(e) => setDraft({ ...draft, exposure: e.target.value as ReachDraft["exposure"] })}>
                <option value="">Inherit ({exposureText(st.record.exposure ? undefined : st.exposure)})</option>
                <option value="public">Public</option>
                <option value="internal">Internal</option>
              </select>
            )}
          </Field>
          <fieldset className="reach-addrs">
            <legend>Advertised addresses</legend>
            <p className="field-hint">
              The controller and LAN peers use the LAN address, others the public one. The control listener address is required when the
              controller dials.
            </p>
            {errs["addresses"] ? <p className="field-error">{errs["addresses"]}</p> : null}
            {draft.addresses.map((a, i) => (
              <div key={i} className="reach-addr-row" role="group" aria-label={`${roleText[a.role]} address`}>
                <Field label="Port" error={errs[`addresses.${i}.role`]}>
                  {(p) => (
                    <select {...p} value={a.role} onChange={(e) => setAddr(i, { role: e.target.value as ReachAddress["role"] })}>
                      {REACH_ROLES.filter((r) => r === a.role || free.includes(r)).map((r) => (
                        <option key={r} value={r}>
                          {roleText[r]}
                        </option>
                      ))}
                    </select>
                  )}
                </Field>
                <Field label="LAN host:port" error={errs[`addresses.${i}.lan`]}>
                  {(p) => <input {...p} className="mono" value={a.lan ?? ""} placeholder="10.0.0.5:7405" onChange={(e) => setAddr(i, { lan: e.target.value })} />}
                </Field>
                <Field label="Public host:port" error={errs[`addresses.${i}.public`]}>
                  {(p) => <input {...p} className="mono" value={a.public ?? ""} placeholder="203.0.113.9:7405" onChange={(e) => setAddr(i, { public: e.target.value })} />}
                </Field>
                <button
                  type="button"
                  className="reach-remove"
                  aria-label={`Remove the ${roleText[a.role]} address`}
                  onClick={() => setDraft({ ...draft, addresses: draft.addresses.filter((_, j) => j !== i) })}
                >
                  Remove
                </button>
              </div>
            ))}
            {free.length ? (
              <button type="button" onClick={() => setDraft({ ...draft, addresses: [...draft.addresses, { role: free[0]!, lan: "", public: "" }] })}>
                Add address
              </button>
            ) : null}
          </fieldset>
          <fieldset className="reach-urls">
            <legend>Controller URLs (split horizon)</legend>
            <p className="field-hint">The controller node listener URLs this server uses, preferred first. Empty inherits.</p>
            {errs["urls"] ? <p className="field-error">{errs["urls"]}</p> : null}
            {draft.urls.map((u, i) => (
              <div key={i} className="form-row">
                <Field label={`URL ${i + 1}`} error={errs[`urls.${i}`]}>
                  {(p) => (
                    <input
                      {...p}
                      className="mono"
                      value={u}
                      placeholder="https://eridian.lan:7404"
                      onChange={(e) => setDraft({ ...draft, urls: draft.urls.map((x, j) => (j === i ? e.target.value : x)) })}
                    />
                  )}
                </Field>
                <button type="button" aria-label={`Remove URL ${i + 1}`} onClick={() => setDraft({ ...draft, urls: draft.urls.filter((_, j) => j !== i) })}>
                  Remove
                </button>
              </div>
            ))}
            {draft.urls.length < 4 ? (
              <button type="button" onClick={() => setDraft({ ...draft, urls: [...draft.urls, ""] })}>
                Add URL
              </button>
            ) : null}
          </fieldset>
          <div className="actions">
            <button type="submit" className="primary" disabled={!dirty || Object.keys(errs).length > 0}>
              Review changes
            </button>
            <button
              type="button"
              onClick={() => {
                setDraft(origin);
                setOpen(false);
              }}
            >
              Cancel
            </button>
          </div>
        </form>
      )}
      {review === null ? <InlineError error={error} /> : null}
      <ReviewDialog
        open={review !== null}
        title={review === "clear" ? "Reset reachability" : "Change reachability"}
        changes={review === "clear" ? [{ label: "Record", before: "Set for this server", after: "Inherited" }] : changes}
        impact={
          moving || review === "clear" ? (
            <p>
              The control connection moves: who dials and where. A wrong address or URL cuts the server off the controller until it is
              corrected. Delivery and replication keep running meanwhile.
            </p>
          ) : (
            <p>
              Addresses take effect with the server's next heartbeat; peer link directions (who dials for replication and lookup reads)
              and edge exposure follow with the next snapshots.
            </p>
          )
        }
        confirmLabel={review === "clear" ? "Reset" : "Apply"}
        danger={moving || review === "clear"}
        busy={busy}
        error={error ? error.message : undefined}
        onConfirm={() => void apply()}
        onClose={() => setReview(null)}
      />
    </div>
  );
}

const enrollTone = (s: ReachEnrollment["state"]): Tone => (s === "enrolled" ? "good" : s === "dialing" ? "warn" : "muted");

/** Enroll a preinstalled server by dialing its control listener (no server → controller connection needed). */
export function ReachEnrollPanel({ edit, labels }: { edit: boolean; labels: Labels }) {
  const [list, setList] = useState<ReachEnrollment[] | null>(null);
  const [pin, setPin] = useState("");
  const [error, setError] = useState<ApiError | null>(null);
  const [form, setForm] = useState({ address: "", public: false, host_key: "", name: "", group_ids: [] as string[] });
  const [add, setAdd] = useState("");
  const [busy, setBusy] = useState(false);
  const [formErr, setFormErr] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");
  const load = useCallback(() => {
    reachApi.enrollments().then(
      (l) => {
        setList(l.items);
        setPin(l.ca_pin);
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  }, []);
  useEffect(load, [load]);
  usePoll(load, 5_000);

  const addrOK = /^(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9.-]+):([0-9]{1,5})$/.test(form.address.trim());
  const keyOK = !form.host_key.trim() || /^sha256:[0-9a-f]{64}$/i.test(form.host_key.trim());
  const start = async (e: FormEvent) => {
    e.preventDefault();
    if (!addrOK || !keyOK) return;
    setBusy(true);
    setFormErr(null);
    try {
      const r = await reachApi.startEnrollment(form);
      setNotice(`The controller now dials ${r.address}. The server appears as pending once it enrolled.`);
      setForm({ address: "", public: false, host_key: "", name: "", group_ids: [] });
      load();
    } catch (err) {
      setFormErr(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const cancel = async (id: string) => {
    try {
      await reachApi.cancelEnrollment(id);
    } catch (err) {
      setError(toApiError(err));
    }
    load();
  };
  const groupOptions = labels.groups.filter((g) => !form.group_ids.includes(g.id)).map((g) => ({ value: g.id, label: g.name }));
  const shown = (list ?? []).slice(0, 20);

  return (
    <Card title="Controller dials the server" level={3} meta={list ? `${(list ?? []).filter((x) => x.state === "dialing").length} dialing` : undefined}>
      <p className="muted">
        For a controller on a private network: the server runs a control listener and pins this cluster's CA. The controller connects to
        it, hands over the invitation and collects the server's key; the server never connects to the controller.
      </p>
      {pin ? (
        <div className="reach-config">
          <p className="field-hint">In the server's configuration (instead of controller_url):</p>
          <pre className="mono" aria-label="Server configuration for a controller-dialed server">
            {`"control_listener": {\n  "listen": ":7405",\n  "controller_ca": "${pin}"\n}`}
          </pre>
        </div>
      ) : null}
      {edit ? (
        <form className="sv-form stack" onSubmit={start} aria-label="Enroll by dialing a server">
          <div className="form-row">
            <Field label="Control listener host:port" error={form.address && !addrOK ? "Use host:port, for example 203.0.113.9:7405." : undefined}>
              {(p) => <input {...p} className="mono" required value={form.address} placeholder="203.0.113.9:7405" onChange={(e) => setForm({ ...form, address: e.target.value })} />}
            </Field>
            <label className="inline-check">
              <input type="checkbox" checked={form.public} onChange={(e) => setForm({ ...form, public: e.target.checked })} /> Public address
            </label>
          </div>
          <Field label="Server key (optional)" hint="sha256 fingerprint from `eridian identity` on the server; without it, confirm the fingerprint at approval." error={keyOK ? undefined : "Use sha256:<64 hex>."}>
            {(p) => <input {...p} className="mono" value={form.host_key} placeholder="sha256:…" onChange={(e) => setForm({ ...form, host_key: e.target.value })} />}
          </Field>
          <Field label="Name (optional)">{(p) => <input {...p} value={form.name} maxLength={128} onChange={(e) => setForm({ ...form, name: e.target.value })} />}</Field>
          {form.group_ids.length ? (
            <ul className="chips chips-edit" aria-label="Groups to join">
              {form.group_ids.map((g) => (
                <li key={g}>
                  {labels.groupName(g)}
                  <button type="button" className="chip-x" aria-label={`Remove ${labels.groupName(g)}`} onClick={() => setForm({ ...form, group_ids: form.group_ids.filter((x) => x !== g) })}>
                    ×
                  </button>
                </li>
              ))}
            </ul>
          ) : null}
          {groupOptions.length ? (
            <div className="form-row">
              <Field label="Join group (optional)">{(p) => <Combobox id={p.id} value={add} options={groupOptions} onChange={setAdd} placeholder="Search groups" />}</Field>
              <button
                type="button"
                disabled={!add}
                onClick={() => {
                  setForm({ ...form, group_ids: [...form.group_ids, add] });
                  setAdd("");
                }}
              >
                Add
              </button>
            </div>
          ) : null}
          <InlineError error={formErr} />
          {notice ? (
            <p className="ok-line" role="status">
              {notice}
            </p>
          ) : null}
          <div className="actions">
            <button type="submit" className="primary" disabled={busy || !addrOK || !keyOK}>
              Dial and enroll
            </button>
          </div>
        </form>
      ) : null}
      {error ? <ErrorState error={error} onRetry={load} /> : null}
      {!list && !error ? <Loading label="Loading enrollments" /> : null}
      {shown.length ? (
        <ul className="sv-list" aria-label="Controller-dialed enrollments">
          {shown.map((e) => (
            <li key={e.id} className="sv-row">
              <div className="sv-row-main">
                <b className="mono">{e.address}</b> {e.name ? <span className="muted">· {e.name}</span> : null}
                <p className="muted">
                  {e.state === "dialing"
                    ? e.dial.last_error
                      ? `Last attempt ${ago(e.dial.last_attempt ?? e.created_at)}: ${e.dial.last_error}`
                      : e.dial.last_ok
                        ? `Connected ${ago(e.dial.last_ok)}`
                        : `Started ${ago(e.created_at)}`
                    : `Started ${when(e.created_at)}`}
                  {e.fingerprint ? <span className="mono"> · {e.fingerprint.slice(0, 19)}…</span> : null}
                </p>
              </div>
              <div className="sv-row-side">
                <StatusBadge tone={enrollTone(e.state)}>{enrollStateText[e.state]}</StatusBadge>
                {e.node_id ? (
                  <a className="button" href={nodePath(e.node_id)} onClick={linkHandler(nodePath(e.node_id))}>
                    Open server
                  </a>
                ) : null}
                {edit && e.state === "dialing" ? (
                  <ConfirmButton label="Cancel" name={`Cancel dialing ${e.address}`} confirmLabel="Stop dialing" message="The invitation is revoked." onConfirm={() => void cancel(e.id)} />
                ) : null}
              </div>
            </li>
          ))}
        </ul>
      ) : list ? (
        <p className="muted">No controller-dialed enrollments yet.</p>
      ) : null}
    </Card>
  );
}

/**
 * One group's reachability record (card PD1 gap): who opens member servers'
 * control connections and which controller URLs they use (split horizon).
 * Addresses are per server, never per group. A server's own record wins
 * over its groups'.
 */
export function GroupReachPanel({ id, name, edit }: { id: string; name: string; edit: boolean }) {
  const [rec, setRec] = useState<NodeReach | null>(null);
  const [err, setErr] = useState<ApiError | null>(null);
  const [draft, setDraft] = useState<ReachDraft>({ mode: "", addresses: [], urls: [] });
  const [review, setReview] = useState<"save" | "clear" | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  const headId = useId();
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const r = await reachApi.group(id, signal);
        if (signal?.aborted) return;
        setRec(r);
        setDraft(groupDraft(r));
        setErr(null);
      } catch (e) {
        if (!signal?.aborted) setErr(toApiError(e));
      }
    },
    [id],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);

  const origin = rec ? groupDraft(rec) : draft;
  const errs = draftErrors(draft, "group");
  const changes = groupChanges(origin, draft);
  const dirty = changes.length > 0;
  const apply = async () => {
    if (!rec) return;
    setBusy(true);
    setError(null);
    try {
      if (review === "clear") await reachApi.clear("groups", id, rec.revision);
      else await reachApi.put("groups", id, rec.revision, draft);
      setDone(review === "clear" ? "Reset: member servers inherit again." : "Saved. Member servers follow within seconds.");
      setReview(null);
      await load();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!dirty || Object.keys(errs).length) return;
    setError(null);
    setDone("");
    setReview("save");
  };
  const toCtl = draft.mode === "controller_dials" && origin.mode !== "controller_dials";

  return (
    <section className="panel stack reach-group" aria-labelledby={headId}>
      <h2 id={headId}>Reachability · {name}</h2>
      <p className="muted small">
        Who opens member servers' control connections and which controller URLs they use. A server's own setting wins; addresses are set per
        server.
      </p>
      {err && !rec ? <ErrorState error={err} onRetry={() => void load()} /> : null}
      {!rec && !err ? <Loading label="Loading reachability" /> : null}
      {rec ? (
        <form className="sv-form stack" onSubmit={submit} aria-label={`Reachability for ${name}`}>
          <Field label="Who opens the control connection" hint="Inherit: each server's own setting, else the server dials.">
            {(p) => (
              <select
                {...p}
                value={draft.mode}
                disabled={!edit}
                onChange={(e) => {
                  setDraft({ ...draft, mode: e.target.value as "" | ReachMode });
                  setDone("");
                }}
              >
                <option value="">Inherit</option>
                <option value="node_dials">{modeText.node_dials}</option>
                <option value="controller_dials">{modeText.controller_dials}</option>
              </select>
            )}
          </Field>
          <Field label="Edge exposure" hint="Internal edges serve only clients on private networks. Inherit: each server's own setting, else its site's.">
            {(p) => (
              <select
                {...p}
                value={draft.exposure ?? ""}
                disabled={!edit}
                onChange={(e) => {
                  setDraft({ ...draft, exposure: e.target.value as ReachDraft["exposure"] });
                  setDone("");
                }}
              >
                <option value="">Inherit</option>
                <option value="public">Public</option>
                <option value="internal">Internal</option>
              </select>
            )}
          </Field>
          <fieldset className="reach-urls" disabled={!edit}>
            <legend>Controller URLs (split horizon)</legend>
            <p className="field-hint">The controller node listener URLs member servers use, preferred first. Empty inherits.</p>
            {errs["urls"] ? <p className="field-error">{errs["urls"]}</p> : null}
            {draft.urls.map((u, i) => (
              <div key={i} className="form-row">
                <Field label={`URL ${i + 1}`} error={errs[`urls.${i}`]}>
                  {(p) => (
                    <input
                      {...p}
                      className="mono"
                      value={u}
                      placeholder="https://eridian.lan:7404"
                      onChange={(e) => setDraft({ ...draft, urls: draft.urls.map((x, j) => (j === i ? e.target.value : x)) })}
                    />
                  )}
                </Field>
                <button type="button" aria-label={`Remove URL ${i + 1}`} onClick={() => setDraft({ ...draft, urls: draft.urls.filter((_, j) => j !== i) })}>
                  Remove
                </button>
              </div>
            ))}
            {draft.urls.length < 4 ? (
              <button type="button" onClick={() => setDraft({ ...draft, urls: [...draft.urls, ""] })}>
                Add URL
              </button>
            ) : null}
          </fieldset>
          {done ? (
            <p className="ok-line" role="status">
              {done}
            </p>
          ) : null}
          {edit ? (
            <div className="actions">
              <button type="submit" className="primary" disabled={!dirty || Object.keys(errs).length > 0}>
                Review changes
              </button>
              {dirty ? (
                <button type="button" onClick={() => setDraft(origin)}>
                  Discard
                </button>
              ) : null}
              {rec.revision > 0 ? (
                <button
                  type="button"
                  onClick={() => {
                    setError(null);
                    setReview("clear");
                  }}
                >
                  Reset to inherited
                </button>
              ) : null}
            </div>
          ) : null}
          {review === null ? <InlineError error={error} /> : null}
        </form>
      ) : null}
      <ReviewDialog
        open={review !== null}
        title={review === "clear" ? `Reset reachability · ${name}` : `Change reachability · ${name}`}
        changes={review === "clear" ? [{ label: "Record", before: "Set for this group", after: "Inherited" }] : changes}
        impact={
          <>
            <p>
              Every member server without its own setting moves its control connection (who dials, where to). A wrong URL cuts them off the
              controller until corrected; delivery and replication keep running meanwhile.
            </p>
            {toCtl ? (
              <p className="notice notice-warn" role="note">
                The controller can only dial servers with a control listener address. Members without one stay on "server dials" and are
                flagged on their Reachability card.
              </p>
            ) : null}
          </>
        }
        confirmLabel={review === "clear" ? "Reset" : "Apply"}
        danger
        busy={busy}
        error={error ? error.message : undefined}
        onConfirm={() => void apply()}
        onClose={() => setReview(null)}
      />
    </section>
  );
}
