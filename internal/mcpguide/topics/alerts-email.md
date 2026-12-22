---
id: alerts-email
title: Alerts, automation and email notifications
category: feature
summary: Heartbeat and rule-based alerts, automation actions with budgets and approvals, the notification inbox and SMTP email delivery.
keywords: alert, notification, email, smtp, automation, rule, heartbeat, overdue, drain, maintenance, approval, dry run, inbox, job
related: controller.smtp, controller.smtp.security, controller.smtp.password_file, controller.smtp.port
sources: docs/architecture.md, internal/config/smtp.go
---
## What is wrong now?

1. `eridian_alert_list` with `state: "open"`, then `eridian_alert_get` for one
   alert. `eridian_alert_acknowledge` records that somebody saw it.
2. `eridian_fleet_health` for servers that are offline or failing checks;
   `eridian_node_actions` for what Eridian did on one server.
3. `eridian_job_list` with `state: "failed"` for failed background work,
   `eridian_job_get` for the reason, `eridian_job_control` to retry or cancel.
4. `eridian_notifications` is the user's inbox;
   `eridian_notifications_mark_read` clears it.
5. `eridian_events` is the audit log: who changed what, and when (needs
   `audit.read`).

Servers that have not applied their configuration:
`eridian_config_retry_reachable`. Give `node_ids`; without them it covers every
server that is not decommissioned.

## How alerts work

The controller evaluates alerts every 30 s.

- **Heartbeat alerts** (on by default): an approved node silent for the
  overdue threshold opens an alert (critical when offline); it resolves when
  heartbeats resume.
- **Automation rules** (up to 200): conditions on link health
  (`link_failing`, `link_degraded`, `link_high_latency`, `link_unknown`) or
  node health (`node_heartbeat_overdue`, `node_failing`) over a scope of
  sites, groups, nodes or links, held for `consecutive` samples and cleared
  after `recovery` samples. Actions include `alert`, `maintenance`, `drain`,
  `redial`, `alternate_path`, `throttle` and `rescan`, with
  per-target cooldown and budget, per-rule and cluster hourly limits,
  optional `require_approval`, and dry runs that write nothing.
- **Notifications** go to a shared inbox; per rule or heartbeat setting they
  are in-app, email (inbox + email) or disabled.

## Automation over MCP

Use `eridian_automation_rules` to list or get rules, simulate a stored
rule with `dry_run`, or try an unsaved `rule` with `dry_run_draft`.
Preview creation, replacement or deletion with `eridian_automation_rule_change`.
An empty scope watches the whole fleet.

List pending requests with `eridian_automation_approvals`. Before applying
`eridian_automation_approval_change`, review the target, peer and any rate
or duration. Approval queues a real job. Rejection closes the request.
Review decisions with `eridian_events` and type prefix `automation.`.
Cluster-wide limits and the heartbeat threshold are the `ops` settings document
(`eridian_settings_set`).

## Email

Set it up in **Settings › Email (SMTP)** or over MCP. Changes apply at once.

1. If the server needs a login, store the password: `eridian_credential_change`
   (`action: "create"`, `kind: "smtp.password"`,
   `secret_data: {password}`). It returns a `scred_…` ID.
2. `eridian_settings_set` with `smtp.host`, `smtp.from` and, for a login,
   `smtp.username` and `smtp.password` (the `scred_…` ID). `smtp.password` and
   `smtp.ca_pem` need the permission `credentials.secret_write`.
3. `eridian_ops_test_email` sends a test to the user; follow the job with
   `eridian_job_get`.

Other keys: `smtp.port` (0 = by security: 587 starttls, 465 tls, 25 none),
`smtp.security` (default `starttls`), `smtp.hello_name` (default localhost) and
`smtp.timeout` (default 30s, 1s to 5m). `none` with a username is refused unless
the host is a loopback address. `controller.smtp` in the configuration file is
only imported once; see `config-precedence`.

Email goes to active infrastructure users with cluster read access who opted in.
