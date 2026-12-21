---
id: alerts-email
title: Alerts, automation and email notifications
category: feature
summary: Heartbeat and rule-based alerts, automation actions with budgets and approvals, the notification inbox and SMTP email delivery.
keywords: alert, notification, email, smtp, automation, rule, heartbeat, overdue, drain, maintenance, approval, dry run, inbox, job
related: controller.smtp, controller.smtp.security, controller.smtp.password_file, controller.smtp.port
sources: docs/architecture.md, internal/config/smtp.go
---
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

Use `eridian_fleet_health` to check connectivity and `eridian_node_actions`
to inspect agent outcomes. For pending configuration, preview
`eridian_config_retry_reachable` with explicit `node_ids`. Omitting the
list selects every non-decommissioned node.

Use `eridian_automation_rules` to list or get rules, simulate a stored
rule with `dry_run`, or try an unsaved `rule` with `dry_run_draft`.
Preview creation, replacement or deletion with `eridian_automation_rule_change`.
An empty scope watches the whole fleet.

List pending requests with `eridian_automation_approvals`. Before applying
`eridian_automation_approval_change`, review the target, peer and any rate
or duration. Approval queues a real job. Rejection closes the request.
Use `eridian_events` with `audit.read` and type prefix `automation.`
to review decisions.

**Email** needs `controller.smtp` (restart the controller after setting it):
`host`, `from`, optional `port` (default by `security`: 587 starttls, 465
tls, 25 none), `security` (default `starttls`), `username` with
`password_file` (read when a message is sent, never stored), `hello_name`
(default localhost), `ca_file` and `timeout` (default 30s, 1s–5m).
`security: none` with a username is refused unless the host is a loopback
relay. Email goes to active infrastructure users with cluster read access who
opted in.
