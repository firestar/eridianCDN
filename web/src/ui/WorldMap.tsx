// Site map: where the fleet is and how traffic or replication flows between sites.

import { useMemo, useState, type KeyboardEvent } from "react";
import type { Tone } from "./components";
import { arcPath, hasCoords, labelSides, MAP_W, project, rovingIndex, type LabelSide } from "./logic";
import { LAND_PATH } from "./worldLand";

export interface MapSite {
  id: string;
  label: string;
  /** Degrees. A site without both coordinates is left off the map and counted in the note. */
  lat?: number | null;
  lon?: number | null;
  tone?: Tone;
  /** Short formatted figure shown with the label ("1,204 req/s"). */
  value?: string | number;
}

export interface MapRoute {
  /** Site ids. Routes to a site that is not on the map are skipped. */
  from: string;
  to: string;
  tone?: Tone;
  /** 0–1: line thickness. */
  weight?: number;
  /** Moving dashes along the arc; still under prefers-reduced-motion. */
  animated?: boolean;
}

export interface WorldMapProps {
  sites: readonly MapSite[];
  routes?: readonly MapRoute[];
  /** id of the highlighted site. */
  selected?: string;
  /** Makes sites selectable by click, Enter or Space; arrow keys move between them. */
  onSelect?: (id: string) => void;
  /** Accessible name; defaults to "Site map". */
  label?: string;
}

// Crop: 84°N to 58°S. Nothing is deployed in Antarctica.
const TOP = project(84, 0).y;
const HEIGHT = project(-58, 0).y - TOP;
/** Labels are drawn for every site up to this many; beyond it only for the selected one. */
const LABEL_LIMIT = 14;
/** Width of one label character in map units (11px text), for collision estimates. */
const CHAR_W = 6.8;
/** Text position and anchor for each label side, relative to the dot. */
const LABEL_AT: Record<LabelSide, { x: number; y: number; anchor: "start" | "end" | "middle" }> = {
  right: { x: 10, y: 4, anchor: "start" },
  left: { x: -10, y: 4, anchor: "end" },
  above: { x: 0, y: -11, anchor: "middle" },
  below: { x: 0, y: 18, anchor: "middle" },
};

/** Equirectangular world map with site dots and route arcs. */
export function WorldMap({ sites, routes = [], selected, onSelect, label = "Site map" }: WorldMapProps) {
  const placed = useMemo(
    () =>
      sites.filter(hasCoords).map((s) => {
        const site = s as MapSite & { lat: number; lon: number };
        return { site, ...project(site.lat, site.lon) };
      }),
    [sites],
  );
  const missing = sites.length - placed.length;
  const byId = useMemo(() => new Map(placed.map((p) => [p.site.id, p])), [placed]);
  const [focusId, setFocusId] = useState<string | null>(null);
  // Labels sit right of the dot, or on another side when a neighbouring site or the map edge is in the way.
  const sides = useMemo(
    () =>
      labelSides(
        placed.map((p) => {
          const shown = p.site.id === selected || placed.length <= LABEL_LIMIT;
          const text = p.site.value !== undefined ? `${p.site.label} ${p.site.value}` : p.site.label;
          return { x: p.x, y: p.y, width: shown ? text.length * CHAR_W : 0 };
        }),
      ),
    [placed, selected],
  );
  // One tab stop: the last focused site, else the selected one, else the first.
  const stop = placed.find((p) => p.site.id === focusId) ?? placed.find((p) => p.site.id === selected) ?? placed[0];

  const onKeyDown = (e: KeyboardEvent<SVGGElement>, index: number) => {
    const site = placed[index]?.site;
    if (!site) return;
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      onSelect?.(site.id);
      return;
    }
    const next = rovingIndex(
      e.key,
      index,
      placed.map(() => false),
    );
    if (next === null) return;
    e.preventDefault();
    const group = e.currentTarget.parentElement;
    group?.querySelectorAll<SVGGElement>(".ui-map-site")[next]?.focus();
  };

  return (
    <figure className="ui-map">
      <div className="ui-map-scroll">
      <svg viewBox={`0 ${TOP} ${MAP_W} ${HEIGHT}`} role="group" aria-label={label} focusable="false">
        <path className="ui-map-land" d={LAND_PATH} aria-hidden="true" />
        <g aria-hidden="true">
          {routes.map((r, i) => {
            const a = byId.get(r.from);
            const b = byId.get(r.to);
            if (!a || !b || a === b) return null;
            const d = arcPath(a, b);
            const w = 1 + 2 * Math.max(0, Math.min(1, r.weight ?? 0.3));
            return (
              <g key={`${r.from}-${r.to}-${i}`} className={`ui-map-route ui-map-${r.tone ?? "accent"}`}>
                <path d={d} strokeWidth={w} />
                {r.animated ? <path className="ui-map-flow" d={d} strokeWidth={w + 1} /> : null}
              </g>
            );
          })}
        </g>
        <g>
          {placed.map((p, i) => {
            const s = p.site;
            const on = s.id === selected;
            const name = s.value !== undefined ? `${s.label}, ${s.value}` : s.label;
            const showLabel = on || placed.length <= LABEL_LIMIT;
            const at = LABEL_AT[sides[i] ?? "right"];
            return (
              <g
                key={s.id}
                className={`ui-map-site ui-map-${s.tone ?? "accent"}${on ? " selected" : ""}`}
                transform={`translate(${p.x} ${p.y})`}
                {...(onSelect
                  ? {
                      role: "button",
                      tabIndex: p === stop ? 0 : -1,
                      "aria-pressed": on,
                      "aria-label": name,
                      onClick: () => onSelect(s.id),
                      onFocus: () => setFocusId(s.id),
                      onKeyDown: (e: KeyboardEvent<SVGGElement>) => onKeyDown(e, i),
                    }
                  : { role: "img", "aria-label": name })}
              >
                <title>{name}</title>
                <circle className="ui-map-hit" r="13" />
                {on ? <circle className="ui-map-ring" r="9" /> : null}
                <circle className="ui-map-dot" r={on ? 5.5 : 4.5} />
                {showLabel ? (
                  <text x={at.x} y={at.y} textAnchor={at.anchor} aria-hidden="true">
                    {s.label}
                    {s.value !== undefined ? <tspan className="ui-map-value"> {s.value}</tspan> : null}
                  </text>
                ) : null}
              </g>
            );
          })}
        </g>
      </svg>
      </div>
      {missing > 0 ? (
        <figcaption className="ui-map-note">
          {missing === 1 ? "1 site has no coordinates and is not shown." : `${missing.toLocaleString()} sites have no coordinates and are not shown.`}
        </figcaption>
      ) : null}
    </figure>
  );
}
