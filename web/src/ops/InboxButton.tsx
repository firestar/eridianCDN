// Topbar link to the notification inbox with the caller's unread count.
// Polls once a minute while visible and refreshes after read marks.

import { useCallback, useEffect, useState } from "react";
import { Icon } from "../components/States";
import { linkHandler, useLocation } from "../router";
import { usePoll } from "../servers/common";
import { INBOX_CHANGED } from "./AlertsPage";
import { ops } from "./api";
import { ALERTS } from "./model";

const HREF = `${ALERTS}#inbox`;

export function InboxButton() {
  const [unread, setUnread] = useState<number | null>(null);
  const loc = useLocation();
  const refresh = useCallback(() => {
    ops.inbox(true, undefined, undefined, 1).then(
      (p) => setUnread(p.unread),
      () => setUnread(null),
    );
  }, []);
  useEffect(() => {
    refresh();
    window.addEventListener(INBOX_CHANGED, refresh);
    return () => window.removeEventListener(INBOX_CHANGED, refresh);
  }, [refresh]);
  // Navigating to the inbox (or anywhere) is a good moment to recount.
  useEffect(() => {
    if (loc.path === ALERTS) refresh();
  }, [loc.path, loc.hash, refresh]);
  usePoll(refresh, 60_000);
  const n = unread ?? 0;
  const label = n ? `Notifications, ${n} unread` : "Notifications";
  return (
    <a className="ghost icon-button inbox-button" href={HREF} onClick={linkHandler(HREF)} aria-label={label} title={label}>
      <Icon d="M6 17H3l2-3V9a7 7 0 0114 0v5l2 3H6M10 20a2 2 0 004 0" />
      {n ? (
        <span className="inbox-count" aria-hidden="true">
          {n > 99 ? "99+" : n}
        </span>
      ) : null}
    </a>
  );
}
