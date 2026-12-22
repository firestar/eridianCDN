---
id: share-files
title: Upload, delete and restore files in a share
category: feature
summary: Write or delete one file in a share through the controller, follow its replication, and restore versions or resolve conflicts.
keywords: upload, file, delete file, content_base64, put file, share upload, restore, version, conflict, resolve, retained, upload_max_bytes
related: shares-replication, settings.shares.upload_max_bytes, troubleshoot-replication, workflow-mcp-publish
sources: api/v1/sharefile.go, internal/shares/files.go, internal/shares/actions.go, internal/mcpfleet/sharefiles.go, internal/mcpfleet/share_change.go, docs/operator-guide.md
---
## Upload one file over MCP

1. `eridian_share_get`: the share needs a member that may write (`read_write`
   or `send_only`), is online and is not paused.
2. `eridian_share_file_upload` with `share_id`, `path` and `content_base64`.
   The default mode is a preview that says whether the path already exists.
   Replacing a file changes every member's copy, so ask the user first.
3. Call again with `mode: "apply"` and the `confirmation`.
4. `eridian_share_files` with the same `path`: `in_sync` means every member has
   this version.

Options: `member` picks the writing server, `no_replace` refuses to overwrite,
`mtime` sets the modification time.

**Size.** At most 8 MiB through MCP. Larger files: `PUT
/api/v1/shares/{id}/files/{path}` with an API credential that has
`cluster.edit`, or the console's Shares page. The limit there is the setting
`shares.upload_max_bytes` (default 512 MiB, at most 4 GiB). For more than that,
copy the files into a writing member's folder; the agent picks them up.

**Path rules.** Relative, with `/` between folders. No part may start with
`.eridian`.

The controller passes the bytes to the member and keeps no copy. The member
checks the SHA-256 and writes the file in one step, so nobody sees half a file.

## Delete one file

`eridian_share_file_delete` with `share_id` and `path`: preview, ask the user,
apply. The deletion replicates to every member. Old versions stay for the
share's retention time.

## Restore a version or resolve a conflict

1. `eridian_share_conflicts` (with `include_versions` for retained versions)
   gives the `conflict_id` or `version_id` and the server that holds it.
2. `eridian_share_action` with `kind: "restore"` or `kind: "resolve"`
   (`resolution`: `keep_both`, `keep_current` or `keep_copy`). It always needs
   a confirmation, because the result replaces every member's copy.
3. `eridian_share_actions` shows whether the request is pending, done or failed.
