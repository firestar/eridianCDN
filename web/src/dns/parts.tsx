// Small shared pieces of the DNS screens.

import { useEffect, useState, type ReactNode } from "react";
import { delivery } from "../delivery/api";
import { linkHandler } from "../router";
import { StatusBadge, type Tone } from "../ui";
import { ownerHref, ownerText, type AnswerView } from "./model";
import type { DnsRecordSet } from "./types";

/** Names of zones and certificates that own records, loaded once per page. */
let ownerNames: Promise<Record<string, string>> | null = null;
function loadOwnerNames(): Promise<Record<string, string>> {
  ownerNames ??= Promise.all([delivery.zones().catch(() => []), delivery.certificates().catch(() => [])]).then(([zs, cs]) => {
    const out: Record<string, string> = {};
    for (const z of zs) out[z.id] = z.hostname;
    for (const c of cs) out[c.id] = c.name;
    return out;
  });
  return ownerNames;
}

function useOwnerName(ref: string | undefined): string {
  const [name, setName] = useState("");
  useEffect(() => {
    if (!ref) return;
    let live = true;
    loadOwnerNames().then((m) => live && setName(m[ref] ?? ""));
    return () => {
      live = false;
    };
  }, [ref]);
  return name;
}

export const toTone = (t: AnswerView["tone"]): Tone => (t === "info" ? "accent" : t);

/** Copies text; says "Copied" for a moment (screen readers hear it). */
export function CopyButton({ text, label }: { text: string; label: string }) {
  const [done, setDone] = useState<"" | "ok" | "fail">("");
  return (
    <button
      type="button"
      className="dns-copy"
      aria-label={`Copy ${label}`}
      onClick={async () => {
        try {
          await navigator.clipboard.writeText(text);
          setDone("ok");
        } catch {
          setDone("fail");
        }
        setTimeout(() => setDone(""), 1800);
      }}
    >
      {done === "ok" ? "Copied" : done === "fail" ? "Select and copy" : "Copy"}
      <span className="visually-hidden" aria-live="polite">
        {done === "ok" ? `${label} copied` : ""}
      </span>
    </button>
  );
}

/** Who keeps a locked set, with a link to it. */
export function OwnerBadge({ set, link = false }: { set: DnsRecordSet; link?: boolean }) {
  const name = useOwnerName(set.owner === "zone" || set.owner === "acme" ? set.owner_ref : undefined);
  if (!set.owner || set.owner === "user") {
    return set.read_only ? <StatusBadge tone="muted">Read only</StatusBadge> : null;
  }
  // A zone or certificate is named; a server ID says nothing to a person.
  const label = `${ownerText[set.owner] ?? set.owner}${set.owner_ref && (set.owner === "zone" || set.owner === "acme") ? ` ${name || shortRef(set.owner_ref)}` : ""}`;
  const href = ownerHref(set);
  if (link && href) {
    return (
      <a className="dns-owner" href={href} onClick={linkHandler(href)} title="Kept up to date by Eridian">
        {label}
      </a>
    );
  }
  return (
    <span className="dns-owner" title="Kept up to date by Eridian">
      {label}
    </span>
  );
}

function shortRef(ref: string): string {
  return ref.length > 14 ? `${ref.slice(0, 9)}…${ref.slice(-4)}` : ref;
}

/** Cloudflare proxying of a set (nothing when it does not apply). */
export function ProxyBadge({ set }: { set: DnsRecordSet }) {
  if (set.proxied === undefined) return null;
  return set.proxied ? <StatusBadge tone="warn">Proxied</StatusBadge> : <StatusBadge tone="muted">DNS only</StatusBadge>;
}

export function Note({ tone = "muted", children }: { tone?: "muted" | "warn" | "bad" | "good"; children: ReactNode }) {
  return <div className={`dns-note dns-note-${tone}`}>{children}</div>;
}

/** Values of a set on one line each. */
export function Values({ values, className = "" }: { values: readonly string[]; className?: string }) {
  return (
    <span className={`dns-values mono ${className}`}>
      {values.map((v, i) => (
        <span key={i}>{v}</span>
      ))}
    </span>
  );
}
