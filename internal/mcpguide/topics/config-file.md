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

The file is read once at start; there is no reload signal. After editing,
run `eridian config validate`, then restart the service
(`sudo systemctl restart eridian`, or restart `EridianNode` on Windows).
Exceptions: certificate files listed in `edge.certificates` /
`lookup.certificates` are re-read when they change (about every 10 s), and
credential files (SMTP, cloud, remote enrollment, edge origin keys) are read
when used, so rotating their content needs no restart.

Settings changed in the console (transport settings, agent settings,
services, zones) are stored by the controller and reach nodes live; they are
not in this file. See `config-precedence`.

## Secrets

The file never holds secret values: keys, passwords and provider credentials
are referenced by absolute path to files readable only by the service user.
Eridian reads them when needed and never stores or returns their content.
