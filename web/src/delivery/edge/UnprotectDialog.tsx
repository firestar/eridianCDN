// The confirmation for removing a protection (contract v47 section 13.3).
// The server refuses such a write without allow_unprotect, so that a script
// cannot drop a protection by accident; a person has to see what becomes
// public and say yes.

import { useEffect, useState } from "react";
import { ReviewDialog } from "../../ui";
import { becomesPublic } from "./model";

export function UnprotectDialog({
  fields,
  service,
  action,
  busy,
  error,
  onConfirm,
  onClose,
}: {
  /** JSON paths of the protections removed; null: closed. */
  fields: readonly string[] | null;
  service: string;
  /** What goes on after the confirmation, e.g. "Start rollout". */
  action: string;
  busy?: boolean;
  error?: string | undefined;
  onConfirm: () => void;
  onClose: () => void;
}) {
  const [sure, setSure] = useState(false);
  const open = !!fields;
  useEffect(() => {
    if (!open) setSure(false);
  }, [open]);
  const list = becomesPublic(fields ?? []);
  return (
    <ReviewDialog
      open={open}
      title={`Remove protection from ${service}?`}
      changes={list.map((p) => ({ label: p.name, before: "On", after: "Removed" }))}
      danger
      impact={
        <div className="stack">
          <p>
            <strong>This becomes public:</strong>
          </p>
          <ul className="eg-public">
            {list.map((p) => (
              <li key={p.field}>{p.effect}</li>
            ))}
          </ul>
          <p>Files that were already copied or cached elsewhere stay where they are. The change is written to the audit log.</p>
          <label className="check">
            <input type="checkbox" checked={sure} data-autofocus onChange={(e) => setSure(e.target.checked)} />
            I understand what becomes public
          </label>
        </div>
      }
      confirmLabel={`Remove protection and ${action.charAt(0).toLowerCase()}${action.slice(1)}`}
      blocked={!sure}
      busy={!!busy}
      error={error}
      onConfirm={onConfirm}
      onClose={onClose}
    />
  );
}
