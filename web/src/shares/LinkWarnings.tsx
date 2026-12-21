// Card PD3: placement warns when a sending and a receiving member of the
// share cannot connect in either direction (private networks dial out
// only, so one side needs an address the other can reach).

import type { PlacementStatus } from "../api/shares";
import { linkHandler } from "../router";
import { nodePath } from "../servers/common";

export function LinkWarnings({ st, title = "Members that cannot connect" }: { st: Pick<PlacementStatus, "link_warnings" | "link_warnings_total">; title?: string }) {
  const ws = st.link_warnings ?? [];
  if (!ws.length) return null;
  const total = st.link_warnings_total ?? ws.length;
  return (
    <div className="notice notice-bad sh-link-warnings" role="alert" aria-label={title}>
      <p>
        <strong>{title}.</strong> {total} receiving member{total === 1 ? "" : "s"} cannot pull from a sending member: neither server can open a
        connection to the other. Give one of them an address the other can reach (Servers → Reachability), or put them on the same network.
      </p>
      <ul>
        {ws.map((w) => (
          <li key={`${w.from_node_id}>${w.to_node_id}`}>
            <a href={nodePath(w.from_node_id)} onClick={linkHandler(nodePath(w.from_node_id))}>
              {w.from_name || w.from_node_id}
            </a>{" "}
            →{" "}
            <a href={nodePath(w.to_node_id)} onClick={linkHandler(nodePath(w.to_node_id))}>
              {w.to_name || w.to_node_id}
            </a>
            <span className="muted small"> · {w.reason}</span>
          </li>
        ))}
      </ul>
      {total > ws.length ? <p className="muted small">And {total - ws.length} more.</p> : null}
    </div>
  );
}
