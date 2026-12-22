---
id: listen-recovery
title: Change listen addresses and recover from a mistake
category: workflow
summary: Change controller and server listen addresses as a trial that undoes itself, and get back in with listen_override or eridian settings reset.
keywords: listen address, port change, locked out, cannot reach console, listen_override, settings reset, trial, revert, confirm, public_url, node_listen, break glass, recovery
related: controller.listen, controller.node_listen, controller.public_url, ports, runtime-settings, config-precedence
sources: internal/listenctl/service.go, internal/listenctl/http.go, internal/nodesettings/listen.go, internal/cli/settings.go, internal/mcpfleet/listen.go, api/v1/listen.go
---
The configuration file's addresses are used once, on the first start. After
that, change them in **Settings › Listen addresses** or over MCP. Editing the
file later does nothing.

## Controller addresses

1. `eridian_listen`: current values and any trial that is running.
2. `eridian_listen_change` with `action: "apply"` and the **complete** `values`
   (`listen`, `node_listen`, `public_url`, `node_url`): preview, ask the user,
   apply. This starts a trial: the new address opens and the old one stays.
3. Keep the change before the time runs out (`timeout_seconds`, 15 to 900,
   default 120):
   - Only `node_listen` or `node_url` changed: wait until `eridian_listen` says
     the trial is ready, then `action: "confirm"` with the `trial_id`.
   - `listen` or `public_url` changed: **the user must confirm in the console,
     opened at the new address.** MCP cannot do it. Tell them before you start,
     and use a longer time.
4. If nobody confirms, the old values come back. `action: "revert"` does it now.

After a `node_listen` change the old listener stays open until every server has
moved. `action: "close_previous"` closes it early; servers that have not moved
then lose the controller.

## Server addresses

`listen.agent`, `listen.lookup`, `listen.lookup_tls`, `listen.edge`,
`listen.edge_tls` and `listen.edge_quic` are server settings: use
`eridian_settings_set` with `document: "server"` and the `node_id`. Each change
is also a trial (`listen.trial_seconds`, default 120): the server goes back to
the old address if nothing connects to the new one. `eridian_listen` shows
these trials.

## Locked out of the controller

These steps run on the controller host. An agent cannot do them over MCP; give
them to the user.

**Return to the configuration file's addresses:**

```sh
sudo systemctl stop eridian
sudo -u eridian eridian settings reset    # --json for machine-readable output
sudo systemctl start eridian
```

It resets only the four listen values, not other settings. It refuses to run
while the controller is running.

**Or force an address** without touching the stored values: write
`<data_dir>/controller/listen_override` and restart.

```json
{"listen": "127.0.0.1:7400"}
```

It may hold `listen`, `node_listen`, `public_url` and `node_url`, and always
wins. Delete it when the stored values are correct again; while it exists,
the values it sets cannot be changed elsewhere.

**A server** has the same file at `<data_dir>/node/listen_override`, for
example `{"listen.agent": ":7401"}`. Restart the server after writing it.
