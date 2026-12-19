// Add cloud account (v25): pick provider → setup instructions → credentials
// → name → Test connection → confirm with password → Save. Secrets are typed
// or pasted here, stored by the controller as a stored credential (generic
// /api/v1/credentials, kind cloud.<provider>; encrypted 0600 file) and never
// shown or returned again; the form forgets them after a save or cancel.

import { useEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import type { ApiError } from "../api/client";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { cloud, credentialKind, type CloudAccount, type CloudProviderInfo } from "./api";
import { credentials, type CredentialCheck, type Reauth } from "./credentialsApi";
import {
  buildSecret,
  emptySecretForm,
  formField,
  gcpKeySummary,
  GUIDES,
  isSecretProvider,
  placesLabel,
  SECRET_PROVIDERS,
  type SecretErrors,
  type SecretForm,
  type SecretProvider,
} from "./credentials";
import { providerLabel } from "./model";

type Step = "provider" | "guide" | "credentials" | "name";
const STEPS: { id: Step; title: string }[] = [
  { id: "provider", title: "Provider" },
  { id: "guide", title: "Prepare access" },
  { id: "credentials", title: "Credentials" },
  { id: "name", title: "Name, test and save" },
];

/** Secret inputs: never autofilled or saved by the browser, never spell-checked. */
const secretInput = { autoComplete: "new-password", spellCheck: false, autoCapitalize: "off", autoCorrect: "off", "data-1p-ignore": true, "data-lpignore": "true" } as const;
const plainInput = { autoComplete: "off", spellCheck: false, autoCapitalize: "off", autoCorrect: "off" } as const;

function mergedErrors(provider: SecretProvider, local: SecretErrors, e: ApiError | null): SecretErrors {
  const f = formField(provider, e?.field);
  return f && e ? { ...local, [f]: e.message } : local;
}

/** Is the error about a credential data field (shown next to it)? */
const isDataError = (provider: SecretProvider, e: ApiError | null) => !!formField(provider, e?.field);

/** Current password (+ MFA code) confirming a create or rotate. */
export function ReauthFields({ value, set, error, idPrefix }: { value: Reauth; set: (r: Reauth) => void; error: ApiError | null; idPrefix: string }) {
  return (
    <fieldset className="stack">
      <legend className="small">Confirm it is you</legend>
      <Field label="Your current password" error={fieldError(error, "password")}>
        {(p) => (
          <input
            {...p}
            name={`${idPrefix}-confirm-password`}
            type="password"
            autoComplete="current-password"
            value={value.password}
            required
            onChange={(e) => set({ ...value, password: e.target.value })}
          />
        )}
      </Field>
      <Field label="Authenticator code (if two-factor sign-in is on)" error={fieldError(error, "code")}>
        {(p) => (
          <input
            {...p}
            {...plainInput}
            name={`${idPrefix}-confirm-code`}
            inputMode="numeric"
            autoComplete="one-time-code"
            value={value.code ?? ""}
            onChange={(e) => set({ ...value, code: e.target.value })}
          />
        )}
      </Field>
    </fieldset>
  );
}

/** Provider-specific credential inputs. */
export function SecretFields({
  provider,
  form,
  set,
  errors,
  idPrefix,
}: {
  provider: SecretProvider;
  form: SecretForm;
  set: (patch: Partial<SecretForm>) => void;
  errors: SecretErrors;
  idPrefix: string;
}) {
  const text = (key: keyof SecretForm, label: string, opts: { secret?: boolean; hint?: ReactNode; placeholder?: string; required?: boolean } = {}) => (
    <Field label={label} hint={opts.hint} error={errors[key]}>
      {(p) => (
        <input
          {...p}
          {...(opts.secret ? secretInput : plainInput)}
          name={`${idPrefix}-${key}`}
          type={opts.secret ? "password" : "text"}
          value={form[key]}
          required={opts.required ?? true}
          placeholder={opts.placeholder}
          onChange={(e) => set({ [key]: e.target.value })}
        />
      )}
    </Field>
  );
  const places = text("places", placesLabel[provider], {
    required: false,
    hint: "Comma-separated; limits what the catalog lists. Empty: all.",
    placeholder: provider === "aws" ? "us-east-1, eu-central-1" : provider === "azure" ? "westeurope" : "us-central1-a",
  });
  if (provider === "aws") {
    return (
      <>
        {text("awsKeyId", "Access key ID", { placeholder: "AKIA…" })}
        {text("awsSecret", "Secret access key", { secret: true })}
        {text("awsSession", "Session token (optional)", { secret: true, required: false, hint: "Only for temporary keys; they stop working when they expire." })}
        {places}
      </>
    );
  }
  if (provider === "azure") {
    return (
      <>
        {text("azureTenant", "Directory (tenant) ID", { placeholder: "GUID or contoso.onmicrosoft.com" })}
        {text("azureClient", "Application (client) ID")}
        {text("azureSecret", "Client secret value", { secret: true })}
        {text("azureSubscription", "Subscription ID (optional)", { required: false, hint: "Empty when the principal sees exactly one enabled subscription." })}
        {text("azureGroup", "Resource group", { placeholder: "eridian-nodes", hint: "Existing group that will hold every server resource." })}
        {places}
      </>
    );
  }
  const summary = gcpKeySummary(form.gcpKey);
  return (
    <>
      <Field
        label="Service account JSON key"
        hint={summary ? `Key for ${summary}` : "Paste the whole downloaded key file."}
        error={errors.gcpKey}
      >
        {(p) => (
          <textarea
            {...p}
            {...plainInput}
            name={`${idPrefix}-gcpKey`}
            rows={6}
            value={form.gcpKey}
            required
            placeholder='{"type": "service_account", …}'
            onChange={(e) => set({ gcpKey: e.target.value })}
          />
        )}
      </Field>
      {places}
    </>
  );
}

function Stepper({ step }: { step: Step }) {
  const at = STEPS.findIndex((s) => s.id === step);
  return (
    <ol className="steps" aria-label="Add cloud account progress">
      {STEPS.map((s, i) => {
        const state = i < at ? "done" : i === at ? "current" : "todo";
        return (
          <li key={s.id} className={`step step-${state}`} aria-current={state === "current" ? "step" : undefined}>
            <span className="step-num" aria-hidden="true">
              {state === "done" ? "✓" : i + 1}
            </span>
            <span className="step-body">
              <span className="step-title">{s.title}</span>
              <span className="visually-hidden">, {state === "done" ? "done" : state === "current" ? "current step" : "not started"}</span>
            </span>
          </li>
        );
      })}
    </ol>
  );
}
function CheckResult({ chk }: { chk: CredentialCheck }) {
  if (chk.ok) {
    return (
      <p className="notice" role="status">
        Connection works{chk.account ? (
          <>
            {" "}
            · reaches <code>{chk.account}</code>
          </>
        ) : null}
        . Confirm with your password and save to connect the account.
      </p>
    );
  }
  return (
    <div className="form-error" role="alert">
      <p>
        Connection failed: {chk.error ?? "the provider rejected the credentials"} {chk.error_code ? <code>{chk.error_code}</code> : null}
      </p>
      {chk.missing?.length ? (
        <p>
          Missing permissions:{" "}
          {chk.missing.map((m) => (
            <code key={m}>{m} </code>
          ))}
        </p>
      ) : null}
    </div>
  );
}

const emptyReauth = (): Reauth => ({ password: "", code: "" });

/** The stepped "Add cloud account" flow. */
export function AddCloudAccount({
  providers,
  accounts,
  onSaved,
  onCancel,
  onUseConfig,
}: {
  providers: CloudProviderInfo[];
  accounts: CloudAccount[];
  onSaved: (a: CloudAccount) => void;
  onCancel: () => void;
  onUseConfig?: () => void;
}) {
  const available = SECRET_PROVIDERS.filter((p) => providers.some((x) => x.provider === p && x.available));
  const [step, setStep] = useState<Step>("provider");
  const [provider, setProvider] = useState<SecretProvider>(available[0] ?? "aws");
  const [form, setForm] = useState<SecretForm>(emptySecretForm);
  const [errors, setErrors] = useState<SecretErrors>({});
  const [name, setName] = useState("");
  const [reauth, setReauth] = useState<Reauth>(emptyReauth);
  // Bumped on every credential edit; Save needs a passing test of the current values.
  const [edits, setEdits] = useState(0);
  const [tested, setTested] = useState<{ at: number; chk: CredentialCheck } | null>(null);
  const [busy, setBusy] = useState<"" | "test" | "save">("");
  const [error, setError] = useState<ApiError | null>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => heading.current?.focus(), [step]);
  // Forget secrets when the flow closes.
  useEffect(
    () => () => {
      setForm(emptySecretForm());
      setReauth(emptyReauth());
    },
    [],
  );

  const set = (patch: Partial<SecretForm>) => {
    setForm((f) => ({ ...f, ...patch }));
    setEdits((n) => n + 1);
    setTested(null);
    setError(null);
  };
  const guide = GUIDES[provider];
  const kind = credentialKind(provider);
  const dupName = accounts.some((a) => a.provider === provider && a.name.toLowerCase() === name.trim().toLowerCase());
  const passed = !!tested && tested.at === edits && tested.chk.ok;

  const validated = () => {
    const r = buildSecret(provider, form);
    setErrors(r.errors);
    return r.data;
  };
  const fail = (e: unknown) => {
    const ae = toApiError(e);
    setError(ae);
    setErrors((x) => mergedErrors(provider, x, ae));
    return ae;
  };

  const test = async () => {
    const data = validated();
    if (!data) return;
    setBusy("test");
    setError(null);
    const at = edits;
    try {
      setTested({ at, chk: await credentials.test(kind, data) });
    } catch (e) {
      fail(e);
    } finally {
      setBusy("");
    }
  };

  // Save = store the credential (re-authenticated), then connect the account
  // with it; if connecting fails the just-stored credential is removed.
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const data = validated();
    if (!data || !passed || !name.trim() || !reauth.password) return;
    setBusy("save");
    setError(null);
    try {
      const stored = await credentials.create(kind, `${name.trim()} (${providerLabel(provider)})`, data, reauth);
      setForm(emptySecretForm());
      setReauth(emptyReauth());
      try {
        onSaved(await cloud.connect(provider, name.trim(), stored.id));
      } catch (err) {
        await credentials.remove(stored).catch(() => undefined);
        setEdits((n) => n + 1); // the secret was cleared: enter it again
        throw err;
      }
    } catch (err) {
      const ae = fail(err);
      if (isDataError(provider, ae)) setStep("credentials");
    } finally {
      setBusy("");
    }
  };

  const next = (e: FormEvent) => {
    e.preventDefault();
    if (step === "provider") setStep("guide");
    else if (step === "guide") setStep("credentials");
    else if (step === "credentials" && validated()) setStep("name");
  };
  const back = () => setStep(STEPS[Math.max(0, STEPS.findIndex((s) => s.id === step) - 1)]!.id);
  const cancel = () => {
    setForm(emptySecretForm());
    setReauth(emptyReauth());
    onCancel();
  };
  const ownField = (f?: string) => !!f && (isDataError(provider, error) || f === "name" || f === "password" || f === "code");

  return (
    <section className="panel stack" aria-labelledby="add-cloud-h">
      <div className="row-between">
        <h3 id="add-cloud-h">Add cloud account</h3>
        <button type="button" onClick={cancel}>
          Cancel
        </button>
      </div>
      {/* Wrapped: .steps carries a grid-area meant for the setup wizard layout. */}
      <div>
        <Stepper step={step} />
      </div>
      <form className="stack" onSubmit={step === "name" ? save : next} autoComplete="off" noValidate>
        {step === "provider" ? (
          <fieldset className="choices stack">
            <legend>
              <h4 ref={heading} tabIndex={-1}>
                Which provider?
              </h4>
            </legend>
            {SECRET_PROVIDERS.map((p) => {
              const ok = available.includes(p);
              return (
                <label key={p} className={`choice${ok ? "" : " disabled"}`}>
                  <input type="radio" name="cloud-provider" value={p} checked={provider === p} disabled={!ok} onChange={() => setProvider(p)} />
                  <span>
                    <strong>{providerLabel(p)}</strong>
                    <span className="muted small">{ok ? `Uses ${GUIDES[p].identity}` : "Not in this build"}</span>
                  </span>
                </label>
              );
            })}
            {onUseConfig ? (
              <p className="muted small">
                Credentials already in a file on the controller?{" "}
                <button type="button" className="link" onClick={onUseConfig}>
                  Use credentials from controller configuration
                </button>
              </p>
            ) : null}
          </fieldset>
        ) : null}

        {step === "guide" ? (
          <div className="stack">
            <h4 ref={heading} tabIndex={-1}>
              Prepare {providerLabel(provider)} access
            </h4>
            <p>
              Create {guide.identity} for Eridian. The controller checks access before saving and never creates anything during the check.
            </p>
            <ol className="steps-plain">
              {guide.steps.map((s) => (
                <li key={s}>{s}</li>
              ))}
            </ol>
            <details>
              <summary>Minimum permissions</summary>
              <ul className="link-list">
                {guide.permissions.map((p) => (
                  <li key={p}>
                    <code>{p}</code>
                  </li>
                ))}
              </ul>
            </details>
            {guide.note ? <p className="muted small">{guide.note}</p> : null}
          </div>
        ) : null}

        {step === "credentials" ? (
          <div className="stack">
            <h4 ref={heading} tabIndex={-1}>
              {providerLabel(provider)} credentials
            </h4>
            <p className="muted small">
              Stored only on the controller (encrypted, owner-only file); never shown again, returned by the API or written to logs and audit
              events.
            </p>
            <SecretFields provider={provider} form={form} set={set} errors={errors} idPrefix="add" />
          </div>
        ) : null}

        {step === "name" ? (
          <div className="stack">
            <h4 ref={heading} tabIndex={-1}>
              Name, test and save
            </h4>
            <Field label="Display name" error={fieldError(error, "name") ?? (dupName ? `A ${providerLabel(provider)} account with this name exists.` : undefined)}>
              {(p) => (
                <input
                  {...p}
                  {...plainInput}
                  value={name}
                  required
                  maxLength={100}
                  placeholder={`e.g. ${providerLabel(provider)} production`}
                  onChange={(e) => setName(e.target.value)}
                />
              )}
            </Field>
            {tested && tested.at === edits ? <CheckResult chk={tested.chk} /> : null}
            {passed ? <ReauthFields value={reauth} set={setReauth} error={error} idPrefix="add" /> : null}
            {error && !ownField(error.field) ? <InlineError error={error} /> : null}
          </div>
        ) : null}

        <div className="actions">
          {step !== "provider" ? (
            <button type="button" onClick={back} disabled={!!busy}>
              Back
            </button>
          ) : null}
          {step !== "name" ? (
            <button type="submit" className="primary" disabled={step === "provider" && available.length === 0}>
              Continue
            </button>
          ) : (
            <>
              <button type="button" onClick={() => void test()} disabled={!!busy}>
                {busy === "test" ? "Testing…" : "Test connection"}
              </button>
              <button type="submit" className="primary" disabled={!!busy || !passed || !name.trim() || dupName || !reauth.password}>
                {busy === "save" ? "Saving…" : "Save"}
              </button>
            </>
          )}
        </div>
        {step === "name" && !passed ? <p className="muted small">Save is available after a successful connection test.</p> : null}
      </form>
    </section>
  );
}

/** Inline rotation of a stored credential: new secret, checked, confirmed with the password, then replaced. */
export function RotateCredentials({ a, onDone, onCancel }: { a: CloudAccount; onDone: () => void; onCancel: () => void }) {
  const provider = a.provider;
  const [form, setForm] = useState<SecretForm>(emptySecretForm);
  const [reauth, setReauth] = useState<Reauth>(emptyReauth);
  const [errors, setErrors] = useState<SecretErrors>({});
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  useEffect(
    () => () => {
      setForm(emptySecretForm());
      setReauth(emptyReauth());
    },
    [],
  );
  if (!isSecretProvider(provider)) return null;
  const set = (patch: Partial<SecretForm>) => {
    setForm((f) => ({ ...f, ...patch }));
    setError(null);
  };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const r = buildSecret(provider, form);
    setErrors(r.errors);
    if (!r.data || !reauth.password) return;
    setBusy(true);
    setError(null);
    try {
      const entry = await credentials.get(a.credential_ref);
      await credentials.rotate(entry, r.data, reauth);
      setForm(emptySecretForm());
      setReauth(emptyReauth());
      onDone();
    } catch (err) {
      const ae = toApiError(err);
      setError(ae);
      setErrors((x) => mergedErrors(provider, x, ae));
    } finally {
      setBusy(false);
    }
  };
  const ownField = (f?: string) => !!f && (isDataError(provider, error) || f === "password" || f === "code");
  return (
    <form className="issued stack" onSubmit={submit} autoComplete="off" noValidate aria-label={`Rotate credentials of ${a.name}`}>
      <p>
        <strong>Rotate credentials of {a.name}.</strong> The new credentials must pass the access check and reach the same{" "}
        {providerLabel(provider)} account; the old secret is replaced only then. Other accounts using the same stored credential change too.
      </p>
      <SecretFields provider={provider} form={form} set={set} errors={errors} idPrefix={`rot-${a.id}`} />
      <ReauthFields value={reauth} set={setReauth} error={error} idPrefix={`rot-${a.id}`} />
      {error && !ownField(error.field) ? <InlineError error={error} /> : null}
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || !reauth.password}>
          {busy ? "Checking…" : "Test and rotate"}
        </button>
        <button
          type="button"
          onClick={() => {
            setForm(emptySecretForm());
            setReauth(emptyReauth());
            onCancel();
          }}
        >
          Cancel
        </button>
      </div>
    </form>
  );
}
