// Catalog v2 pickers (card CS6): lazy, server-filtered, paged and
// virtualized size and image comboboxes with filter chips, for one
// account and region. The controller sorts sizes by price and pages with
// a cursor; nothing here holds the whole catalog.

import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { VirtualCombobox, type VirtualOption } from "../components/VirtualCombobox";
import { toApiError } from "../setup";
import { cloud, type CatalogFacets, type CatalogQuery, type CloudOption, type CloudSize } from "./api";
import {
  activeFilters,
  defaultSize,
  fits,
  imageOption,
  imageQuery,
  MEMORY_PRESETS,
  NO_IMAGE_FILTERS,
  NO_SIZE_FILTERS,
  PRICE_PRESETS,
  queryKey,
  sizeOption,
  sizeQuery,
  sourceText,
  VCPU_PRESETS,
  type ImageFilters,
  type SizeFilters,
} from "./catalogModel";

const PAGE = 100;

export interface CatalogListState<T> {
  items: T[];
  total: number;
  hasMore: boolean;
  loading: boolean;
  error: ApiError | null;
  /** The items were loaded for the current query (not left over from a previous one). */
  ready: boolean;
  loadMore: () => void;
}

/**
 * Pages one list of a region catalog. A new query (or refresh) starts
 * again from the first page; loadMore follows next_cursor. enabled false
 * keeps it idle (lazy: nothing loads until the picker opens).
 */
export function useCatalogList<T extends CloudSize | CloudOption>(
  accountId: string,
  region: string,
  query: CatalogQuery,
  enabled: boolean,
  refresh = 0,
): CatalogListState<T> {
  const key = queryKey(query);
  const [items, setItems] = useState<T[]>([]);
  const [total, setTotal] = useState(0);
  const [next, setNext] = useState<string | undefined>(undefined);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [loadedKey, setLoadedKey] = useState("");
  const ctl = useRef<AbortController | null>(null);
  const gen = useRef(0);

  const fetchPage = useCallback(
    (cursor: string | undefined, replace: boolean) => {
      if (!accountId || !region) return;
      ctl.current?.abort();
      const c = new AbortController();
      ctl.current = c;
      const g = ++gen.current;
      setLoading(true);
      cloud.regionCatalog(accountId, region, { ...query, limit: PAGE, ...(cursor ? { cursor } : {}) }, c.signal).then(
        (rc) => {
          if (g !== gen.current) return;
          const page = (query.list === "sizes" ? rc.sizes : query.list === "images" ? rc.images : rc.networks) ?? { items: [], total: 0 };
          setItems((cur) => (replace ? (page.items as T[]) : [...cur, ...(page.items as T[])]));
          setTotal(page.total);
          setNext(page.next_cursor || undefined);
          setError(null);
          setLoading(false);
          setLoadedKey(key);
        },
        (e: unknown) => {
          if (g !== gen.current || c.signal.aborted) return;
          setError(toApiError(e));
          setLoading(false);
        },
      );
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [accountId, region, key],
  );

  useEffect(() => {
    setItems([]);
    setLoadedKey("");
    setTotal(0);
    setNext(undefined);
    setError(null);
    if (enabled) fetchPage(undefined, true);
    return () => ctl.current?.abort();
  }, [fetchPage, enabled, refresh]);

  const loadMore = useCallback(() => {
    if (next && !loading) fetchPage(next, false);
  }, [next, loading, fetchPage]);

  return { items, total, hasMore: !!next, loading, error, ready: !loading && loadedKey === key, loadMore };
}

function Chip({ pressed, onClick, children, label }: { pressed: boolean; onClick: () => void; children: string; label?: string }) {
  return (
    <button type="button" className="chip" aria-pressed={pressed} aria-label={label} onClick={onClick}>
      {children}
    </button>
  );
}

function ChipSelect<V extends string | number>({
  label,
  value,
  onChange,
  options,
}: {
  label: string;
  value: V;
  onChange: (v: V) => void;
  options: { value: V; label: string }[];
}) {
  return (
    <select
      className="chip"
      aria-label={label}
      value={String(value)}
      onChange={(e) => {
        const raw = e.target.value;
        const hit = options.find((o) => String(o.value) === raw);
        if (hit) onChange(hit.value);
      }}
    >
      {options.map((o) => (
        <option key={String(o.value)} value={String(o.value)}>
          {o.label}
        </option>
      ))}
    </select>
  );
}

/** Small family lists stay a select; large ones (real clouds offer 100+ size families) get a searchable combobox. */
function FamilyFilter({ label, value, onChange, families }: { label: string; value: string; onChange: (v: string) => void; families: string[] }) {
  const id = useId();
  const sorted = useMemo(() => [...families].sort(), [families]);
  if (sorted.length <= 12) {
    return <ChipSelect label={label} value={value} onChange={onChange} options={[{ value: "", label: "Any family" }, ...sorted.map((x) => ({ value: x, label: x }))]} />;
  }
  return (
    <span className="chip-combo">
      <label htmlFor={id} className="visually-hidden">
        {label}
      </label>
      <Combobox
        id={id}
        value={value}
        onChange={onChange}
        placeholder="Any family"
        options={[{ value: "", label: "Any family" }, ...sorted.map((x) => ({ value: x, label: x }))]}
      />
    </span>
  );
}
/** Size picker: every type in the region, sorted by price, with chips. */
export function SizePicker({
  id,
  accountId,
  region,
  value,
  selected,
  image,
  facets,
  currency,
  refresh,
  onChange,
  describedBy,
  invalid,
  label,
}: {
  id: string;
  accountId: string;
  region: string;
  value: string;
  selected: CloudSize | null;
  image: CloudOption | null;
  facets: CatalogFacets | null;
  currency: string;
  refresh: number;
  onChange: (s: CloudSize) => void;
  describedBy?: string;
  invalid?: boolean;
  label: string;
}) {
  const [f, setF] = useState<SizeFilters>(NO_SIZE_FILTERS);
  const [q, setQ] = useState("");
  const [opened, setOpened] = useState(true);
  const query = useMemo(() => sizeQuery(f, q, image), [f, q, image]);
  const list = useCatalogList<CloudSize>(accountId, region, query, opened, refresh);
  const options = useMemo(() => list.items.map((s) => sizeOption(s, currency)), [list.items, currency]);
  const set = (p: Partial<SizeFilters>) => setF((cur) => ({ ...cur, ...p }));
  // Without a choice yet, take the cheapest usable size of the first page
  // (sorted by price) with enough memory to boot, once a price is known.
  useEffect(() => {
    // Only from a page loaded for the current filters and image (never a
    // stale list from before the image was chosen).
    if (!list.ready || !image) return;
    if (value) {
      // Keep the chosen size's price fresh once prices load.
      const cur = list.items.find((s) => s.id === value);
      if (cur && selected && (cur.price_state !== selected.price_state || cur.monthly_usd_micros !== selected.monthly_usd_micros)) onChange(cur);
      return;
    }
    const first = defaultSize(list.items, image);
    if (first) onChange(first);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value, list.items, list.ready, image]);
  const lockedArch = image?.arch ?? "";
  return (
    <div className="catalog-picker">
      <div className="chips" role="group" aria-label={`${label} filters`}>
        <span className="chip-label" aria-hidden="true">
          Filters
        </span>
        {lockedArch ? (
          <span className="chip" title="Set by the chosen image">
            {lockedArch} (image)
          </span>
        ) : (
          (["amd64", "arm64"] as const).map((a) => (
            <Chip key={a} pressed={f.arch === a} onClick={() => set({ arch: f.arch === a ? "" : a })}>
              {a}
            </Chip>
          ))
        )}
        {facets?.gpu !== false ? (
          <Chip pressed={f.gpu === "yes"} onClick={() => set({ gpu: f.gpu === "yes" ? "" : "yes" })} label="GPU sizes only">
            GPU
          </Chip>
        ) : null}
        {facets && facets.size_families.length > 0 ? (
          <FamilyFilter
            label="Size family"
            value={f.family}
            onChange={(v) => set({ family: v })}
            families={facets.size_families}
          />
        ) : null}
        <ChipSelect
          label="Minimum vCPU"
          value={f.vcpuMin}
          onChange={(v) => set({ vcpuMin: v })}
          options={[{ value: 0, label: "Any vCPU" }, ...VCPU_PRESETS.filter((n) => !facets || n <= facets.max_vcpu).map((n) => ({ value: n, label: `≥ ${n} vCPU` }))]}
        />
        <ChipSelect
          label="Minimum memory"
          value={f.memoryMinGiB}
          onChange={(v) => set({ memoryMinGiB: v })}
          options={[
            { value: 0, label: "Any memory" },
            ...MEMORY_PRESETS.filter((n) => !facets || n * 1024 <= facets.max_memory_mib).map((n) => ({ value: n, label: `≥ ${n} GiB` })),
          ]}
        />
        <ChipSelect
          label="Maximum monthly price"
          value={f.priceMaxUSD}
          onChange={(v) => set({ priceMaxUSD: v })}
          options={[{ value: 0, label: "Any price" }, ...PRICE_PRESETS.map((n) => ({ value: n, label: `≤ $${n.toLocaleString("en-US")}/mo` }))]}
        />
        {activeFilters(f) ? (
          <button type="button" className="chip" onClick={() => setF(NO_SIZE_FILTERS)}>
            Clear filters
          </button>
        ) : null}
      </div>
      <VirtualCombobox
        id={id}
        value={value}
        selectedLabel={selected ? `${selected.type || selected.id} · ${sizeOption(selected, currency).badge}` : value}
        options={options}
        total={list.total}
        hasMore={list.hasMore}
        loading={list.loading}
        onQuery={setQ}
        onLoadMore={list.loadMore}
        onOpen={() => setOpened(true)}
        onChange={(v) => {
          const s = list.items.find((x) => x.id === v);
          if (s) onChange(s);
        }}
        placeholder="Search sizes (type, family, GPU)"
        label={`${label} options, sorted by monthly price`}
        describedBy={describedBy}
        invalid={invalid}
      />
      {list.error ? (
        <p className="field-error" role="alert">
          {list.error.message}
        </p>
      ) : null}
    </div>
  );
}

/** Image picker: curated families, own and shared images, with chips. */
export function ImagePicker({
  id,
  accountId,
  region,
  value,
  selected,
  facets,
  onChange,
  describedBy,
  invalid,
  label,
  linuxOnly,
}: {
  id: string;
  accountId: string;
  region: string;
  value: string;
  selected: CloudOption | null;
  facets: CatalogFacets | null;
  onChange: (im: CloudOption) => void;
  describedBy?: string;
  invalid?: boolean;
  label: string;
  /** v49: the provider provisions Linux only; the OS filter is locked to Linux. */
  linuxOnly?: boolean;
}) {
  const base: ImageFilters = linuxOnly ? { ...NO_IMAGE_FILTERS, os: "linux" } : NO_IMAGE_FILTERS;
  const [f, setF] = useState<ImageFilters>(base);
  const [q, setQ] = useState("");
  const [opened, setOpened] = useState(true);
  const query = useMemo(() => imageQuery(f, q), [f, q]);
  const list = useCatalogList<CloudOption>(accountId, region, query, opened);
  const options: VirtualOption[] = useMemo(() => list.items.map(imageOption), [list.items]);
  const set = (p: Partial<ImageFilters>) => setF((cur) => ({ ...cur, ...p }));
  // Without a choice yet, take the first usable image of the first page.
  useEffect(() => {
    if (value || !list.ready) return;
    const first = list.items.find((im) => !im.disabled && !(linuxOnly && im.os === "windows"));
    if (first) onChange(first);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value, list.items, list.ready]);
  return (
    <div className="catalog-picker">
      <div className="chips" role="group" aria-label={`${label} filters`}>
        <span className="chip-label" aria-hidden="true">
          Filters
        </span>
        {linuxOnly ? (
          <span className="chip" title="This provider provisions Linux servers only">
            Linux (provider)
          </span>
        ) : (
          (["linux", "windows"] as const).map((o) => (
            <Chip key={o} pressed={f.os === o} onClick={() => set({ os: f.os === o ? "" : o })}>
              {o === "linux" ? "Linux" : "Windows"}
            </Chip>
          ))
        )}
        {(["amd64", "arm64"] as const).map((a) => (
          <Chip key={a} pressed={f.arch === a} onClick={() => set({ arch: f.arch === a ? "" : a })}>
            {a}
          </Chip>
        ))}
        {facets && facets.image_families.length > 0 ? (
          <FamilyFilter
            label="Image family"
            value={f.family}
            onChange={(v) => set({ family: v })}
            families={facets.image_families}
          />
        ) : null}
        <ChipSelect
          label="Image source"
          value={f.source}
          onChange={(v) => set({ source: v })}
          options={[
            { value: "" as const, label: "Any source" },
            ...(["official", "account", "shared"] as const).map((s) => ({ value: s, label: sourceText[s] })),
          ]}
        />
        {activeFilters(f) > activeFilters(base) ? (
          <button type="button" className="chip" onClick={() => setF(base)}>
            Clear filters
          </button>
        ) : null}
      </div>
      <VirtualCombobox
        id={id}
        value={value}
        selectedLabel={selected?.name ?? value}
        options={options}
        total={list.total}
        hasMore={list.hasMore}
        loading={list.loading}
        onQuery={setQ}
        onLoadMore={list.loadMore}
        onOpen={() => setOpened(true)}
        onChange={(v) => {
          const im = list.items.find((x) => x.id === v);
          if (im) onChange(im);
        }}
        placeholder="Search images (Ubuntu, Debian 12, Windows 2025…)"
        label={`${label} options`}
        describedBy={describedBy}
        invalid={invalid}
      />
      {list.error ? (
        <p className="field-error" role="alert">
          {list.error.message}
        </p>
      ) : null}
    </div>
  );
}
