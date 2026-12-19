// Package ops runs operations, automation triggers, approvals, alerts and
// notifications on top of the store's durable jobs (card 37).
//
//   - Job history: every store job (any feature) is listed newest first
//     with counts, a redacted payload, the resource it works on and its
//     audit timeline. Jobs this package owns (ops.action, ops.email) can be
//     retried and canceled here; other features' jobs through their own
//     resources.
//   - Automation rules (resource automation_rule) watch node conditions
//     (control stream health) and directional link conditions (telemetry
//     link health) within a scope (fleet, sites, groups, nodes, links).
//     A condition must hold for `consecutive` samples to trigger and clear
//     for `recovery` samples to resolve; actions on one target respect a
//     cooldown and a budget, rules and the cluster an hourly rate limit.
//     Actions (maintenance, drain) run as retried ops.action jobs, or wait
//     for an operator when the rule requires approval. dry_run rules and
//     the dry-run endpoint report what would happen without acting.
//   - Alerts are deduplicated by key: one open alert per rule and target
//     (or per node for the built-in overdue-heartbeat alert) whose
//     occurrences grow while it persists; recovery resolves it. State
//     survives controller restarts (ops_* tables, migration 7).
//   - Notifications go to the shared in-app inbox (per-user read marks)
//     and, for email delivery, to users who opted in, as ops.email jobs
//     sent over SMTP (controller.smtp) with retries and an hourly limit.
package ops
