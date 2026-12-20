// Pure helpers for VirtualCombobox (card CS6): which rows to render for a
// scroll position, keyboard movement, keeping the active row visible and
// when to fetch the next page. Kept free of React so they are unit-tested.

export interface RowWindow {
  /** First rendered row (inclusive). */
  start: number;
  /** Last rendered row (exclusive). */
  end: number;
  /** Spacer heights above and below the rendered rows. */
  top: number;
  bottom: number;
}

/** Rows to render for scrollTop in a viewport of the given height. */
export function windowRange(scrollTop: number, viewport: number, rowHeight: number, count: number, overscan = 6): RowWindow {
  if (count <= 0 || rowHeight <= 0) return { start: 0, end: 0, top: 0, bottom: 0 };
  const first = Math.floor(Math.max(0, scrollTop) / rowHeight);
  const visible = Math.ceil(Math.max(viewport, rowHeight) / rowHeight);
  const start = Math.max(0, Math.min(count - 1, first - overscan));
  const end = Math.min(count, first + visible + overscan);
  return { start, end, top: start * rowHeight, bottom: (count - end) * rowHeight };
}

export type NavKey = "ArrowDown" | "ArrowUp" | "Home" | "End" | "PageDown" | "PageUp";

/** The active row after a navigation key (wraps on arrows, clamps on pages). */
export function moveActive(active: number, key: NavKey, count: number, page: number): number {
  if (count <= 0) return -1;
  const cur = active < 0 ? -1 : Math.min(active, count - 1);
  switch (key) {
    case "ArrowDown":
      return cur + 1 >= count ? 0 : cur + 1;
    case "ArrowUp":
      return cur <= 0 ? count - 1 : cur - 1;
    case "Home":
      return 0;
    case "End":
      return count - 1;
    case "PageDown":
      return Math.min(count - 1, Math.max(0, cur) + Math.max(1, page));
    case "PageUp":
      return Math.max(0, cur - Math.max(1, page));
  }
}

/** scrollTop that keeps row index fully visible (unchanged when it is). */
export function scrollToShow(index: number, scrollTop: number, viewport: number, rowHeight: number): number {
  if (index < 0) return scrollTop;
  const top = index * rowHeight;
  const bottom = top + rowHeight;
  if (top < scrollTop) return top;
  if (bottom > scrollTop + viewport) return bottom - viewport;
  return scrollTop;
}

/** Whether the next page should load: the window reaches near the loaded end. */
export function needsMore(end: number, loaded: number, hasMore: boolean, threshold = 10): boolean {
  return hasMore && loaded > 0 && end >= loaded - threshold;
}
