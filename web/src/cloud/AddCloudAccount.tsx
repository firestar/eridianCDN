// Add cloud account (v25; v49 every provider of the registry): pick provider
// → setup instructions → credentials → name → Test connection → confirm
// with password → Save. Secrets are typed or pasted here, stored by the
// controller as a stored credential (generic /api/v1/credentials, kind
// cloud.<provider>; encrypted 0600 file) and never shown or returned again;
// the form forgets them after a save or cancel. Only providers the
// controller lists (GET /cloud-providers) are offered.

import { useEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { CopyButton, Field, fieldError, InlineError, toApiError } from "../setup";
import { cloud, credentialKind, type AccessHelp, type CloudAccount, type CloudProviderInfo, type CloudReadiness, type ReadinessCheck } from "./api";
import { credentials, type CredentialCheck, type Reauth } from "./credentialsApi";
import {
  AWS_KEY_HINT,
  AZURE_DISK_SKUS,
  type AzureDiskSku,
  buildSecret,
  emptySecretForm,
  formField,
  gcpKeySummary,
  guideFor,
  isSecretProvider,
  secretFields,
  secretShape,
  withoutSecrets,
  type CopyBlock,
  type SecretErrors,
  type SecretForm,
  type SecretProvider,
} from "./credentials";
import { providerLabel } from "./model";
import { consoleProviders, OVH_SUBSIDIARIES, providerMeta } from "./providers";
import "./cloud.css";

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

/** Form fields holding text (rendered as text inputs). */
type TextKey = { [K in keyof SecretForm]: SecretForm[K] extends string ? (string extends SecretForm[K] ? K : never) : never }[keyof SecretForm];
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
  const text = (key: TextKey, label: string, opts: { secret?: boolean; hint?: ReactNode; placeholder?: string; required?: boolean } = {}) => (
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
  // No region list here: every region the provider offers is used; the
  // account's Settings (Allowed regions) is the only limit.
  const meta = providerMeta(provider);
  const word = meta.region;
  const shape = secretShape(provider);
  const places = (
    <p className="muted small">
      Every {word} the provider offers is available. To limit them, use the account&apos;s Settings (Allowed regions); no keys are needed for that.
    </p>
  );
  if (shape === "token") {
    const tk = meta.token;
    return (
      <>
        {text("apiToken", tk?.label ?? "API token", { secret: true, placeholder: tk?.placeholder, hint: tk?.hint })}
        {places}
      </>
    );
  }
  if (shape === "ovh") {
    return (
      <>
        {text("ovhUser", "OpenStack user name", { placeholder: "user-…", hint: "Public Cloud > Users & Roles > Add user (role Compute Operator and Network Operator); the name starts with user-." })}
        {text("ovhPassword", "OpenStack password", { secret: true, hint: "Shown once when the user is created." })}
        {text("ovhProject", "Project ID", { placeholder: "32 hex digits", hint: "Public Cloud > the project name > copy its ID (OpenStack tenant ID)." })}
        <Field
          label="OVHcloud subsidiary"
          hint="The country your OVHcloud account belongs to. United States accounts sign in at OVHcloud US; every other one at auth.cloud.ovh.net."
          error={errors.ovhSubsidiary}
        >
          {(p) => (
            <Combobox
              id={p.id}
              value={form.ovhSubsidiary}
              options={OVH_SUBSIDIARIES}
              onChange={(v) => set({ ovhSubsidiary: v })}
              placeholder="Search countries"
              {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
              {...(p["aria-invalid"] ? { invalid: true } : {})}
            />
          )}
        </Field>
        {places}
      </>
    );
  }
  if (shape === "aws") {
    return (
      <>
        {text("awsKeyId", "Access key ID", { placeholder: AWS_KEY_HINT, hint: "AKIA… for an IAM user; ASIA… for temporary keys (then the session token is required)." })}
        {text("awsSecret", "Secret access key", { secret: true })}
        {text("awsSession", "Session token (optional)", { secret: true, required: false, hint: "Only for temporary keys; they stop working when they expire." })}
        {places}
      </>
    );
  }
  if (shape === "azure") {
    return (
      <>
        {text("azureTenant", "Directory (tenant) ID", { placeholder: "GUID or contoso.onmicrosoft.com" })}
        {text("azureClient", "Application (client) ID")}
        {text("azureSecret", "Client secret value", { secret: true })}
        {text("azureSubscription", "Subscription ID (optional)", { required: false, hint: "Empty when the principal sees exactly one enabled subscription." })}
        {text("azureGroup", "Resource group", { placeholder: "eridian-nodes", hint: "Existing group that will hold every server resource." })}
        {text("azureSshKey", "SSH public key (optional)", {
          required: false,
          placeholder: "ssh-ed25519 AAAA… you@host",
          hint: "Installed for the Linux administrator (eridianadmin) so you can sign in over SSH. Empty: nobody can sign in; password sign-in is always off.",
        })}
        {places}
        <fieldset className="stack">
          <legend className="small">Server options</legend>
          <p className="muted small">VM sizes are limited per account: after connecting, open the account's Settings (allowed sizes).</p>
          <Field
            label="OS disk type"
            hint="Premium SSD needs a size with Premium storage support; choose Standard SSD or Standard HDD to offer the other sizes too."
            error={errors.azureDiskSku}
          >
            {(p) => (
              <select
                {...p}
                name={`${idPrefix}-azureDiskSku`}
                value={form.azureDiskSku || "Premium_LRS"}
                onChange={(e) => set({ azureDiskSku: e.target.value === "Premium_LRS" ? "" : (e.target.value as AzureDiskSku) })}
              >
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
                name={`${idPrefix}-azurePublicIp`}
                type="checkbox"
                role="switch"
                aria-describedby={`${idPrefix}-azurePublicIp-hint`}
                checked={form.azurePublicIp}
                onChange={(e) => set({ azurePublicIp: e.target.checked })}
              />{" "}
              Public IPv4 address per server
            </label>
            <p id={`${idPrefix}-azurePublicIp-hint`} className="field-hint">
              On: each server gets a static public IPv4 (priced in). Off: the subnet needs outbound internet access (NAT gateway or firewall).
            </p>
            {errors.azurePublicIp ? <p className="field-error">{errors.azurePublicIp}</p> : null}
          </div>
        </fieldset>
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

/** Outcome of Test connection. */
export function CheckResult({ chk }: { chk: CredentialCheck }) {
  const unverified = chk.unverified?.length ? <UnverifiedList items={chk.unverified} /> : null;
  if (chk.ok) {
    return (
      <div className="stack">
        <p className="notice" role="status">
          Connection works{chk.account ? (
            <>
              {" "}
              · reaches <code>{chk.account}</code>
            </>
          ) : null}
          . Confirm with your password and save to connect the account.
        </p>
        {unverified}
      </div>
    );
  }
  // Authentication worked but permissions are missing: say what was
  // reached and list what is missing once (the message only counts them).
  if (chk.account && chk.missing?.length) {
    return (
      <div className="form-error stack" role="alert">
        <p>
          Reached <code>{chk.account}</code>; missing permissions:
        </p>
        <MissingList missing={chk.missing} help={chk.help} />
        {unverified}
        <p className="small">Add them to the policy or role from the guide (Back → Prepare access), then test again. Nothing was created.</p>
      </div>
    );
  }
  return (
    <div className="form-error stack" role="alert">
      <p>
        Connection failed: {chk.error ?? "the provider rejected the credentials"} {chk.error_code ? <code>{chk.error_code}</code> : null}
      </p>
      {chk.missing?.length ? <MissingList missing={chk.missing} help={chk.help} /> : null}
    </div>
  );
}

/** Permissions the check could not confirm (neither allowed nor clearly denied): never shown as passed. */
export function UnverifiedList({ items }: { items: string[] }) {
  return (
    <div className="unverified-list">
      <p className="small">
        <strong>Not verified</strong> (the provider gave no clear answer to the dry-run check):
      </p>
      <ul className="missing-list">
        {items.map((m) => (
          <li key={m}>
            <code>{m}</code>
          </li>
        ))}
      </ul>
      <p className="small">Make sure the policy from the guide grants them; a refusal at provisioning time names the action.</p>
    </div>
  );
}

/** Missing permissions or APIs, each with its help text and link when the provider gave one. */
export function MissingList({ missing, help }: { missing: string[]; help?: AccessHelp[] }) {
  return (
    <ul className="missing-list">
      {missing.map((m) => {
        const h = help?.find((x) => x.item === m);
        return (
          <li key={m}>
            <code>{m}</code>
            {h ? (
              <span className="small">
                {" — "}
                {h.text}
                {h.url ? (
                  <>
                    {" "}
                    <a href={h.url} target="_blank" rel="noreferrer noopener">
                      Open in the provider console<span className="visually-hidden"> (opens a new tab)</span>
                    </a>
                  </>
                ) : null}
              </span>
            ) : null}
          </li>
        );
      })}
    </ul>
  );
}

/** A policy, role or script to copy, with an accessible, keyboard-operable copy button. */
export function CopyBlockView({ block }: { block: CopyBlock }) {
  const labelId = `copy-${block.id}-label`;
  return (
    <section className="copy-block" aria-labelledby={labelId}>
      <div className="copy-block-head">
        <h5 id={labelId}>
          {block.label}
          {block.filename ? (
            <span className="muted small">
              {" "}
              · save as <code>{block.filename}</code>
            </span>
          ) : null}
        </h5>
        <CopyButton text={block.text} label={block.label} />
      </div>
      {block.hint ? <p className="muted small">{block.hint}</p> : null}
      <pre className="copy-block-text" tabIndex={0} aria-labelledby={labelId} data-language={block.language}>
        <code>{block.text}</code>
      </pre>
    </section>
  );
}

const readinessIcon: Record<ReadinessCheck["status"], string> = { ok: "✓", warning: "!", blocking: "✕" };
const readinessWord: Record<ReadinessCheck["status"], string> = { ok: "OK", warning: "Warning", blocking: "Blocking" };

/** Package states in readiness (card PD2): the controller downloads and verifies each package itself. */
const packageStateText: Record<string, string> = {
  verified: "verified in the controller's store",
  reachable: "reachable; downloaded and verified on first use",
  unreachable: "not reachable from the controller",
  checking: "checking",
  missing: "no package",
};

/** The controller's provisioning readiness as a checklist with how-to-fix text. */
export function ReadinessList({ readiness, only }: { readiness: CloudReadiness; only?: ReadinessCheck["status"][] }) {
  const checks = only ? readiness.checks.filter((c) => only.includes(c.status)) : readiness.checks;
  return (
    <ul className="readiness-list">
      {checks.map((c) => (
        <li key={c.id} className={`readiness-${c.status}`}>
          <span className="readiness-icon" aria-hidden="true">
            {readinessIcon[c.status]}
          </span>
          <span className="stack-tight">
            <span>
              <span className="visually-hidden">{readinessWord[c.status]}: </span>
              <strong>{c.title}</strong>
            </span>
            {c.detail ? <span className="small">{c.detail}</span> : null}
            {c.status !== "ok" && c.fix ? (
              <span className="small">
                <strong>How to fix:</strong> {c.fix}
              </span>
            ) : null}
            {c.status !== "ok" && (c.setting_key || c.config_key || c.doc) ? (
              <span className="muted small">
                {c.setting_key || c.config_key ? (
                  <>
                    Setting <code>{c.setting_key || c.config_key}</code>
                  </>
                ) : null}
                {(c.setting_key || c.config_key) && c.doc ? " · " : null}
                {c.doc ? (
                  <>
                    See <code>{c.doc}</code>
                  </>
                ) : null}
              </span>
            ) : null}
          </span>
        </li>
      ))}
      {!only && readiness.packages.some((p) => p.state) ? (
        <li className="readiness-packages">
          <details>
            <summary>Packages the controller copies to new servers</summary>
            <ul className="small">
              {readiness.packages.map((p) => (
                <li key={`${p.os}/${p.arch}/${p.format}`}>
                  {p.os} {p.arch} {p.format}: <strong>{packageStateText[p.state ?? "missing"] ?? p.state}</strong>
                  {p.source ? <span className="muted"> ({p.source === "feed" ? "signed release feed" : "custom"})</span> : null}
                  {p.detail ? <span className="muted"> — {p.detail}</span> : null}
                </li>
              ))}
            </ul>
          </details>
        </li>
      ) : null}
    </ul>
  );
}
const emptyReauth = (): Reauth => ({ password: "", code: "" });

/** The stepped "Add cloud account" flow. */
export function AddCloudAccount({
  providers,
  accounts,
  readiness,
  onSaved,
  onCancel,
  onUseConfig,
}: {
  providers: CloudProviderInfo[];
  accounts: CloudAccount[];
  /** Controller provisioning readiness (GET /cloud-providers), shown as a checklist in the guide. */
  readiness?: CloudReadiness;
  onSaved: (a: CloudAccount) => void;
  onCancel: () => void;
  onUseConfig?: () => void;
}) {
  const listed = consoleProviders(providers);
  const available = listed.filter((x) => x.available).map((x) => x.meta.id);
  const [step, setStep] = useState<Step>("provider");
  const [provider, setProviderState] = useState<SecretProvider>(available[0] ?? "aws");
  const setProvider = (p: SecretProvider) => {
    setProviderState(p);
    setErrors({});
    setTested(null);
    setError(null);
  };
  const [form, setForm] = useState<SecretForm>(emptySecretForm);
  const [errors, setErrors] = useState<SecretErrors>({});
  const [name, setName] = useState("");
  const [reauth, setReauth] = useState<Reauth>(emptyReauth);
  // Bumped on every credential edit; Save needs a passing test of the current values.
  const [edits, setEdits] = useState(0);
  const [tested, setTested] = useState<{ at: number; chk: CredentialCheck } | null>(null);
  const [busy, setBusy] = useState<"" | "test" | "save">("");
  const [error, setError] = useState<ApiError | null>(null);
  // Shown on the credentials step after a save or test sent the user back.
  const [notice, setNotice] = useState("");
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
  const guide = guideFor(provider);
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
      const chk = await credentials.test(kind, data);
      setTested({ at, chk });
      // A failure about one credential field (data.regions ...): show it
      // next to that input.
      const f = !chk.ok ? formField(provider, chk.field) : undefined;
      if (f) {
        setErrors((x) => ({ ...x, [f]: chk.error ?? "The provider rejected this value." }));
        setNotice("The provider rejected one of the values below; correct it, then continue and test again.");
        setStep("credentials");
      }
    } catch (e) {
      const ae = fail(e);
      if (isDataError(provider, ae)) setStep("credentials");
    } finally {
      setBusy("");
    }
  };

  // Save = store the credential (re-authenticated), then connect the account
  // with it; if connecting fails the just-stored credential is removed and
  // the user goes back to the credentials step: the secret was wiped from
  // the form after storing, so it must be entered (and tested) again.
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const data = validated();
    if (!data || !passed || !name.trim() || !reauth.password) return;
    setBusy("save");
    setError(null);
    let stored: Awaited<ReturnType<typeof credentials.create>> | null = null;
    try {
      stored = await credentials.create(kind, `${name.trim()} (${providerLabel(provider)})`, data, reauth);
      setForm(withoutSecrets);
      setReauth(emptyReauth());
      onSaved(await cloud.connect(provider, name.trim(), stored.id));
    } catch (err) {
      const ae = fail(err);
      if (stored) {
        await credentials.remove(stored).catch(() => undefined);
        setEdits((n) => n + 1); // invalidates the passed test
        setTested(null);
        const secret = secretFields(provider)[0]!;
        setErrors((x) => ({ ...mergedErrors(provider, x, ae), [secret]: "Enter it again: it was cleared after the failed save." }));
        const why = /[.!?]$/.test(ae.message) ? ae.message : `${ae.message}.`;
        setNotice(`Connecting the account failed: ${why} For safety the secret was cleared. Enter it again, then test and save.`);
        setStep("credentials");
      } else if (isDataError(provider, ae)) setStep("credentials");
    } finally {
      setBusy("");
    }
  };

  const next = (e: FormEvent) => {
    e.preventDefault();
    if (step === "provider") setStep("guide");
    else if (step === "guide") setStep("credentials");
    else if (step === "credentials" && validated()) {
      setNotice("");
      setStep("name");
    }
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
            <div className="provider-choices">
              {listed.map(({ meta: m, available: ok }) => {
                const facts = [`Uses ${guideFor(m.id).identity}`, m.linuxOnly ? "Linux only" : "", m.currency !== "USD" ? `bills in ${m.currency}` : ""].filter(Boolean);
                return (
                  <label key={m.id} className={`choice provider-choice${ok ? "" : " disabled"}`}>
                    <input type="radio" name="cloud-provider" value={m.id} checked={provider === m.id} disabled={!ok} onChange={() => setProvider(m.id)} />
                    <span>
                      <strong>{m.label}</strong>
                      <span className="muted small">{ok ? facts.join(" \u00b7 ") : "Not in this build"}</span>
                    </span>
                  </label>
                );
              })}
            </div>
            {listed.length === 0 ? <p className="muted">This controller offers no cloud provider for console credentials.</p> : null}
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
          <div className="stack cloud-guide">
            <h4 ref={heading} tabIndex={-1}>
              Prepare {providerLabel(provider)} access
            </h4>
            <p>
              Create {guide.identity} for Eridian{guide.permissions.length ? " with the permissions below" : ""}. The controller checks access before saving and
              never creates anything billable during the check.
            </p>
            {readiness ? (
              <section className="stack-tight" aria-labelledby="cloud-ready-h">
                <h5 id="cloud-ready-h">This controller</h5>
                <p className="muted small">The controller dials new servers from its egress address and installs them; nothing connects to it. Fix warnings before provisioning; accounts can be added now.</p>
                <ReadinessList readiness={readiness} />
              </section>
            ) : null}
            <h5>Steps</h5>
            <ol className="steps-plain">
              {guide.steps.map((s) => (
                <li key={s}>{s}</li>
              ))}
            </ol>
            {guide.services?.length ? (
              <section aria-labelledby="cloud-guide-services">
                <h5 id="cloud-guide-services">APIs to enable</h5>
                <ul className="perm-list">
                  {guide.services.map((s) => (
                    <li key={s}>
                      <code>{s}</code>
                    </li>
                  ))}
                </ul>
              </section>
            ) : null}
            {guide.permissions.length ? (
              <section aria-labelledby="cloud-guide-perms">
                <h5 id="cloud-guide-perms">
                  Permissions ({guide.permissions.length}) <span className="muted small">the access check looks for exactly these</span>
                </h5>
                <ul className="perm-list">
                  {guide.permissions.map((p) => (
                    <li key={p}>
                      <code>{p}</code>
                    </li>
                  ))}
                </ul>
              </section>
            ) : null}
            {guide.optionalPermissions?.length ? (
              <section aria-labelledby="cloud-guide-optional">
                <h5 id="cloud-guide-optional">
                  Optional permissions ({guide.optionalPermissions.length}){" "}
                  <span className="muted small">not checked; grant them for the features that need them</span>
                </h5>
                <ul className="perm-list">
                  {guide.optionalPermissions.map((o) => (
                    <li key={o.permission}>
                      <code>{o.permission}</code> <span className="muted small">(optional, {o.neededFor})</span>
                    </li>
                  ))}
                </ul>
              </section>
            ) : null}
            {guide.copyBlocks.map((b) => (
              <CopyBlockView key={b.id} block={b} />
            ))}
            {guide.notes.length ? (
              <ul className="muted small guide-notes">
                {guide.notes.map((n) => (
                  <li key={n}>{n}</li>
                ))}
              </ul>
            ) : null}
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
            {notice ? (
              <p className="form-error" role="alert">
                {notice}
              </p>
            ) : null}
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
        {providerLabel(provider)} account; the old secret is replaced only then. Other accounts using the same stored credential change too. Every
        field below is replaced, including the optional ones (empty means the default).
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
