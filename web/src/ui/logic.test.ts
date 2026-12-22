import { describe, expect, it } from "vitest";
import { arcPath, hasCoords, labelSides, MAP_H, MAP_W, MAX_TOASTS, meterPercent, outlinePath, project, rovingIndex, toastDuration, toastReducer, trapTarget, type ToastItem } from "./logic";

describe("trapTarget (Dialog focus trap)", () => {
  it("wraps Tab from the last control to the first", () => {
    expect(trapTarget(3, 2, false)).toBe(0);
  });
  it("wraps Shift+Tab from the first control to the last", () => {
    expect(trapTarget(3, 0, true)).toBe(2);
  });
  it("leaves Tab between controls to the browser", () => {
    expect(trapTarget(3, 1, false)).toBeNull();
    expect(trapTarget(3, 1, true)).toBeNull();
    expect(trapTarget(3, 0, false)).toBeNull();
    expect(trapTarget(3, 2, true)).toBeNull();
  });
  it("pulls focus back in when it is on none of the controls", () => {
    expect(trapTarget(3, -1, false)).toBe(0);
    expect(trapTarget(3, -1, true)).toBe(2);
  });
  it("keeps a single control focused and has no target without controls", () => {
    expect(trapTarget(1, 0, false)).toBe(0);
    expect(trapTarget(1, 0, true)).toBe(0);
    expect(trapTarget(0, -1, false)).toBeNull();
  });
});

describe("rovingIndex (ChoiceGroup and WorldMap keys)", () => {
  const none = [false, false, false];
  it("moves with arrows and wraps at both ends", () => {
    expect(rovingIndex("ArrowRight", 0, none)).toBe(1);
    expect(rovingIndex("ArrowDown", 2, none)).toBe(0);
    expect(rovingIndex("ArrowLeft", 0, none)).toBe(2);
    expect(rovingIndex("ArrowUp", 2, none)).toBe(1);
  });
  it("skips disabled choices", () => {
    expect(rovingIndex("ArrowRight", 0, [false, true, false])).toBe(2);
    expect(rovingIndex("ArrowLeft", 0, [false, false, true])).toBe(1);
  });
  it("jumps to the first and last enabled choice with Home and End", () => {
    expect(rovingIndex("Home", 2, [true, false, false])).toBe(1);
    expect(rovingIndex("End", 0, [false, false, true])).toBe(1);
    expect(rovingIndex("Home", 0, none)).toBeNull();
  });
  it("returns null when there is nowhere else to go or the key is not handled", () => {
    expect(rovingIndex("ArrowRight", 0, [false, true, true])).toBeNull();
    expect(rovingIndex("ArrowRight", 0, [])).toBeNull();
    expect(rovingIndex("Enter", 0, none)).toBeNull();
    expect(rovingIndex("a", 0, none)).toBeNull();
  });
  it("starts from the edge when nothing in the group is focused", () => {
    expect(rovingIndex("ArrowRight", -1, none)).toBe(0);
    expect(rovingIndex("ArrowLeft", -1, none)).toBe(2);
  });
});

describe("toastReducer", () => {
  const t = (id: number, title = `t${id}`): ToastItem => ({ id, tone: "good", title });
  it("appends new toasts and dismisses by id", () => {
    let s = toastReducer([], { type: "push", toast: t(1) });
    s = toastReducer(s, { type: "push", toast: t(2) });
    expect(s.map((x) => x.id)).toEqual([1, 2]);
    s = toastReducer(s, { type: "dismiss", id: 1 });
    expect(s.map((x) => x.id)).toEqual([2]);
  });
  it("returns the same state when the id is already gone (late timer)", () => {
    const s = [t(1)];
    expect(toastReducer(s, { type: "dismiss", id: 9 })).toBe(s);
  });
  it("keeps the newest MAX_TOASTS", () => {
    let s: readonly ToastItem[] = [];
    for (let i = 1; i <= MAX_TOASTS + 2; i++) s = toastReducer(s, { type: "push", toast: t(i) });
    expect(s).toHaveLength(MAX_TOASTS);
    expect(s[0]?.id).toBe(3);
    expect(s.at(-1)?.id).toBe(MAX_TOASTS + 2);
  });
  it("replaces an identical message instead of stacking it", () => {
    let s = toastReducer([], { type: "push", toast: t(1, "Saved") });
    s = toastReducer(s, { type: "push", toast: t(2, "Other") });
    s = toastReducer(s, { type: "push", toast: t(3, "Saved") });
    expect(s.map((x) => x.id)).toEqual([2, 3]);
    // Same title, different tone: a different message.
    s = toastReducer(s, { type: "push", toast: { id: 4, tone: "bad", title: "Saved" } });
    expect(s.map((x) => x.id)).toEqual([2, 3, 4]);
  });
  it("holds problems on screen longer than confirmations", () => {
    expect(toastDuration("bad")).toBeGreaterThan(toastDuration("good"));
    expect(toastDuration("warn")).toBeGreaterThan(toastDuration(undefined));
  });
});

describe("meterPercent", () => {
  it("is the share of max, clamped", () => {
    expect(meterPercent(25, 100)).toBe(25);
    expect(meterPercent(150, 100)).toBe(100);
    expect(meterPercent(-5, 100)).toBe(0);
  });
  it("is 0 without a usable max", () => {
    expect(meterPercent(5, 0)).toBe(0);
    expect(meterPercent(5, Number.NaN)).toBe(0);
    expect(meterPercent(Number.NaN, 10)).toBe(0);
  });
});

describe("WorldMap projection", () => {
  it("maps the corners and the centre of the equirectangular canvas", () => {
    expect(project(90, -180)).toEqual({ x: 0, y: 0 });
    expect(project(-90, 180)).toEqual({ x: MAP_W, y: MAP_H });
    expect(project(0, 0)).toEqual({ x: MAP_W / 2, y: MAP_H / 2 });
  });
  it("puts east to the right and north to the top", () => {
    const fra = project(50.1, 8.7);
    const nyc = project(40.7, -74);
    const syd = project(-33.9, 151.2);
    expect(nyc.x).toBeLessThan(fra.x);
    expect(fra.x).toBeLessThan(syd.x);
    expect(fra.y).toBeLessThan(nyc.y);
    expect(nyc.y).toBeLessThan(syd.y);
    expect(fra.x).toBeCloseTo(524.17, 1);
    expect(fra.y).toBeCloseTo(110.83, 1);
  });
  it("accepts only finite coordinates in range", () => {
    expect(hasCoords({ lat: 0, lon: 0 })).toBe(true);
    expect(hasCoords({ lat: 51.5, lon: -0.1 })).toBe(true);
    expect(hasCoords({ lat: null, lon: 3 })).toBe(false);
    expect(hasCoords({ lon: 3 })).toBe(false);
    expect(hasCoords({ lat: Number.NaN, lon: 3 })).toBe(false);
    expect(hasCoords({ lat: 91, lon: 3 })).toBe(false);
    expect(hasCoords({ lat: 10, lon: 181 })).toBe(false);
  });
  it("draws closed outlines and arcs that bow upward", () => {
    expect(outlinePath([[-180, 90], [0, 0], [180, -90]])).toBe("M0 0L500 250L1000 500Z");
    const d = arcPath({ x: 100, y: 200 }, { x: 300, y: 200 });
    expect(d).toBe("M100 200Q200 156 300 200");
    // Long routes are capped so the arc stays inside the map.
    expect(arcPath({ x: 0, y: 200 }, { x: 1000, y: 200 })).toBe("M0 200Q500 110 1000 200");
  });
  it("keeps labels of neighbouring sites off each other", () => {
    const at = (lat: number, lon: number) => ({ ...project(lat, lon), width: 24 });
    // LON, AMS and FRA sit in a row 10 to 14 units apart: AMS used to be drawn under LON.
    expect(labelSides([at(51.5, -0.1), at(52.4, 4.9), at(50.1, 8.7)])).toEqual(["left", "above", "right"]);
    // ORD, YYZ, NYC.
    expect(labelSides([at(41.9, -87.6), at(43.7, -79.4), at(40.7, -74)])).toEqual(["left", "above", "right"]);
    // Alone: right of the dot; at the right edge: left.
    expect(labelSides([at(-33.9, 151.2)])).toEqual(["right"]);
    expect(labelSides([{ x: MAP_W - 10, y: 200, width: 24 }])).toEqual(["left"]);
    // A site without a label (width 0) still keeps its dot clear.
    expect(labelSides([{ x: 100, y: 100, width: 24 }, { x: 115, y: 100, width: 0 }])).toEqual(["left", "right"]);
  });
});
