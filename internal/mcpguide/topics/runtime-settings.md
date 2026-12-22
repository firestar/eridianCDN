---
id: runtime-settings
title: Runtime settings
category: feature
summary: Every setting is managed in the console, the API and MCP. One versioned cluster settings document with validation, If-Match writes, history, rollback and per-node delivery; file values are imported once and are seeds afterwards.
keywords: settings, runtime settings, cluster settings, configuration, file seed, import, shadowed, rollback, history, if-match
related: settings.origins.allow_networks, controller.allow_origin_networks, agent-settings, transport-settings, config-precedence
sources: api/v1/cluster_settings.go, internal/clustersettings/service.go, docs/architecture.md
---
## Change a setting over MCP

1. `eridian_settings_get`: the keys with their limits, current values and
   sources. `eridian_help` with a `query` finds the right key.
2. `eridian_settings_set` with only the keys to change (`null` returns a key to
   its default). The first call is a preview; show it to the user.
3. Call again with `mode: "apply"` and the `confirmation`. It applies at once.

Undo: `eridian_settings_history`, then `eridian_settings_rollback`.

The controller keeps one versioned document per scope. A catalog
(`GET /api/v1/settings/catalog`) gives each key's type, limits, default, the
configuration-file key that seeds it and who reads it. Keys missing from the
document use their default. Server keys are resolved per server (server → group
→ cluster default → its file, see `agent-settings`).

**File values are imported once.** A controller start imports the file value of
each key that was not imported before, as a revision by `system:import`. After
that the stored value wins, and `eridian_settings_get` marks the file value as
shadowed. File values are never deleted, so a downgrade still finds them.

**Workflow (console Settings):** edit a section → validate → review the
diff → save (If-Match on the current revision; a concurrent change is
reported) → watch per-server delivery (applied, pending, offline, failed).
History keeps 20 earlier versions; rollback writes the chosen one (or the
defaults, revision 0) as a new revision. Source badges show where each value
comes from: default, file seed, cluster, group or server.

**API:** `GET /api/v1/settings/cluster` (cluster.read),
`POST /api/v1/settings/cluster/validate` (writes nothing),
`PUT /api/v1/settings/cluster` and `POST /api/v1/settings/cluster/rollback`
(cluster.edit, If-Match; identical values are refused). PUT replaces every
value: keys left out return to their defaults.

**MCP:** `eridian_settings_get`, `eridian_settings_validate`,
`eridian_settings_set` (preview → confirm → apply; values merge into the
current document, null resets a key), `eridian_settings_history` and
`eridian_settings_rollback`. The `document` argument picks the settings
document: `cluster` (default), `node_defaults`, `group` (with `group_id`),
`server` (with `node_id`), `transport` or `ops`. Every document keeps its
20 earlier versions (who wrote each and the note given):
`eridian_settings_history` lists them and `eridian_settings_rollback`
restores one (or the built-in state, revision 0) as a new revision,
preview → confirm → apply, conditional on the previewed revision. Node
documents and ops have their own routes: `GET .../history` and
`POST .../rollback` (If-Match, `eridian.version_rollback/v1`) under
`/api/v1/settings/node`, `/api/v1/{groups,nodes}/{id}/agent-settings` and
`/api/v1/ops/settings`. A version that no longer validates (a server left
the group it names) is refused. Keys that need re-authentication (trust
anchors, `*.ca_pem`, `smtp.password`, `remote.targets`, `mcp.*`) need an
API credential granted `credentials.secret_write` (it stands in for the
console's password confirmation); without it they are refused. Link
policies, certificates, remote enrollments and stored credentials have
their own tools (`eridian_link_policies`, `eridian_certificates`,
`eridian_remote_enrollments`, `eridian_credentials` and the matching
`*_change` tools).

**Secrets** are never stored in settings: secret keys hold a stored
credential ID (`scred_...`) of kinds `smtp.password`, `remote.ssh_key`,
`remote.ssh_password`, `remote.winrm_basic` or `origin.s3`.
`eridian_credential_change` creates, rotates and tests them with the
secret in `secret_data` (needs `credentials.secret_write`): pass only what
the user gave you, never invent or repeat it. Previews, results and errors
never contain it — previews list the field names only. It also imports
deprecated file credentials (`import_file`) and edge origin credential
files (`import_origin`).
