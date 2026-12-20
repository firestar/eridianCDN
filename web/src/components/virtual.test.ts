import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { moveActive, needsMore, scrollToShow, windowRange } from "./virtual";
import { VirtualCombobox, type VirtualOption } from "./VirtualCombobox";

describe("windowRange", () => {
  it("renders only the rows in view plus overscan", () => {
    const w = windowRange(0, 320, 56, 1500);
    expect(w.start).toBe(0);
    expect(w.end).toBe(Math.ceil(320 / 56) + 6);
    expect(w.top).toBe(0);
    expect(w.bottom).toBe((1500 - w.end) * 56);
  });
  it("follows the scroll position", () => {
    const w = windowRange(56 * 700, 320, 56, 1500, 4);
    expect(w.start).toBe(696);
    expect(w.end).toBe(700 + 6 + 4);
    expect(w.top + (w.end - w.start) * 56 + w.bottom).toBe(1500 * 56);
  });
  it("clamps at the end and handles empty lists", () => {
    const w = windowRange(56 * 5000, 320, 56, 1500);
    expect(w.end).toBe(1500);
    expect(w.start).toBeLessThan(1500);
    expect(windowRange(0, 320, 56, 0)).toEqual({ start: 0, end: 0, top: 0, bottom: 0 });
  });
});

describe("keyboard", () => {
  it("wraps arrows and clamps pages", () => {
    expect(moveActive(-1, "ArrowDown", 10, 5)).toBe(0);
    expect(moveActive(9, "ArrowDown", 10, 5)).toBe(0);
    expect(moveActive(0, "ArrowUp", 10, 5)).toBe(9);
    expect(moveActive(3, "PageDown", 10, 5)).toBe(8);
    expect(moveActive(8, "PageDown", 10, 5)).toBe(9);
    expect(moveActive(3, "PageUp", 10, 5)).toBe(0);
    expect(moveActive(4, "Home", 10, 5)).toBe(0);
    expect(moveActive(4, "End", 10, 5)).toBe(9);
    expect(moveActive(0, "ArrowDown", 0, 5)).toBe(-1);
  });
  it("scrolls the active row into view only when needed", () => {
    expect(scrollToShow(0, 0, 320, 56)).toBe(0);
    expect(scrollToShow(10, 0, 320, 56)).toBe(11 * 56 - 320);
    expect(scrollToShow(2, 560, 320, 56)).toBe(112);
    expect(scrollToShow(11, 560, 320, 56)).toBe(560);
  });
  it("asks for the next page near the loaded end", () => {
    expect(needsMore(95, 100, true)).toBe(true);
    expect(needsMore(50, 100, true)).toBe(false);
    expect(needsMore(100, 100, false)).toBe(false);
    expect(needsMore(0, 0, true)).toBe(false);
  });
});

describe("VirtualCombobox markup", () => {
  const options: VirtualOption[] = Array.from({ length: 1200 }, (_, i) => ({
    value: `gp1.${i}x`,
    label: `gp1.${i}x`,
    hint: `${i} vCPU`,
    badge: i % 97 === 96 ? "no list price" : `$${i}.00/mo`,
    ...(i === 1 ? { disabled: true, reason: "restricted in this region" } : {}),
  }));
  const html = renderToStaticMarkup(
    createElement(VirtualCombobox, {
      id: "size",
      value: "gp1.0x",
      selectedLabel: "gp1.0x · $0.00/mo",
      options,
      total: 1500,
      hasMore: true,
      onQuery: () => undefined,
      onLoadMore: () => undefined,
      onChange: () => undefined,
      label: "Instance type options",
    }),
  );
  it("is an ARIA combobox with a labelled listbox", () => {
    expect(html).toContain('role="combobox"');
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain('role="listbox"');
    expect(html).toContain('aria-label="Instance type options"');
    expect(html).toContain('value="gp1.0x · $0.00/mo"');
  });
  it("renders a window, not 1200 rows, and announces the full count", () => {
    const rows = html.match(/role="option"/g) ?? [];
    expect(rows.length).toBeGreaterThan(0);
    expect(rows.length).toBeLessThan(30);
    expect(html).toContain('aria-setsize="1500"');
    expect(html).toContain('aria-posinset="1"');
    expect(html).toContain("1,500 matches · scroll for more");
  });
  it("keeps the reason of disabled options visible", () => {
    expect(html).toContain('aria-disabled="true"');
    expect(html).toContain("Unavailable: restricted in this region");
    expect(html).toContain('aria-selected="true"');
  });
});
