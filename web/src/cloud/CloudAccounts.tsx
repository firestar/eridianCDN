// Accounts → Cloud accounts (cards 34, v25): connection status from the
// last access check, add an account with credentials entered in the console
// (stored on the controller, write-only) or by a configured credential
// reference, check, rotate, dependency-aware disconnect, reconnect, delete.

import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { canEdit, ConfirmButton, nodePath, usePoll, when } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { AddCloudAccount, MissingList, RotateCredentials, UnverifiedList } from "./AddCloudAccount";
import { AzureOptionsSection, hasServerOptions } from "./AzureOptionsSection";
import { cloud, type CloudAccount, type CloudProviderInfo, type CloudReadiness, type CloudServer } from "./api";
import { AccountSettingsPanel, CloudSettingsCard } from "./CloudSettings";
import {
  accountStatusText,
  accountTone,
  deleteBlocker,
  disconnectImpact,
  PROVISIONING,
  providerLabel,
  serverStateText,
  serverTone,
  terms,
} from "./model";
import { learnProviders, providerOrder } from "./providers";

export function CloudAccounts({ session }: { session: Session }) {
  const edit = canEdit(session);
  const [providers, setProviders] = useState<CloudProviderInfo[] | null>(null);
  const [readiness, setReadiness] = useState<CloudReadiness | undefined>(undefined);
  const [accounts, setAccounts] = useState<CloudAccount[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [status, setStatus] = useState("");
  const [adding, setAdding] = useState<"" | "secret" | "config">("");
  const [saved, setSaved] = useState("");

  const load = useCallback(() => {
    Promise.all([cloud.providersPage(), cloud.accounts()]).then(
      ([p, a]) => {
        learnProviders(p.items);
        setProviders(p.items);
        setReadiness(p.readiness);
        setAccounts(a.sort((x, y) => providerOrder(x.provider) - providerOrder(y.provider) || x.name.localeCompare(y.name)));
        setError(null);
      },
      (e: unknown) => setError(toApiError(e)),
    );
  }, []);
  useEffect(load, [load]);
  usePoll(load, 15_000);

  const run = async (label: string, fn: () => Promise<unknown>) => {
    setOpError(null);
    try {
      await fn();
      setStatus(label);
    } catch (e) {
      setOpError(toApiError(e));
    }
    load();
  };

  const counts = useMemo(() => {
    const c = { connected: 0, error: 0, disconnected: 0 };
    for (const a of accounts ?? []) c[a.status]++;
    return c;
  }, [accounts]);

  return (
    <div className="stack wide">
      <h2 id="area-cloud" tabIndex={-1}>
        Cloud accounts
      </h2>
      <p className="muted">
        Add an account with credentials entered here (stored only on the controller, never shown again) or name a credential file from the
        controller configuration (<code>controller.cloud.credentials</code>). Disconnecting blocks new provisioning; servers created through an account
        stay managed.
      </p>
      {error ? <ErrorState error={error} onRetry={load} /> : null}
      {!accounts && !error ? <Loading label="Loading cloud accounts" /> : null}
      {accounts ? (
        <p className="notice" role="status">
          {accounts.length} account{accounts.length === 1 ? "" : "s"} · {counts.connected} connected · {counts.error} with access errors ·{" "}
          {counts.disconnected} disconnected
          {status ? <span className="visually-hidden"> · {status}</span> : null}
        </p>
      ) : null}
      {edit && providers && !adding ? (
        <div className="actions">
          <button type="button" className="primary" onClick={() => setAdding("secret")}>
            Add cloud account
          </button>
          <button type="button" onClick={() => setAdding("config")}>
            Use credentials from controller configuration
          </button>
        </div>
      ) : null}
      {saved ? (
        <p className="notice" role="status">
          {saved} connected. Its credentials are stored on the controller and are not shown again.
        </p>
      ) : null}
      {edit && providers && adding === "secret" ? (
        <AddCloudAccount
          providers={providers}
          readiness={readiness}
          accounts={accounts ?? []}
          onCancel={() => setAdding("")}
          onUseConfig={() => setAdding("config")}
          onSaved={(a) => {
            setAdding("");
            setSaved(a.name);
            setStatus(`${a.name} connected`);
            load();
          }}
        />
      ) : null}
      {edit && providers && adding === "config" ? (
        <>
          <Connect
            providers={providers}
            accounts={accounts ?? []}
            onDone={() => {
              setAdding("");
              load();
            }}
          />
          <div className="actions">
            <button type="button" onClick={() => setAdding("")}>
              Cancel
            </button>
            <button type="button" onClick={() => setAdding("secret")}>
              Enter credentials in the console instead
            </button>
          </div>
        </>
      ) : null}
      <InlineError error={opError} />
      {accounts && accounts.length === 0 ? (
        <Empty title="No cloud accounts">Connect an account to provision servers. Until then, enroll existing servers from the Servers page.</Empty>
      ) : null}
      {accounts?.length ? (
        <ul className="jobs" aria-label="Cloud accounts">
          {accounts.map((a) => (
            <AccountItem key={a.id} a={a} edit={edit} run={run} />
          ))}
        </ul>
      ) : null}
      {accounts ? <CloudSettingsCard edit={edit} /> : null}
    </div>
  );
}

function Connect({ providers, accounts, onDone }: { providers: CloudProviderInfo[]; accounts: CloudAccount[]; onDone: () => void }) {
  const usable = providers.filter((p) => p.available && p.credential_refs.length > 0);
  const [provider, setProvider] = useState(usable[0]?.provider ?? "");
  const info = providers.find((p) => p.provider === provider);
  const used = new Set(accounts.filter((a) => a.provider === provider).map((a) => a.credential_ref));
  const refs = info?.credential_refs ?? [];
  const [ref, setRef] = useState("");
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  useEffect(() => {
    if (!refs.includes(ref)) setRef(refs.find((r) => !used.has(r)) ?? refs[0] ?? "");
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [provider, refs.join(",")]);
  useEffect(() => {
    if (!provider && usable[0]) setProvider(usable[0].provider);
  }, [provider, usable]);

  if (usable.length === 0) {
    return (
      <Empty title="No credential references configured">
        Add the account with credentials entered here instead: they are stored encrypted on the controller. Credential files in the controller
        configuration (<code>controller.cloud.credentials</code>) are deprecated; existing ones can be imported in{" "}
        <a href="/settings/file-credentials" onClick={linkHandler("/settings/file-credentials")}>
          Settings &rsaquo; File credentials
        </a>
        .
      </Empty>
    );
  }
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await cloud.connect(provider, name.trim(), ref);
      setName("");
      onDone();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="panel stack" aria-labelledby="connect-h">
      <h3 id="connect-h">Use credentials from controller configuration</h3>
      <p className="muted small">The controller checks access with the referenced credentials before saving the account.</p>
      <form className="form-row" onSubmit={submit}>
        <Field label="Provider">
          {(p) => (
            <select {...p} value={provider} onChange={(e) => setProvider(e.target.value)}>
              {providers.map((x) => (
                <option key={x.provider} value={x.provider} disabled={!x.available || x.credential_refs.length === 0}>
                  {providerLabel(x.provider)}
                  {!x.available ? " (not in this build)" : x.credential_refs.length === 0 ? " (no credentials configured)" : ""}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Credential reference" error={fieldError(error, "credential_ref")}>
          {(p) => (
            <select {...p} value={ref} onChange={(e) => setRef(e.target.value)}>
              {refs.map((r) => (
                <option key={r} value={r}>
                  {r}
                  {used.has(r) ? " (in use)" : ""}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Display name" error={fieldError(error, "name")}>
          {(p) => <input {...p} value={name} required maxLength={100} autoComplete="off" onChange={(e) => setName(e.target.value)} placeholder="e.g. AWS production" />}
        </Field>
        <button type="submit" className="primary" disabled={busy || !name.trim() || !ref}>
          {busy ? "Checking access…" : "Check and connect"}
        </button>
      </form>
      {error && !error.field ? <InlineError error={error} /> : null}
    </section>
  );
}

function AccountItem({ a, edit, run }: { a: CloudAccount; edit: boolean; run: (label: string, fn: () => Promise<unknown>) => Promise<void> }) {
  const [reviewing, setReviewing] = useState(false);
  const [rotating, setRotating] = useState(false);
  const [settings, setSettings] = useState(false);
  const t = terms(a.provider);
  const chk = a.last_check;
  const blocker = deleteBlocker(a);
  const provisionLink = `${PROVISIONING}?account=${encodeURIComponent(a.id)}#requests`;
  return (
    <li className="job" aria-labelledby={`acct-${a.id}`}>
      <div className="row-between">
        <div>
          <strong id={`acct-${a.id}`}>{a.name}</strong> <span className="muted small">{providerLabel(a.provider)}</span>
        </div>
        <span className={`badge badge-${accountTone(a.status)}`}>{accountStatusText[a.status]}</span>
      </div>
      <dl className="kv compact">
        <div>
          <dt>Credential reference</dt>
          <dd>
            <code>{a.credential_ref}</code>{" "}
            <span className="muted small">{a.credential_source === "console" ? "stored on the controller from the console" : "controller configuration file"}</span>
          </dd>
        </div>
        <div>
          <dt>{t.account}</dt>
          <dd>{chk?.provider_account ? <code>{chk.provider_account}</code> : "—"}</dd>
        </div>
        <div>
          <dt>Last access check</dt>
          <dd>{chk ? `${chk.ok ? "Passed" : "Failed"} · ${when(chk.checked_at)}` : "Never"}</dd>
        </div>
        <div>
          <dt>Dependent servers</dt>
          <dd>
            {a.dependent_servers} · {a.active_provisions} running provision{a.active_provisions === 1 ? "" : "s"}
          </dd>
        </div>
        <div>
          <dt>Allowed regions / sizes</dt>
          <dd>
            {a.settings?.allowed_regions?.length ? a.settings.allowed_regions.join(", ") : "all regions"} ·{" "}
            {a.settings?.allowed_sizes?.length ? a.settings.allowed_sizes.join(", ") : "all sizes"}
            {a.legacy_allow_lists ? <span className="muted"> · moved from the credential (see Settings)</span> : null}
          </dd>
        </div>
      </dl>
      {chk && !chk.ok && chk.error ? (
        <p className="bad-text small">
          {chk.error} {chk.error_code ? <code>{chk.error_code}</code> : null}
        </p>
      ) : null}
      {chk?.missing?.length ? (
        <div className="bad-text small">
          {chk.provider_account ? (
            <>
              Reached <code>{chk.provider_account}</code>; missing permissions:
            </>
          ) : (
            "Missing permissions:"
          )}
          <MissingList missing={chk.missing} help={chk.help} />
        </div>
      ) : null}
      {chk?.unverified?.length ? <UnverifiedList items={chk.unverified} /> : null}
      {hasServerOptions(a) ? <AzureOptionsSection a={a} edit={edit} onSaved={(label) => void run(label, () => Promise.resolve())} /> : null}
      {a.status === "disconnected" ? <p className="muted small">Disconnected {when(a.disconnected_at)}. Reconnect checks access again.</p> : null}
      {reviewing ? (
        <DisconnectReview
          a={a}
          onCancel={() => setReviewing(false)}
          onConfirm={() => {
            setReviewing(false);
            void run(`${a.name} disconnected`, () => cloud.disconnect(a));
          }}
        />
      ) : null}
      {settings ? (
        <AccountSettingsPanel
          a={a}
          onCancel={() => setSettings(false)}
          onSaved={(s) => {
            setSettings(false);
            void run(`${s.name} settings saved`, () => Promise.resolve());
          }}
        />
      ) : null}
      {rotating ? (
        <RotateCredentials
          a={a}
          onCancel={() => setRotating(false)}
          onDone={() => {
            setRotating(false);
            void run(`${a.name} credentials rotated`, () => Promise.resolve());
          }}
        />
      ) : null}
      <div className="actions">
        {a.status === "connected" ? (
          <a className="button" href={provisionLink} onClick={linkHandler(provisionLink)}>
            Provision servers
          </a>
        ) : null}
        {edit ? (
          <>
            <button type="button" onClick={() => void run(`${a.name} checked`, () => cloud.check(a))} aria-label={`Check access of ${a.name}`}>
              Check access
            </button>
            {a.status !== "disconnected" && !reviewing ? (
              <button type="button" className="danger" onClick={() => setReviewing(true)} aria-label={`Disconnect ${a.name}`}>
                Disconnect…
              </button>
            ) : null}
            {a.status === "disconnected" ? (
              <button type="button" onClick={() => void run(`${a.name} reconnected`, () => cloud.reconnect(a))} aria-label={`Reconnect ${a.name}`}>
                Reconnect
              </button>
            ) : null}
            {!settings ? (
              <button type="button" onClick={() => setSettings(true)} aria-label={`Settings of ${a.name}`}>
                Settings
              </button>
            ) : null}
            {a.credential_source === "console" && !rotating ? (
              <button type="button" onClick={() => setRotating(true)} aria-label={`Rotate credentials of ${a.name}`}>
                Rotate credentials
              </button>
            ) : null}
            <ConfirmButton
              label="Delete"
              name={`Delete account ${a.name}`}
              disabled={!!blocker}
              describedBy={blocker ? `acct-del-${a.id}` : undefined}
              message={
                a.credential_source === "console"
                  ? "The account is removed, and with it the credentials stored on the controller unless another account uses them."
                  : "The account reference is removed; the credential file stays on the controller."
              }
              onConfirm={() => void run(`${a.name} deleted`, () => cloud.remove(a))}
            />
          </>
        ) : null}
      </div>
      {edit && blocker ? (
        <p id={`acct-del-${a.id}`} className="muted small">
          Delete: {blocker}
        </p>
      ) : null}
    </li>
  );
}

/** Lists what depends on the account before it is disconnected. */
function DisconnectReview({ a, onCancel, onConfirm }: { a: CloudAccount; onCancel: () => void; onConfirm: () => void }) {
  const [deps, setDeps] = useState<CloudServer[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [limit, setLimit] = useState(20);
  useEffect(() => {
    const ctl = new AbortController();
    cloud.dependents(a.id, ctl.signal).then(
      (d) => !ctl.signal.aborted && setDeps(d),
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [a.id]);
  return (
    <div className="issued stack" role="group" aria-label={`Review disconnecting ${a.name}`}>
      <p>
        <strong>Disconnect {a.name}?</strong> {deps ? disconnectImpact(a, deps.length) : null}
      </p>
      {error ? <InlineError error={error} /> : null}
      {!deps && !error ? <Loading label="Loading dependent servers" /> : null}
      {deps?.length ? (
        <>
          <ul className="link-list" aria-label={`Servers depending on ${a.name}`}>
            {deps.slice(0, limit).map((s) => (
              <li key={`${s.provision_id}-${s.index}`} className="row-between">
                <span>
                  {s.node_id ? (
                    <a href={nodePath(s.node_id)} onClick={linkHandler(nodePath(s.node_id))}>
                      {s.name}
                    </a>
                  ) : (
                    s.name
                  )}{" "}
                  <span className="muted small">{s.instance_id ?? "no instance yet"}</span>
                </span>
                <span className={`badge badge-${serverTone(s.state)}`}>{serverStateText[s.state]}</span>
              </li>
            ))}
          </ul>
          {deps.length > limit ? (
            <button type="button" onClick={() => setLimit((l) => l + 50)}>
              Show more ({deps.length - limit} left)
            </button>
          ) : null}
        </>
      ) : null}
      <div className="actions">
        <button type="button" className="danger" disabled={!deps} onClick={onConfirm}>
          Disconnect {a.name}
        </button>
        <button type="button" onClick={onCancel}>
          Keep connected
        </button>
      </div>
    </div>
  );
}
