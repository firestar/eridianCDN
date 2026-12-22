---
id: troubleshoot-config
title: "Troubleshooting: configuration will not load"
category: troubleshooting
summary: Reading validation errors, exit code 3, unknown fields, listener conflicts, missing sections and path rules.
keywords: error, invalid, validate, exit code 3, unknown field, configuration problem, conflicts with, required, absolute path, duration, does not start, fails to start
related: config-file, config-precedence, ports, log.level
sources: internal/config/config.go, internal/cli/cli.go, docs/architecture.md
---
**You changed the file and nothing happened?** Most keys are imported once and
then managed as settings. `eridian_settings_get` shows the value in effect and
ignored file values; change it with `eridian_settings_set`. See
`config-precedence`.

**You cannot reach the console after an address change?** See `listen-recovery`.

**The file does not load.** `eridian_config_check` checks a document over MCP.
On the host:
Run `eridian config validate --config <file> [--role ...]` (add `--json` for
machine-readable output). Exit codes: 0 valid, 2 bad command line, 3 invalid
or unreadable configuration. Every problem is listed with its field path:

```
/etc/eridian/eridian.json: 2 configuration problem(s)
  edge.listen: required (host:port)
  agent.transfer.concurrency: must be between 1 and 64 (0 = default)
```

Common messages:

- `(file): json: unknown field "..."` — a typo or a key from another version;
  the decoder is strict. Check the spelling against the key catalog.
- `(file): syntax error at line L column C` — invalid JSON (trailing comma,
  missing quote).
- `schema: must be "eridian.config/v1"`.
- `<section>: section required when the <role> role is enabled` — add the
  role's section or remove the role (`--role` overrides roles).
- `... required (host:port)` / `invalid listen address` — listeners are
  `host:port`; an empty host binds every interface.
- `<key>: conflicts with <other> (<addr>)` — two listeners bind the same port
  on overlapping interfaces.
- `data_dir: must be an absolute path`; `agent.roots[i].path: must not
  overlap data_dir` or `overlaps agent.roots[j]`.
- `controller_url: required for agent, lookup and edge roles unless the
  controller runs in the same process`; `must use https`.
- `duration must be a string such as "30s"` — durations are strings.

After fixing, restart the service; the file is read only at start. For more
detail set `log.level` to `debug` for that server (`eridian_settings_set`,
`document: "server"`); it applies at once. Logs go to stderr / journald:
`journalctl -u eridian`.
