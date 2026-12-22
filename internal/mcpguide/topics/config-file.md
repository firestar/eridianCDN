---
id: config-file
title: The configuration file
category: configuration
summary: Format, location, strict validation, role sections, starter files and when changes take effect.
keywords: eridian.json, config, configuration, json, schema, validate, example, configure, restart, reload, strict, unknown field
related: config-precedence, schema, roles, flag.--config, env.ERIDIAN_CONFIG, troubleshoot-config
sources: internal/config/config.go, internal/config/example.go, internal/cli/cli.go, docs/architecture.md, docs/operator-guide.md
---
## Format

One JSON document, schema `eridian.config/v1`. Decoding is strict: unknown
fields are rejected so typos fail at startup instead of silently using
defaults, and every problem is reported together with its field path.
Durations are Go duration strings (`"30s"`, `"10m"`, `"24h"`).

Role sections (`controller`, `agent`, `lookup`, `edge`) may be present for
roles that are not enabled, so a package can ship one file and `--role` picks
roles; a section is required for each enabled role.

## Location

`--config PATH`, else `$ERIDIAN_CONFIG`, else `/etc/eridian/eridian.json`
(Linux) or `C:\ProgramData\Eridian\eridian.json` (Windows).

## Commands

```sh
eridian config example --role controller > eridian.json   # starter file
eridian config example --role agent,edge --controller-url https://ctl.example.net:7404
eridian config validate --config eridian.json [--role ...] [--json]
eridian configure --roles agent,edge --controller-url URL   # installers write node configs
```

`config validate` exits 0 when valid and 3 when the file is invalid or
unreadable (`--json` prints the problem list).

## When changes take effect

**Most keys are read from the file only once.** Eridian imports them into the
stored settings; from then on use the console, API or `eridian_settings_set`,
which apply without a restart. `eridian_help` with a `key` names the setting
that replaces a file key. See `config-precedence`.

The file stays in charge of a few keys: `roles`, `data_dir`, `controller_url`,
`control_listener`, `accept_enrollment`, `agent.roots` and local certificate
files. After changing one, run `eridian config validate`, then restart the
service (`sudo systemctl restart eridian`, or restart `EridianNode` on Windows).
There is no reload signal. The content of certificate and credential files is
read again without a restart.

`eridian_config_check` explains a file's values over MCP.

## Secrets

The file never holds secret values, only absolute paths to files readable by the
service user alone. Eridian never returns their content. New secrets belong in
stored credentials (`eridian_credential_change`), not in files.
