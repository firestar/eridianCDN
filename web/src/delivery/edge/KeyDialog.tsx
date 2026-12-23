// A new signing key (contract v47 section 9.4). The key is made in the
// browser and shown once, because the customer's application needs it to
// sign links; the controller stores it and never returns it. Storing it
// needs the user's password, and an MFA code when enabled.

import { useEffect, useRef, useState, type FormEvent } from "react";
import { createPortal } from "react-dom";
import type { ApiError } from "../../api/client";
import type { Reauth, StoredCredential } from "../../cloud/credentialsApi";
import { CopyButton, Field, fieldError, InlineError, toApiError } from "../../setup";
import { Dialog } from "../../ui";
import { edgeApi } from "./api";
import { newSigningKey } from "./model";

export function KeyDialog({ open, onClose, onCreated }: { open: boolean; onClose: () => void; onCreated: (k: StoredCredential) => void }) {
  const [name, setName] = useState("");
  const [reauth, setReauth] = useState<Reauth>({ password: "" });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  // The key exists only here until the dialog closes.
  const [made, setMade] = useState<{ entry: StoredCredential; key: string } | null>(null);
  const [saved, setSaved] = useState(false);
  // The dialog changes under the user's hands when the key arrives: move focus to the key.
  const keyRef = useRef<HTMLElement>(null);
  const madeId = made?.entry.id;
  useEffect(() => {
    if (madeId) keyRef.current?.focus();
  }, [madeId]);

  const close = () => {
    if (busy) return;
    setName("");
    setReauth({ password: "" });
    setError(null);
    setMade(null);
    setSaved(false);
    onClose();
  };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    // The dialog sits inside the service form in React's tree: its submit must not save the service.
    e.stopPropagation();
    if (busy || !name.trim() || !reauth.password) return;
    setBusy(true);
    setError(null);
    try {
      const key = newSigningKey();
      const entry = await edgeApi.createSigningKey(name.trim(), key, reauth);
      setMade({ entry, key });
      setReauth({ password: "" });
      onCreated(entry);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };

  return createPortal(
    <Dialog
      open={open}
      title={made ? "Copy the key now" : "Create a signing key"}
      onClose={close}
      // The key cannot be shown again: closing needs the acknowledgement.
      dismissible={!busy && (!made || saved)}
      footer={
        made ? (
          <button type="button" className="primary" disabled={!saved} onClick={close}>
            Done
          </button>
        ) : (
          <>
            <button type="button" onClick={close} disabled={busy}>
              Cancel
            </button>
            <button type="submit" form="eg-key-form" className="primary" disabled={busy || !name.trim() || !reauth.password}>
              {busy ? "Creating…" : "Create key"}
            </button>
          </>
        )
      }
    >
      {made ? (
        <div className="stack">
          <p>
            <strong>{made.entry.name}</strong> is stored and chosen for this service. Give the key to the application that signs your links. It is shown only now.
          </p>
          <div className="cmd-row">
            <code ref={keyRef} className="cmd-text eg-key" tabIndex={0} aria-label="Signing key">
              {made.key}
            </code>
            <CopyButton text={made.key} label="signing key" />
          </div>
          <p className="muted small">
            Anyone who has the key can make links to this service. Keep it out of web pages and source code. Key ID: <span className="mono">{made.entry.id}</span>
          </p>
          <label className="check">
            <input type="checkbox" checked={saved} data-autofocus onChange={(e) => setSaved(e.target.checked)} />
            I saved the key
          </label>
        </div>
      ) : (
        <form id="eg-key-form" className="stack" onSubmit={submit}>
          <p className="muted small">A random 256-bit key is made in this browser, stored encrypted on the controller and sent only to the servers that serve the service.</p>
          <Field label="Key name" hint="For you to recognise it, e.g. shop links 2027." error={fieldError(error, "name")}>
            {(p) => <input {...p} value={name} maxLength={128} data-autofocus onChange={(e) => setName(e.target.value)} />}
          </Field>
          <Field label="Your password" hint="Confirms it is you: secret material is about to be stored." error={fieldError(error, "password")}>
            {(p) => <input {...p} type="password" autoComplete="current-password" value={reauth.password} onChange={(e) => setReauth({ ...reauth, password: e.target.value })} />}
          </Field>
          <Field label="MFA code" hint="When two-factor authentication is on." error={fieldError(error, "code")}>
            {(p) => <input {...p} inputMode="numeric" autoComplete="one-time-code" value={reauth.code ?? ""} onChange={(e) => setReauth({ ...reauth, code: e.target.value })} />}
          </Field>
          <InlineError error={error && !["name", "password", "code"].includes(error.field ?? "") ? error : null} />
        </form>
      )}
    </Dialog>,
    document.body,
  );
}
