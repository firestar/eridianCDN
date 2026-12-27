// Inbound firewall list (card CS7): the rules provisioning creates or
// reuses, their ports and sources. Rules open to the whole internet say so
// in words ("open to the internet"), never by color alone.
import type { CloudFirewallPlan } from "./api";
import { firewallRows, firewallSummary, lifetimeText } from "./firewall";
import { StatusBadge } from "../ui";

/** The full list: one item per rule, the plan's note and lifetime. */
export function FirewallList({ plan, label }: { plan: CloudFirewallPlan | undefined; label: string }) {
  if (!plan) return <span className="muted">Not reported for this provider.</span>;
  const rows = firewallRows(plan);
  return (
    <div className="fw-plan">
      {plan.host_only ? (
        <div className="fw-host-warning" role="alert">
          <StatusBadge tone="warn">Weaker firewall</StatusBadge>{" "}
          <strong>The provider filters nothing for these servers; the rules below are in each server's own firewall.</strong>
          {plan.warning ? <p className="small">{plan.warning}</p> : null}
        </div>
      ) : null}
      {rows.length ? (
        <ul className="fw-rules" aria-label={label}>
          {rows.map((r) => (
            <li key={r.key} className="fw-rule">
              <span className="fw-rule-head">
                <StatusBadge tone={r.unknown ? "warn" : r.action === "Reuse" ? "muted" : "accent"}>{r.action}</StatusBadge>{" "}
                <span className="fw-object">{r.object}</span>
              </span>
              <span className="fw-rule-body">
                <strong>{r.ports}</strong> from {r.sources}
                {r.public ? (
                  <>
                    {" "}
                    <span className="warn-text fw-open">· open to the internet</span>
                  </>
                ) : null}
                {r.scope ? <span className="muted"> · {r.scope}</span> : null}
              </span>
              {r.note ? <span className="muted small fw-note">{r.note}</span> : null}
            </li>
          ))}
        </ul>
      ) : (
        <span className="muted">No inbound rules are created.</span>
      )}
      {plan.note ? (
        <p className="warn-text small fw-plan-note" role="note">
          {plan.note}
        </p>
      ) : null}
      {rows.length && lifetimeText(plan) ? <p className="muted small fw-lifetime">{lifetimeText(plan)}</p> : null}
    </div>
  );
}

/** Job detail: a one-line summary that expands to the full list. */
export function FirewallDetails({ plan }: { plan: CloudFirewallPlan | undefined }) {
  if (!plan) return null;
  return (
    <details className="fw-details small">
      <summary>Inbound firewall: {firewallSummary(plan)}</summary>
      <FirewallList plan={plan} label="Inbound firewall rules of this provision" />
    </details>
  );
}
