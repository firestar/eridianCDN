// Sites and groups: create, rename, delete (refused while servers use a
// site), with links to the inventory filtered by each.

import { Fragment, useState, type FormEvent } from "react";
import { api, type ApiError } from "../api/client";
import { EXPOSURES, type Exposure, type Session, type Site } from "../api/types";
import { Empty, ErrorState } from "../components/States";
import { linkHandler } from "../router";
import { Field, InlineError, toApiError } from "../setup";
import { canEdit, ConfirmButton, inventoryLink, type Labels } from "./common";
import { AgentSettingsPanel } from "./AgentSettings";
import { NodeSettingsPanel } from "./NodeSettings";
import { GroupReachPanel } from "./Reach";

export function LabelsView({ session, labels }: { session: Session; labels: Labels }) {
  const edit = canEdit(session);
  return (
    <div className="stack wide">
      <h2 id="area-sites" tabIndex={-1} className="visually-hidden">
        Sites and groups
      </h2>
      <p className="muted">Moving servers changes where content is published only when a service selects them.</p>
      {labels.error ? <ErrorState error={labels.error} onRetry={labels.reload} /> : null}
      <div className="grid">
        <LabelPanel kind="sites" title="Sites" items={labels.sites} edit={edit} onChanged={labels.reload} />
        <LabelPanel kind="groups" title="Groups" items={labels.groups} edit={edit} onChanged={labels.reload} />
      </div>
    </div>
  );
}

function LabelPanel({
  kind,
  title,
  items,
  edit,
  onChanged,
}: {
  kind: "sites" | "groups";
  title: string;
  items: Site[];
  edit: boolean;
  onChanged: () => void;
}) {
  const [name, setName] = useState("");
  const [desc, setDesc] = useState("");
  const [exposure, setExposure] = useState<Exposure>("public");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [editing, setEditing] = useState<string | null>(null);
  const [filter, setFilter] = useState("");
  const [settingsFor, setSettingsFor] = useState<string | null>(null);
  const [reachFor, setReachFor] = useState<string | null>(null);
  const one = kind === "sites" ? "site" : "group";

  const run = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      onChanged();
      return true;
    } catch (e) {
      setError(toApiError(e));
      return false;
    } finally {
      setBusy(false);
    }
  };
  const create = async (e: FormEvent) => {
    e.preventDefault();
    if (await run(() => api.createLabel(kind, name.trim(), desc.trim(), exposure))) {
      setName("");
      setDesc("");
      setExposure("public");
    }
  };
  const del = (s: Site) => void run(() => api.deleteLabel(kind, s.id, s.revision));
  const f = filter.trim().toLowerCase();
  const shown = f ? items.filter((s) => s.name.toLowerCase().includes(f) || s.id.includes(f)) : items;

  return (
    <section className="panel stack" aria-labelledby={`${kind}-h`}>
      <h3 id={`${kind}-h`}>
        {title} <span className="muted small">({items.length})</span>
      </h3>
      {edit ? (
        <form className="form-row" onSubmit={create} aria-label={`Create ${one}`}>
          <Field label="Name">{(p) => <input {...p} value={name} maxLength={128} required onChange={(e) => setName(e.target.value)} />}</Field>
          <Field label="Description">{(p) => <input {...p} value={desc} maxLength={512} onChange={(e) => setDesc(e.target.value)} />}</Field>
          {kind === "sites" ? <ExposureSelect value={exposure} onChange={setExposure} /> : null}
          <button type="submit" className="primary" disabled={busy || !name.trim()}>
            Create {one}
          </button>
        </form>
      ) : null}
      <InlineError error={error} />
      {items.length > 8 ? (
        <Field label={`Find ${one}`}>{(p) => <input {...p} type="search" value={filter} onChange={(e) => setFilter(e.target.value)} />}</Field>
      ) : null}
      {items.length === 0 ? <Empty title={`No ${kind} yet`} /> : null}
      {shown.length ? (
        <ul className="label-list">
          {shown.map((s) =>
            editing === s.id ? (
              <EditRow
                key={s.id}
                s={s}
                site={kind === "sites"}
                busy={busy}
                onCancel={() => setEditing(null)}
                onSave={async (n, d, ex) => (await run(() => api.updateLabel(kind, s.id, s.revision, n, d, s, ex))) && setEditing(null)}
              />
            ) : (
              <Fragment key={s.id}>
                <li>
                  <div>
                    <strong>{s.name}</strong>
                    {s.description ? <span className="muted"> · {s.description}</span> : null}
                    {kind === "sites" && s.exposure === "internal" ? (
                      <>
                        {" "}
                        <span className="badge" title="Edges here serve only clients on private networks">
                          Internal
                        </span>
                      </>
                    ) : null}
                    <div className="muted small mono">{s.id}</div>
                  </div>
                  <div className="actions">
                    <a
                      className="button"
                      aria-label={`Servers in ${s.name}`}
                      href={inventoryLink(kind === "sites" ? { site: s.id } : { group: s.id })}
                      onClick={linkHandler(inventoryLink(kind === "sites" ? { site: s.id } : { group: s.id }))}
                    >
                      Servers
                    </a>
                    {kind === "groups" ? (
                      <button
                        type="button"
                        aria-expanded={settingsFor === s.id}
                        aria-controls={`agent-${s.id}`}
                        aria-label={`Agent defaults for ${s.name}`}
                        onClick={() => setSettingsFor(settingsFor === s.id ? null : s.id)}
                      >
                        Agent defaults
                      </button>
                    ) : null}
                    {kind === "groups" ? (
                      <button
                        type="button"
                        aria-expanded={reachFor === s.id}
                        aria-controls={`reach-${s.id}`}
                        aria-label={`Reachability for ${s.name}`}
                        onClick={() => setReachFor(reachFor === s.id ? null : s.id)}
                      >
                        Reachability
                      </button>
                    ) : null}
                    {edit ? (
                      <>
                        <button type="button" onClick={() => setEditing(s.id)} aria-label={`Rename ${s.name}`}>
                          Rename
                        </button>
                        <ConfirmButton label="Delete" name={`Delete ${s.name}`} message={`Delete ${one} ${s.name}?`} disabled={busy} onConfirm={() => del(s)} />
                      </>
                    ) : null}
                  </div>
                </li>
                {kind === "groups" && settingsFor === s.id ? (
                  <li id={`agent-${s.id}`} className="label-settings">
                    <AgentSettingsPanel kind="groups" id={s.id} name={s.name} edit={edit} />
                    <NodeSettingsPanel target={{ kind: "groups", id: s.id }} title={`Node settings · ${s.name}`} edit={edit} />
                  </li>
                ) : null}
                {kind === "groups" && reachFor === s.id ? (
                  <li id={`reach-${s.id}`} className="label-settings">
                    <GroupReachPanel id={s.id} name={s.name} edit={edit} />
                  </li>
                ) : null}
              </Fragment>
            ),
          )}
        </ul>
      ) : null}
    </section>
  );
}

/** Card PD3: whether a site's edges serve any client or only clients on private networks. */
function ExposureSelect({ value, onChange }: { value: Exposure; onChange: (e: Exposure) => void }) {
  return (
    <Field label="Edge exposure" hint={EXPOSURES.find((x) => x.value === value)?.help}>
      {(p) => (
        <select {...p} value={value} onChange={(e) => onChange(e.target.value as Exposure)}>
          {EXPOSURES.map((x) => (
            <option key={x.value} value={x.value}>
              {x.label}
            </option>
          ))}
        </select>
      )}
    </Field>
  );
}

function EditRow({
  s,
  site,
  busy,
  onSave,
  onCancel,
}: {
  s: Site;
  site: boolean;
  busy: boolean;
  onSave: (n: string, d: string, exposure?: Exposure) => void;
  onCancel: () => void;
}) {
  const [name, setName] = useState(s.name);
  const [desc, setDesc] = useState(s.description ?? "");
  const [exposure, setExposure] = useState<Exposure>(s.exposure ?? "public");
  return (
    <li>
      <form
        className="form-row"
        onSubmit={(e) => {
          e.preventDefault();
          onSave(name.trim(), desc.trim(), site ? exposure : undefined);
        }}
      >
        <Field label="Name">{(p) => <input {...p} value={name} maxLength={128} required autoFocus onChange={(e) => setName(e.target.value)} />}</Field>
        <Field label="Description">{(p) => <input {...p} value={desc} maxLength={512} onChange={(e) => setDesc(e.target.value)} />}</Field>
        {site ? <ExposureSelect value={exposure} onChange={setExposure} /> : null}
        <button type="submit" className="primary" disabled={busy || !name.trim()}>
          Save
        </button>
        <button type="button" onClick={onCancel}>
          Cancel
        </button>
      </form>
    </li>
  );
}
