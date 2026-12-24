// Server options of an Azure account with console-stored credentials (v32):
// shown read-only on the account card, edited with "Edit options" without
// re-entering the client secret (PATCH /api/v1/credentials/{id}/options;
// nothing secret passes, so no password is asked). Also available to MCP
// clients (eridian_cloud_account_options).

import { useEffect, useId, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import type { CloudAccount } from "./api";
import {
  changedText,
  formFromOptions,
  legacyLocations,
  legacySizes,
  optionsFormField,
  optionsPatch,
  optionsSummary,
  validateOptions,
  type AzureOptionsErrors,
  type AzureOptionsForm,
} from "./azureOptions";
import { AZURE_DISK_SKUS, type AzureDiskSku } from "./credentials";
import { credentials, type AzureOptions, type CredentialOptions } from "./credentialsApi";
import { providerMeta } from "./providers";

type Opts = CredentialOptions<AzureOptions>;

/** Only accounts of a provider with credential options (capability credential_options: Azure) whose credentials were entered in the console. */
export const hasServerOptions = (a: CloudAccount) => providerMeta(a.provider).credentialOptions && a.credential_source === "console";

export function AzureOptionsSection({ a, edit, onSaved }: { a: CloudAccount; edit: boolean; onSaved: (label: string) => void }) {
  const [opts, setOpts] = useState<Opts | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [editing, setEditing] = useState(false);
  const [saved, setSaved] = useState("");
  const headId = useId();

  useEffect(() => {
    let live = true;
    credentials.options<AzureOptions>(a.credential_ref).then(
      (o) => live && (setOpts(o), setError(null)),
      (e: unknown) => live && setError(toApiError(e)),
    );
    return () => {
      live = false;
    };
    // Reload when the credential changes (rotation bumps the account too).
  }, [a.credential_ref, a.revision]);

  const s = opts ? optionsSummary(opts.options) : null;
  return (
    <section className="stack" aria-labelledby={headId}>
      <div className="row-between">
        <h4 id={headId} className="small">
          Server options
        </h4>
        {edit && opts && !editing ? (
          <button type="button" onClick={() => (setEditing(true), setSaved(""))} aria-label={`Edit server options of ${a.name}`}>
            Edit options
          </button>
        ) : null}
      </div>
      <InlineError error={error} />
      {!opts && !error ? <p className="muted small">Loading server options…</p> : null}
      {s && opts ? (
        <dl className="kv compact" aria-label={`Server options of ${a.name}`}>
          <div>
            <dt>Sizes</dt>
            <dd>{s.sizes}</dd>
          </div>
          <div>
            <dt>OS disk type</dt>
            <dd>{s.disk}</dd>
          </div>
          <div>
            <dt>Public IPv4</dt>
            <dd>{s.publicIp}</dd>
          </div>
          <div>
            <dt>Locations</dt>
            <dd>{s.locations}</dd>
          </div>
          <div>
            <dt>SSH public key</dt>
            <dd>{s.ssh}</dd>
          </div>
          {opts.options_updated_at ? (
            <div>
              <dt>Options changed</dt>
              <dd>{when(opts.options_updated_at)}</dd>
            </div>
          ) : null}
        </dl>
      ) : null}
      {saved ? (
        <p className="notice small" role="status">
          {saved}
        </p>
      ) : null}
      {editing && opts ? (
        <EditOptions
          a={a}
          opts={opts}
          onCancel={() => setEditing(false)}
          onSaved={(o) => {
            setOpts(o);
            setEditing(false);
            const msg = o.changed?.length ? `Saved: ${changedText(o.changed)}. New servers use them; existing servers are unchanged.` : "Nothing changed.";
            setSaved(msg);
            onSaved(`${a.name} server options saved`);
          }}
        />
      ) : null}
    </section>
  );
}

function EditOptions({ a, opts, onCancel, onSaved }: { a: CloudAccount; opts: Opts; onCancel: () => void; onSaved: (o: Opts) => void }) {
  const [f, setF] = useState<AzureOptionsForm>(() => formFromOptions(opts.options));
  const [errors, setErrors] = useState<AzureOptionsErrors>({});
  const [apiError, setApiError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const set = (p: Partial<AzureOptionsForm>) => setF((cur) => ({ ...cur, ...p }));

  const patch = optionsPatch(opts.options, f);
  const dirty = Object.keys(patch).length > 0;
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const local = validateOptions(f);
    setErrors(local);
    setApiError(null);
    if (Object.keys(local).length) return;
    setBusy(true);
    try {
      onSaved(await credentials.updateOptions(opts, patch));
    } catch (err) {
      const ae = toApiError(err);
      const field = optionsFormField(ae.field);
      if (field) setErrors({ [field]: ae.message });
      else setApiError(ae);
    } finally {
      setBusy(false);
    }
  };

  const sizes = legacySizes(opts.options);
  const locs = legacyLocations(opts.options);
  return (
    <form className="panel stack" onSubmit={submit} aria-label={`Edit server options of ${a.name}`} noValidate>
      <p className="muted small">
        Kept with the stored credential and used for servers provisioned from now on. The client secret stays as stored and is not needed here.
      </p>
      <p className="muted small">
        Locations and VM sizes are limited in the account&apos;s Settings (allowed regions, allowed sizes), not here; every location is offered by default.
        {locs.length ? ` The legacy location list still stored in this credential (${locs.join(", ")}) is ignored and is removed when you save.` : ""}
        {sizes.length ? ` The legacy VM size list still stored in this credential (${sizes.join(", ")}) is ignored and is removed when you save.` : ""}
      </p>
      <Field
        label="OS disk type"
        hint="Premium SSD needs a size with Premium storage support; Standard SSD or Standard HDD also offer the other sizes."
        error={errors.diskSku}
      >
        {(p) => (
          <select {...p} name="azure-options-disk" value={f.diskSku} onChange={(e) => set({ diskSku: e.target.value as AzureDiskSku })}>
            {AZURE_DISK_SKUS.map((d) => (
              <option key={d.value} value={d.value}>
                {d.label}
              </option>
            ))}
          </select>
        )}
      </Field>
      <div className="field">
        <label className="inline-check">
          <input
            name="azure-options-public-ip"
            type="checkbox"
            role="switch"
            aria-describedby={`opt-pip-${a.id}-hint`}
            checked={f.publicIp}
            onChange={(e) => set({ publicIp: e.target.checked })}
          />{" "}
          Public IPv4 address per server
        </label>
        <p id={`opt-pip-${a.id}-hint`} className="field-hint">
          On: each server gets a static public IPv4 (priced in). Off: the subnet needs outbound internet access (NAT gateway or firewall).
        </p>
        {errors.publicIp ? <p className="field-error">{errors.publicIp}</p> : null}
      </div>
      <Field label="SSH public key (optional)" hint="Installed for the Linux administrator of new servers. Empty: nobody can sign in by SSH." error={errors.sshKey}>
        {(p) => (
          <input
            {...p}
            name="azure-options-ssh"
            autoComplete="off"
            spellCheck={false}
            value={f.sshKey}
            placeholder="ssh-ed25519 AAAA… you@host"
            onChange={(e) => set({ sshKey: e.target.value })}
          />
        )}
      </Field>
      <InlineError error={apiError} />
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || !dirty}>
          {busy ? "Saving…" : "Save options"}
        </button>
        <button type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
        {!dirty ? <span className="muted small">No changes yet.</span> : null}
      </div>
    </form>
  );
}
