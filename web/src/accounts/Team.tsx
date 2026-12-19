// Team members (card 21 over card 20's API): invitations, member lifecycle
// (change access, disable, restore, remove), permission previews before
// any change, sessions, MFA reset, API credentials (card MCP3) and access
// history.

import { useMemo, useState, type FormEvent, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type { APICredential, Customer, EffectivePermissions, InvitationRequest, Session, TeamInvitation, User, UserRole, UserScope, UserUpdate } from "../api/types";
import { can } from "../access";
import { ErrorState, Loading } from "../components/States";
import { useApi } from "../hooks";
import { linkHandler, navigate } from "../router";
import { ConfirmButton, ago, when } from "../servers/common";
import { CopyButton, Field, InlineError, fieldError, toApiError } from "../setup";
import { Card, DataTable, Dialog, PageHeader, ReviewDialog, StatusBadge, useToast, type Column } from "../ui";
import "./accounts.css";
import { MemberCredentials } from "./ApiCredentials";
import { accountImpact } from "./credentials";
import { ACCOUNTS, browserOf, lastActiveOf, memberPath, roleText, scopeText } from "./model";
import { ActivityList, MultiPicker, Notice, PermissionDelta, PermissionList } from "./ui";

/** Customer names for scope pickers; empty when customers are not readable. */
function useCustomers(session: Session) {
  const [load] = useApi((signal) => (can(session, "customer.read") ? api.customers(signal) : Promise.resolve([] as Customer[])));
  const list = load.state === "ready" ? load.data : [];
  return useMemo(() => {
    const options = list.map((c) => ({ value: c.id, label: c.name, hint: c.id }));
    const name = (id: string) => list.find((c) => c.id === id)?.name ?? id;
    return { options, name };
  }, [list]);
}

const roleLabel: Record<UserRole, string> = { owner: "Owner", operator: "Operator", viewer: "Viewer" };

function AccessFields({
  role,
  scope,
  ids,
  setRole,
  setScope,
  setIds,
  options,
  disabled,
  error,
}: {
  role: UserRole;
  scope: UserScope;
  ids: string[];
  setRole: (r: UserRole) => void;
  setScope: (s: UserScope) => void;
  setIds: (ids: string[]) => void;
  options: { value: string; label: string; hint?: string }[];
  disabled?: boolean;
  error: ApiError | null;
}) {
  return (
    <>
      <div className="grid tight">
        <Field label="Role" hint={roleText[role]}>
          {(p) => (
            <select {...p} value={role} disabled={disabled} onChange={(e) => setRole(e.target.value as UserRole)}>
              <option value="viewer">Viewer</option>
              <option value="operator">Operator</option>
              <option value="owner">Owner</option>
            </select>
          )}
        </Field>
        <Field
          label="Scope"
          hint={role === "owner" ? "Owners always reach all infrastructure and every customer." : "Customer scope limits the role to selected customers and the services they own."}
        >
          {(p) => (
            <select {...p} value={role === "owner" ? "infrastructure" : scope} disabled={disabled || role === "owner"} onChange={(e) => setScope(e.target.value as UserScope)}>
              <option value="infrastructure">All infrastructure</option>
              <option value="customers">Selected customers</option>
            </select>
          )}
        </Field>
      </div>
      {role !== "owner" && scope === "customers" ? (
        <>
          <MultiPicker label="Customers" name="customer" values={ids} options={options} onChange={setIds} disabled={disabled} empty="Select at least one customer." />
          {fieldError(error, "customer_ids") ? <p className="field-error">{fieldError(error, "customer_ids")}</p> : null}
        </>
      ) : null}
    </>
  );
}

export function TeamView({ session }: { session: Session }) {
  const [load, reload] = useApi(async (signal) => {
    const [users, invitations] = await Promise.all([api.users(signal), api.teamInvitations(signal)]);
    users.sort((a, b) => (a.display_name || a.email).localeCompare(b.display_name || b.email));
    return { users, invitations };
  });
  const customers = useCustomers(session);
  const manage = can(session, "team.manage");
  const toast = useToast();
  const [inviting, setInviting] = useState(false);
  const [issued, setIssued] = useState<TeamInvitation | null>(null);
  const [row, setRow] = useState<{ kind: "permissions" | "status"; user: User } | null>(null);
  const [filter, setFilter] = useState("");
  const [error, setError] = useState<ApiError | null>(null);
  if (load.state === "loading") return <Loading label="Loading team" />;
  if (load.state === "error") return <ErrorState error={load.error} onRetry={reload} />;
  const { users, invitations } = load.data;
  const f = filter.trim().toLowerCase();
  const shown = f ? users.filter((u) => [u.display_name, u.email, u.id, u.role].some((x) => x.toLowerCase().includes(f))) : users;
  const pending = invitations.filter((i) => i.state === "pending");
  const past = invitations.filter((i) => i.state !== "pending").slice(0, 20);
  const revoke = async (inv: TeamInvitation) => {
    setError(null);
    try {
      await api.revokeTeamInvitation(inv.id);
      toast({ tone: "good", title: "Invitation revoked", detail: inv.email });
      reload();
    } catch (e) {
      setError(toApiError(e));
    }
  };
  const closeInvite = () => {
    setInviting(false);
    setIssued(null);
  };
  const columns: Column<User>[] = [
    {
      id: "member",
      header: "Member",
      rowHeader: true,
      cell: (u) => (
        <>
          <a href={memberPath(u.id)} onClick={linkHandler(memberPath(u.id))}>
            {u.display_name || u.email}
          </a>
          {u.id === session.user.id ? (
            <>
              {" "}
              <StatusBadge>You</StatusBadge>
            </>
          ) : null}
          <div className="muted small acct-sub">{u.email}</div>
        </>
      ),
    },
    {
      id: "role",
      header: "Role / scope",
      cell: (u) => (
        <>
          {roleLabel[u.role]}
          <div className="muted small acct-sub">{scopeText(u.scope, u.customer_ids, customers.name)}</div>
        </>
      ),
    },
    {
      id: "status",
      header: "Status / last active",
      cell: (u) => {
        const last = lastActiveOf(u);
        return (
          <>
            <div className="badges">
              <StatusBadge tone={u.status === "active" ? "good" : "bad"}>{u.status === "active" ? "Active" : "Disabled"}</StatusBadge>
              {u.mfa_enabled ? <StatusBadge tone="good">MFA</StatusBadge> : <StatusBadge>No MFA</StatusBadge>}
            </div>
            {last ? (
              <div className="muted small acct-sub" title={when(last)}>
                Active {ago(last)}
              </div>
            ) : null}
          </>
        );
      },
    },
    {
      id: "actions",
      header: "Actions",
      cell: (u) => {
        const who = u.display_name || u.email;
        return (
          <div className="actions acct-row-actions">
            <a className="button small-btn" href={memberPath(u.id)} onClick={linkHandler(memberPath(u.id))} aria-label={`Manage ${who}`}>
              Manage
            </a>
            <button type="button" className="small-btn" aria-label={`Permissions of ${who}`} onClick={() => setRow({ kind: "permissions", user: u })}>
              Permissions
            </button>
            {manage ? (
              <button
                type="button"
                className={`small-btn${u.status === "active" ? " danger" : ""}`}
                aria-label={`${u.status === "active" ? "Disable" : "Restore"} ${who}`}
                onClick={() => setRow({ kind: "status", user: u })}
              >
                {u.status === "active" ? "Disable" : "Restore"}
              </button>
            ) : null}
          </div>
        );
      },
    },
  ];
  return (
    <div className="stack wide">
      <div className="row-between">
        <div>
          <h2 id="area-team" tabIndex={-1}>
            Team members
          </h2>
          <p className="muted">Effective access = role, limited by scope, only while the account is active. Changes apply to live sessions at their next request.</p>
        </div>
        {manage ? (
          <button type="button" className="primary" onClick={() => setInviting(true)}>
            Invite member
          </button>
        ) : null}
      </div>
      {users.length > 8 ? (
        <Field label="Find member">{(p) => <input {...p} type="search" value={filter} onChange={(e) => setFilter(e.target.value)} />}</Field>
      ) : null}
      <Card flush label="Team members" className="acct-team">
        <DataTable caption="Team members" columns={columns} rows={shown} rowKey={(u) => u.id} empty={<p className="muted acct-pad">No member matches “{filter}”.</p>} />
      </Card>
      <Card title="Invitations" level={3} meta={`${pending.length} pending`}>
        <InlineError error={error} />
        {!pending.length && !past.length ? <p className="muted">No invitations.</p> : null}
        {pending.length || past.length ? (
          <ul className="label-list">
            {[...pending, ...past].map((i) => (
              <li key={i.id}>
                <div>
                  <strong>{i.email}</strong>{" "}
                  <StatusBadge tone={i.state === "pending" ? "warn" : i.state === "accepted" ? "good" : "muted"}>{i.state}</StatusBadge>
                  <div className="muted small">
                    {roleLabel[i.role]} · {scopeText(i.scope, i.customer_ids, customers.name)} ·{" "}
                    {i.state === "pending" ? `expires ${when(i.expires_at)}` : `created ${when(i.created_at)}`}
                  </div>
                </div>
                {manage && i.state === "pending" ? (
                  <div className="actions">
                    <ConfirmButton label="Revoke" name={`Revoke invitation for ${i.email}`} message={`The link for ${i.email} stops working.`} onConfirm={() => void revoke(i)} />
                  </div>
                ) : null}
              </li>
            ))}
          </ul>
        ) : null}
      </Card>
      {can(session, "audit.read") ? (
        <Card title="Team audit" level={3} meta="Newest first">
          <ActivityList label="team audit" fetch={(before, signal) => api.events({ subject_kind: "user" }, before, signal)} />
        </Card>
      ) : null}
      {/* The invitation link is shown once: only its Done button closes that view. */}
      {inviting ? (
        <Dialog open title={issued?.token ? "Invitation link" : "Invite member"} onClose={closeInvite} dismissible={!issued?.token}>
          <div className="acct-dialog">
            {issued?.token ? (
              <IssuedInvite inv={issued} onDone={closeInvite} />
            ) : (
              <InviteForm
                options={customers.options}
                customerName={customers.name}
                onCancel={closeInvite}
                onCreated={(inv) => {
                  setIssued(inv);
                  toast({ tone: "good", title: "Invitation created", detail: inv.email });
                  reload();
                }}
              />
            )}
          </div>
        </Dialog>
      ) : null}
      {row?.kind === "permissions" ? <PermissionsDialog u={row.user} customerName={customers.name} onClose={() => setRow(null)} /> : null}
      {row?.kind === "status" ? (
        <StatusDialog
          u={row.user}
          self={row.user.id === session.user.id}
          onClose={() => setRow(null)}
          onDone={(msg) => {
            setRow(null);
            toast({ tone: "good", title: msg, detail: row.user.email });
            reload();
          }}
        />
      ) : null}
    </div>
  );
}

/** Effective permissions of one member, read from the controller. */
function PermissionsDialog({ u, customerName, onClose }: { u: User; customerName: (id: string) => string; onClose: () => void }) {
  const [load, reload] = useApi((signal) => api.userPermissions(u.id, signal), [u.id]);
  return (
    <Dialog
      open
      title="Effective permissions"
      onClose={onClose}
      footer={
        <button type="button" onClick={onClose}>
          Close
        </button>
      }
    >
      <div className="acct-dialog stack">
        <p>
          <strong>{u.display_name || u.email}</strong>
          <span className="muted">
            {" "}
            · {roleLabel[u.role]} · {scopeText(u.scope, u.customer_ids, customerName)}
          </span>
        </p>
        {load.state === "loading" ? <Loading label="Loading permissions" /> : null}
        {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
        {load.state === "ready" ? <PermissionList eff={load.data} scopeLabel={scopeText(load.data.scope, load.data.customer_ids, customerName)} /> : null}
      </div>
    </Dialog>
  );
}

/**
 * Disable or restore from the table. The controller previews the change
 * first, so the only-owner refusal shows before anything is written.
 */
function StatusDialog({ u, self, onClose, onDone }: { u: User; self: boolean; onClose: () => void; onDone: (msg: string) => void }) {
  const next: User["status"] = u.status === "active" ? "disabled" : "active";
  const [load] = useApi(
    async (signal) => {
      const full = await api.user(u.id, signal);
      const upd: UserUpdate = {
        display_name: full.display_name,
        role: full.role,
        ...(full.role !== "owner" && full.scope === "customers" ? { scope: "customers" as const, customer_ids: full.customer_ids ?? [] } : { scope: "infrastructure" as const }),
        status: next,
      };
      const [cur, preview, creds] = await Promise.all([
        api.userPermissions(u.id, signal),
        api.previewUser(u.id, upd, signal),
        next === "disabled" ? api.userAPICredentials(u.id, signal).catch(() => undefined) : Promise.resolve(undefined),
      ]);
      return { full, upd, cur, preview, creds };
    },
    [u.id, next],
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const title = `${next === "disabled" ? "Disable" : "Restore"} ${u.display_name || u.email}`;
  if (load.state !== "ready") {
    const lastOwner = load.state === "error" && load.error.details?.reason === "last_owner";
    return (
      <Dialog
        open
        title={title}
        onClose={onClose}
        footer={
          <button type="button" onClick={onClose}>
            Close
          </button>
        }
      >
        {load.state === "loading" ? <Loading label="Checking the change" /> : null}
        {lastOwner ? (
          <p className="form-error" role="alert">
            This is the only active owner. Promote another member to owner first.
          </p>
        ) : load.state === "error" ? (
          <InlineError error={load.error} />
        ) : null}
      </Dialog>
    );
  }
  const { full, upd, cur, preview, creds } = load.data;
  const credImpact = next === "disabled" ? accountImpact(creds, "disable") : null;
  const confirm = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.updateUser(u.id, full.revision, upd);
      onDone(next === "disabled" ? "Member disabled; sessions ended" : "Member restored");
    } catch (e) {
      setError(toApiError(e));
      setBusy(false);
    }
  };
  return (
    <ReviewDialog
      open
      title={title}
      changes={[{ label: "Status", before: u.status === "active" ? "Active" : "Disabled", after: next === "active" ? "Active" : "Disabled" }]}
      impact={
        <div className="stack">
          <p>{u.email}</p>
          <PermissionDelta cur={cur} next={preview} />
          {next === "disabled" ? <p>All of this member's sessions end immediately and they cannot sign in.</p> : <p>The member can sign in again with their role and scope.</p>}
          {credImpact ? <p>{credImpact}</p> : null}
          {self ? <p className="bad-text">This is your own account; your current session follows the change at its next request.</p> : null}
        </div>
      }
      confirmLabel={next === "disabled" ? "Disable member" : "Restore member"}
      danger={next === "disabled"}
      busy={busy}
      error={error ? (error.details?.reason === "last_owner" ? "This is the only active owner. Promote another member to owner first." : error.message) : undefined}
      onConfirm={() => void confirm()}
      onClose={onClose}
    />
  );
}

function IssuedInvite({ inv, onDone }: { inv: TeamInvitation; onDone: () => void }) {
  const link = `${window.location.origin}/invite#token=${inv.token}`;
  return (
    <section className="stack" aria-labelledby="issued-h">
      <h3 id="issued-h">Invitation link for {inv.email}</h3>
      <p>Send this link privately. It is shown only now, works once and expires {when(inv.expires_at)}. No email is sent by Eridian.</p>
      <div className="cmd-row">
        <code className="cmd-text" tabIndex={0}>
          {link}
        </code>
        <CopyButton text={link} label="invitation link" />
      </div>
      <div className="actions">
        <button type="button" className="primary" onClick={onDone}>
          Done
        </button>
      </div>
    </section>
  );
}

const ttlChoices = [
  { s: 86400, label: "1 day" },
  { s: 3 * 86400, label: "3 days" },
  { s: 7 * 86400, label: "7 days" },
  { s: 30 * 86400, label: "30 days" },
];

function InviteForm({
  options,
  customerName,
  onCreated,
  onCancel,
}: {
  options: { value: string; label: string; hint?: string }[];
  customerName: (id: string) => string;
  onCreated: (inv: TeamInvitation) => void;
  onCancel: () => void;
}) {
  const [email, setEmail] = useState("");
  const [name, setName] = useState("");
  const [role, setRole] = useState<UserRole>("viewer");
  const [scope, setScope] = useState<UserScope>("infrastructure");
  const [ids, setIds] = useState<string[]>([]);
  const [ttl, setTtl] = useState(7 * 86400);
  const [preview, setPreview] = useState<EffectivePermissions | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const req: InvitationRequest = {
    email: email.trim(),
    ...(name.trim() ? { display_name: name.trim() } : {}),
    role,
    ...(role !== "owner" && scope === "customers" ? { scope, customer_ids: ids } : {}),
    ttl_seconds: ttl,
  };
  const valid = email.trim() && (role === "owner" || scope !== "customers" || ids.length > 0);
  const change = <T,>(set: (v: T) => void) => (v: T) => {
    set(v);
    setPreview(null);
  };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      if (!preview) setPreview(await api.previewInvitation(req));
      else onCreated(await api.createTeamInvitation(req));
    } catch (err) {
      setError(toApiError(err));
      setPreview(null);
    } finally {
      setBusy(false);
    }
  };
  return (
    <form className="stack" onSubmit={submit} aria-label="Invite member">
      <fieldset className="stack plain" disabled={busy || preview !== null}>
        <div className="grid tight">
          <Field label="Email" error={fieldError(error, "email")}>
            {(p) => <input {...p} type="email" value={email} maxLength={254} required onChange={(e) => change(setEmail)(e.target.value)} />}
          </Field>
          <Field label="Suggested display name" hint="Optional; the invitee may change it">
            {(p) => <input {...p} value={name} maxLength={128} onChange={(e) => change(setName)(e.target.value)} />}
          </Field>
          <Field label="Link expires after">
            {(p) => (
              <select {...p} value={ttl} onChange={(e) => change(setTtl)(Number(e.target.value))}>
                {ttlChoices.map((c) => (
                  <option key={c.s} value={c.s}>
                    {c.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
        </div>
        <AccessFields role={role} scope={scope} ids={ids} setRole={change(setRole)} setScope={change(setScope)} setIds={change(setIds)} options={options} error={error} />
      </fieldset>
      {preview ? (
        <section className="notice stack" aria-labelledby="inv-prev-h" tabIndex={-1} ref={(el) => el?.focus()}>
          <h4 id="inv-prev-h">Permission preview for {req.email}</h4>
          <PermissionList eff={preview} scopeLabel={scopeText(preview.scope, preview.customer_ids, customerName)} />
        </section>
      ) : null}
      <InlineError error={error} />
      <div className="actions">
        {preview ? (
          <>
            <button type="submit" className="primary" disabled={busy}>
              {busy ? "Creating…" : "Create invitation link"}
            </button>
            <button type="button" onClick={() => setPreview(null)} disabled={busy}>
              Back to edit
            </button>
          </>
        ) : (
          <>
            <button type="submit" className="primary" disabled={busy || !valid}>
              {busy ? "Checking…" : "Preview access"}
            </button>
            <button type="button" onClick={onCancel}>
              Cancel
            </button>
          </>
        )}
      </div>
    </form>
  );
}

// ---- member detail ----

export function MemberDetail({ id, session, headingRef }: { id: string; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const [load, reload] = useApi(async (signal) => {
    const [user, eff] = await Promise.all([api.user(id, signal), api.userPermissions(id, signal)]);
    return { user, eff };
  }, [id]);
  const customers = useCustomers(session);
  const manage = can(session, "team.manage");
  const [creds, reloadCreds] = useApi(
    (signal) => (manage ? api.userAPICredentials(id, signal) : Promise.resolve([] as APICredential[])),
    [id, manage],
  );
  const credList = creds.state === "ready" ? creds.data : undefined;
  const [notice, setNotice] = useState("");
  const back = { to: `${ACCOUNTS}#team`, label: "Team members" };
  if (load.state !== "ready")
    return (
      <>
        <PageHeader ref={headingRef} back={back} title={load.state === "error" && load.error.code === "not_found" ? "Member not found" : "Team member"} />
        {load.state === "loading" ? <Loading label="Loading member" /> : <ErrorState error={load.error} onRetry={reload} />}
      </>
    );
  const { user: u, eff } = load.data;
  const self = u.id === session.user.id;
  const done = (msg: string) => {
    setNotice(msg);
    reload();
    reloadCreds();
  };
  return (
    <>
      <PageHeader ref={headingRef} back={back} title={u.display_name || u.email} summary={`${u.email} · ${u.id}`} />
      <div className="badges big">
        <StatusBadge tone={u.status === "active" ? "good" : "bad"}>{u.status === "active" ? "Active" : "Disabled"}</StatusBadge>
        <StatusBadge>{roleLabel[u.role]}</StatusBadge>
        {u.mfa_enabled ? <StatusBadge tone="good">MFA enabled</StatusBadge> : <StatusBadge tone="warn">No MFA</StatusBadge>}
        {self ? <StatusBadge>You</StatusBadge> : null}
        {lastActiveOf(u) ? <span className="muted small">Active {ago(lastActiveOf(u)!)}</span> : null}
      </div>
      {notice ? <Notice text={notice} /> : null}
      <div className="grid">
        <section className="panel stack" aria-labelledby="eff-h">
          <h2 id="eff-h">Effective permissions</h2>
          <p className="muted small">
            {roleLabel[u.role]} · {scopeText(u.scope, u.customer_ids, customers.name)} · joined {when(u.created_at)}
          </p>
          <PermissionList eff={eff} scopeLabel={scopeText(eff.scope, eff.customer_ids, customers.name)} />
        </section>
        {manage ? <AccessEditor u={u} eff={eff} self={self} options={customers.options} customerName={customers.name} creds={credList} onDone={done} /> : null}
        {manage ? <MemberSessions u={u} self={self} onDone={done} /> : null}
        {manage ? <MemberCredentials u={u} self={self} load={creds} reload={reloadCreds} onDone={setNotice} /> : null}
        {can(session, "audit.read") ? (
          <section className="panel stack" aria-labelledby="hist-h">
            <h2 id="hist-h">Access history</h2>
            <p className="muted small">Sign-ins, denials and access changes by or about this member, newest first.</p>
            <ActivityList label="access history" fetch={(before, signal) => api.userActivity(u.id, before, signal)} />
          </section>
        ) : null}
        {manage && !self ? <RemoveMember u={u} creds={credList} /> : null}
      </div>
    </>
  );
}

function AccessEditor({
  u,
  eff,
  self,
  options,
  customerName,
  creds,
  onDone,
}: {
  u: User & { revision: number };
  eff: EffectivePermissions;
  self: boolean;
  options: { value: string; label: string; hint?: string }[];
  customerName: (id: string) => string;
  creds: APICredential[] | undefined;
  onDone: (msg: string) => void;
}) {
  const [name, setName] = useState(u.display_name);
  const [role, setRole] = useState<UserRole>(u.role);
  const [scope, setScope] = useState<UserScope>(u.scope === "customers" ? "customers" : "infrastructure");
  const [ids, setIds] = useState<string[]>(u.customer_ids ?? []);
  const [status, setStatus] = useState<User["status"]>(u.status);
  const [preview, setPreview] = useState<EffectivePermissions | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const upd = {
    display_name: name.trim(),
    role,
    ...(role !== "owner" && scope === "customers" ? { scope, customer_ids: ids } : { scope: "infrastructure" as const }),
    status,
  };
  const valid = name.trim() && (role === "owner" || scope !== "customers" || ids.length > 0);
  const change = <T,>(set: (v: T) => void) => (v: T) => {
    set(v);
    setPreview(null);
    setError(null);
  };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      if (!preview) setPreview(await api.previewUser(u.id, upd));
      else {
        await api.updateUser(u.id, u.revision, upd);
        setPreview(null);
        onDone(status !== u.status ? (status === "disabled" ? "Member disabled; sessions ended." : "Member restored.") : "Access saved.");
      }
    } catch (err) {
      setError(toApiError(err));
      setPreview(null);
    } finally {
      setBusy(false);
    }
  };
  const quick = (s: User["status"]) => {
    change(setStatus)(s);
  };
  const lastOwner = error?.details?.reason === "last_owner";
  return (
    <section className="panel stack" aria-labelledby="acc-h">
      <h2 id="acc-h">Change access</h2>
      <form className="stack" onSubmit={submit} aria-label={`Change access for ${u.email}`}>
        <fieldset className="stack plain" disabled={busy || preview !== null}>
          <Field label="Display name" error={fieldError(error, "display_name")}>
            {(p) => <input {...p} value={name} maxLength={128} required onChange={(e) => change(setName)(e.target.value)} />}
          </Field>
          <AccessFields role={role} scope={scope} ids={ids} setRole={change(setRole)} setScope={change(setScope)} setIds={change(setIds)} options={options} error={error} />
          <Field label="Status" hint={status === "disabled" ? "Disabled members cannot sign in; their sessions end when saved." : undefined}>
            {(p) => (
              <select {...p} value={status} onChange={(e) => quick(e.target.value as User["status"])}>
                <option value="active">Active</option>
                <option value="disabled">Disabled</option>
              </select>
            )}
          </Field>
        </fieldset>
        {preview ? (
          <section className="notice stack" aria-labelledby="mem-prev-h" tabIndex={-1} ref={(el) => el?.focus()}>
            <h3 id="mem-prev-h">Permission preview</h3>
            <PermissionDelta cur={eff} next={preview} />
            {status === "disabled" && u.status === "active" ? <p className="bad-text">All of this member's sessions end immediately.</p> : null}
            {status === "disabled" && u.status === "active" && accountImpact(creds, "disable") ? (
              <p className="bad-text">{accountImpact(creds, "disable")}</p>
            ) : null}
            {self ? <p className="bad-text">This is your own account; your current session follows the change at its next request.</p> : null}
            <details>
              <summary>Full permission list after the change</summary>
              <PermissionList eff={preview} scopeLabel={scopeText(preview.scope, preview.customer_ids, customerName)} />
            </details>
          </section>
        ) : null}
        {lastOwner ? <p className="form-error" role="alert">This is the only active owner. Promote another member to owner first.</p> : <InlineError error={error} />}
        <div className="actions">
          {preview ? (
            <>
              <button type="submit" className="primary" disabled={busy}>
                {busy ? "Saving…" : "Apply change"}
              </button>
              <button type="button" onClick={() => setPreview(null)} disabled={busy}>
                Back to edit
              </button>
            </>
          ) : (
            <button type="submit" className="primary" disabled={busy || !valid}>
              {busy ? "Checking…" : "Preview change"}
            </button>
          )}
        </div>
      </form>
    </section>
  );
}

function MemberSessions({ u, self, onDone }: { u: User; self: boolean; onDone: (msg: string) => void }) {
  const [load, reload] = useApi((signal) => api.userSessions(u.id, signal), [u.id]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const run = async (fn: () => Promise<unknown>, msg: string) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      reload();
      onDone(msg);
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="panel stack" aria-labelledby="msess-h">
      <h2 id="msess-h">Sessions and MFA</h2>
      {load.state === "loading" ? <Loading label="Loading sessions" /> : null}
      {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
      {load.state === "ready" ? (
        load.data.length ? (
          <ul className="link-list">
            {load.data.map((s) => (
              <li key={s.id}>
                {browserOf(s.user_agent)} {s.current ? <StatusBadge tone="good">This session</StatusBadge> : null}
                <div className="muted small">
                  {s.client_ip ?? "unknown address"} · signed in {when(s.created_at)} · active {ago(s.last_seen_at)}
                </div>
              </li>
            ))}
          </ul>
        ) : (
          <p className="muted">No active sessions.</p>
        )
      ) : null}
      <div className="actions">
        {load.state === "ready" && load.data.some((s) => !s.current) ? (
          <ConfirmButton
            label={self ? "End my other sessions" : "End all sessions"}
            message={self ? "Other browsers sign out; this one stays." : `${u.email} is signed out everywhere.`}
            disabled={busy}
            onConfirm={() => void run(() => api.revokeUserSessions(u.id), "Sessions ended.")}
          />
        ) : null}
        {u.mfa_enabled && !self ? (
          <ConfirmButton
            label="Reset MFA"
            message={`${u.email} signs in with password only until they set up MFA again. Use when their authenticator and recovery codes are lost.`}
            disabled={busy}
            onConfirm={() => void run(() => api.resetUserMFA(u.id), "MFA reset.")}
          />
        ) : null}
      </div>
      {self && u.mfa_enabled ? <p className="muted small">Manage your own MFA under My account.</p> : null}
      <InlineError error={error} />
    </section>
  );
}

function RemoveMember({ u, creds }: { u: User & { revision: number }; creds: APICredential[] | undefined }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const del = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.deleteUser(u.id, u.revision);
      navigate(`${ACCOUNTS}#team`);
    } catch (e) {
      setError(toApiError(e));
      setBusy(false);
    }
  };
  return (
    <section className="panel stack" aria-labelledby="rm-h">
      <h2 id="rm-h">Remove member</h2>
      <p className="muted">Removes the account and ends its sessions. Its audit history stays. To pause access instead, set the status to disabled.</p>
      <div className="actions danger-zone">
        <ConfirmButton
          label="Remove member"
          message={`Remove ${u.email} from the team?${accountImpact(creds, "remove") ? ` ${accountImpact(creds, "remove")}` : ""}`}
          disabled={busy}
          onConfirm={() => void del()}
        />
      </div>
      {error?.details?.reason === "last_owner" ? <p className="form-error">The only active owner cannot be removed.</p> : <InlineError error={error} />}
    </section>
  );
}
