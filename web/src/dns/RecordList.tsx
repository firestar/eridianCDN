// Middle pane: the domain's record sets grouped by name, virtualized so
// thousands stay fast. Search covers names, values and other domains;
// arrow keys move the selection.

import { useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { navigate } from "../router";
import { moveActive, scrollToShow, windowRange, type NavKey } from "../components/virtual";
import { StatusBadge } from "../ui";
import { domainPath, type DnsContext } from "./DnsPage";
import { dnsApi } from "./api";
import { fmtTTL, fullName, isEditable, listRows, matchesDomain, matchesRecord, stagedState } from "./model";
import { OwnerBadge, ProxyBadge } from "./parts";
import { useWorkspace } from "./state";
import type { DnsDomain, DnsRecordSet } from "./types";

const ROW = 50;

export function RecordList({
  ctx,
  domain,
  sets,
  selectedKey,
  select,
  onImport,
}: {
  ctx: DnsContext;
  domain: DnsDomain;
  sets: DnsRecordSet[];
  selectedKey: string;
  select: (key: string) => void;
  onImport: () => void;
}) {
  const [ws, setWs] = useWorkspace(domain.id);
  const hosted = domain.backend === "eridian";
  const types = useMemo(() => [...new Set(sets.map((s) => String(s.type)))].sort(), [sets]);
  const q = ws.q;
  const type = ws.type;
  const rows = useMemo(() => listRows(sets.filter((s) => matchesRecord(s, q.trim().toLowerCase(), domain.name, type))), [sets, q, type, domain.name]);
  const otherDomains = useMemo(
    () => (q.trim().length >= 2 ? ctx.domains.filter((d) => d.id !== domain.id && matchesDomain(d, q)).slice(0, 6) : []),
    [q, ctx.domains, domain.id],
  );
  const box = useRef<HTMLDivElement>(null);
  const [scroll, setScroll] = useState(ws.scroll);
  const [height, setHeight] = useState(480);

  // Restore the scroll position kept for this domain.
  useLayoutEffect(() => {
    if (box.current) box.current.scrollTop = ws.scroll;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [domain.id]);
  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setHeight(el.clientHeight));
    ro.observe(el);
    setHeight(el.clientHeight);
    return () => ro.disconnect();
  }, []);
  useEffect(() => {
    const t = setTimeout(() => setWs((w) => (w.scroll === scroll ? w : { ...w, scroll })), 200);
    return () => clearTimeout(t);
  }, [scroll, setWs]);

  const win = windowRange(scroll, height, ROW, rows.length);
  // Phone: arrows move a highlight and Enter opens; desktop: arrows select.
  const [active, setActive] = useState(selectedKey);
  useEffect(() => setActive(selectedKey), [selectedKey]);
  const activeRow = rows.findIndex((r) => r.key === (ctx.phone ? active : selectedKey));

  const onKey = (e: KeyboardEvent<HTMLDivElement>) => {
    const keys: NavKey[] = ["ArrowDown", "ArrowUp", "Home", "End", "PageDown", "PageUp"];
    if (e.key === "Enter" && activeRow >= 0) {
      e.preventDefault();
      if (ctx.phone) select(rows[activeRow]!.key);
      else document.getElementById("dns-panel")?.querySelector<HTMLElement>("input,select,textarea,button")?.focus();
      return;
    }
    if (!keys.includes(e.key as NavKey) || rows.length === 0) return;
    e.preventDefault();
    const next = moveActive(activeRow, e.key as NavKey, rows.length, Math.floor(height / ROW));
    const r = rows[next];
    if (r) {
      if (box.current) box.current.scrollTop = scrollToShow(next, box.current.scrollTop, height, ROW);
      if (ctx.phone) setActive(r.key);
      else select(r.key);
    }
  };

  return (
    <section className="dns-list ui-card" aria-label="Records">
      <div className="dns-list-tools">
        <input
          type="search"
          value={q}
          onChange={(e) => setWs((w) => ({ ...w, q: e.target.value, scroll: 0 }))}
          placeholder="Search names, values, domains"
          aria-label="Search records and domains"
        />
        <select value={type} onChange={(e) => setWs((w) => ({ ...w, type: e.target.value }))} aria-label="Record type">
          <option value="">All types</option>
          {types.map((t) => (
            <option key={t}>{t}</option>
          ))}
        </select>
        {ctx.canEdit ? (
          <button type="button" className="primary" onClick={() => select("+new")}>
            Add record
          </button>
        ) : null}
        <details className="dns-more">
          <summary>More</summary>
          <div className="dns-more-menu">
            {ctx.canEdit ? (
              <button type="button" onClick={onImport}>
                Import zone file…
              </button>
            ) : null}
            <a className="button" href={dnsApi.zoneFileUrl(domain.id)} download={`${domain.name}.zone`}>
              Export zone file
            </a>
          </div>
        </details>
      </div>
      {otherDomains.length ? (
        <p className="dns-other-domains">
          <span className="muted">Domains matching “{q.trim()}”: </span>
          {otherDomains.map((d) => (
            <button key={d.id} type="button" className="link" onClick={() => navigate(domainPath(d.id))}>
              {d.display_name || d.name}
            </button>
          ))}
        </p>
      ) : null}
      <p className="dns-count muted" aria-live="polite">
        {rows.length === sets.length ? `${sets.length} record sets` : `${rows.length} of ${sets.length} record sets`}
      </p>
      <div
        ref={box}
        className="dns-scroll"
        role="listbox"
        aria-label={`Records of ${domain.name}`}
        tabIndex={0}
        aria-activedescendant={activeRow >= 0 ? `dns-rec-${activeRow}` : undefined}
        onKeyDown={onKey}
        onScroll={(e) => setScroll(e.currentTarget.scrollTop)}
      >
        <div style={{ height: win.top }} aria-hidden="true" />
        {rows.slice(win.start, win.end).map((r, j) => {
          const i = win.start + j;
          const s = r.set;
          const state = stagedState(ws.staged[r.key]);
          const typed = !!ws.forms[r.key];
          return (
            <div
              key={r.key}
              id={`dns-rec-${i}`}
              role="option"
              aria-selected={r.key === selectedKey}
              className={`dns-row${state ? ` dns-row-${state}` : ""}${r.first ? " dns-row-first" : " dns-row-more"}${i === activeRow ? " dns-row-active" : ""}`}
              onClick={() => select(r.key)}
            >
              <span className="dns-type">{s.type}</span>
              <span className="dns-row-main">
                <span className="dns-row-line">
                  <span className="dns-row-label">{s.name === "@" ? domain.name : fullName(s.name, domain.name)}</span>
                  {state === "new" ? <StatusBadge tone="accent">New</StatusBadge> : null}
                  {state === "changed" ? <StatusBadge tone="accent">Changed</StatusBadge> : null}
                  {state === "deleted" ? <StatusBadge tone="bad">Will be deleted</StatusBadge> : null}
                  {typed ? <StatusBadge tone="warn">Text not added</StatusBadge> : null}
                  <ProxyBadge set={s} />
                  {!isEditable(s) ? <OwnerBadge set={s} /> : null}
                </span>
                <span className="dns-row-values mono">{s.values.join(", ")}</span>
              </span>
              <span className="dns-row-ttl muted">{fmtTTL(s.ttl, hosted, domain.default_ttl || 3600)}</span>
            </div>
          );
        })}
        <div style={{ height: win.bottom }} aria-hidden="true" />
        {rows.length === 0 ? <p className="muted dns-pad">No records match. Clear the search or choose all types.</p> : null}
      </div>
      {ws.forms["+new"] && selectedKey !== "+new" ? (
        <button type="button" className="link dns-pad" onClick={() => select("+new")}>
          Continue the record you started adding
        </button>
      ) : null}
    </section>
  );
}
