// Console search. Pure and synchronous so it stays fast at 500+ entries; the
// shell feeds it navigation entries and feature views add resource entries.

import { sections, type Section } from "./nav";

export interface SearchEntry {
  id: string;
  title: string;
  /** Context shown under the title, e.g. the owning section. */
  context: string;
  path: string;
  keywords?: string[];
}

export interface SearchHit {
  entry: SearchEntry;
  score: number;
}

/** Navigation entries; allowed (default: all) drops sections the session cannot open. */
export function navEntries(allowed: (s: Section) => boolean = () => true): SearchEntry[] {
  const out: SearchEntry[] = [];
  for (const s of sections.filter(allowed)) {
    out.push({ id: s.id, title: s.title, context: s.summary, path: s.path, keywords: s.keywords ?? [] });
    for (const a of s.areas) {
      out.push({
        id: `${s.id}.${a.id}`,
        title: a.title,
        context: s.title,
        path: `${s.path}#${a.id}`,
        keywords: [...(a.keywords ?? []), s.title],
      });
    }
  }
  return out;
}

function norm(s: string): string {
  return s.toLowerCase().normalize("NFKD").replace(/[̀-ͯ]/g, "");
}

/** Score one term against a text: exact 100, prefix 60, word start 40, substring 15. */
function termScore(term: string, text: string): number {
  if (text === term) return 100;
  if (text.startsWith(term)) return 60;
  if (new RegExp(`(^|[\\s/._-])${term.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}`).test(text)) return 40;
  if (text.includes(term)) return 15;
  return 0;
}

/**
 * Every whitespace-separated term must match the title or a keyword. Title
 * matches outrank keyword matches; titles the query covers more fully rank
 * higher ("ser" → Servers before Services); remaining ties keep input order.
 */
export function search(query: string, entries: readonly SearchEntry[], limit = 20): SearchHit[] {
  const terms = norm(query).split(/\s+/).filter(Boolean);
  if (terms.length === 0) return [];
  const hits: SearchHit[] = [];
  entries.forEach((entry, i) => {
    const title = norm(entry.title);
    const kws = (entry.keywords ?? []).map(norm);
    let total = 0;
    for (const t of terms) {
      const best = Math.max(termScore(t, title) * 2, ...kws.map((k) => termScore(t, k)), 0);
      if (best === 0) return;
      total += best;
    }
    const coverage = (terms.join("").length / Math.max(title.length, 1)) * 10;
    hits.push({ entry, score: total + coverage - i / 1e6 });
  });
  hits.sort((a, b) => b.score - a.score);
  return hits.slice(0, limit);
}
