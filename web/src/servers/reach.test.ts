import { describe, expect, it } from "vitest";
import { draftErrors, fromText, groupChanges, groupDraft, requestOf, sameDraft, toDraft, type NodeReach } from "./reach";

const rec: NodeReach = {
  schema: "eridian.node_reach/v1",
  scope: "node",
  id: "node_x",
  mode: "controller_dials",
  addresses: [{ role: "control", lan: "10.0.0.5:7405" }],
  revision: 3,
};

describe("reach draft", () => {
  it("round-trips and normalizes", () => {
    const d = toDraft(rec);
    expect(sameDraft(d, { ...d, urls: ["  "] })).toBe(true);
    expect(requestOf({ ...d, urls: ["https://ctl.lan:7404/"] })).toEqual({
      schema: "eridian.node_reach_request/v1",
      mode: "controller_dials",
      addresses: [{ role: "control", lan: "10.0.0.5:7405" }],
      controller_urls: ["https://ctl.lan:7404"],
    });
    expect(requestOf({ mode: "", addresses: [{ role: "peer", lan: "", public: "" }], urls: [] })).toEqual({ schema: "eridian.node_reach_request/v1" });
  });

  it("checks addresses, the control address and URLs", () => {
    expect(draftErrors(toDraft(rec), "node")).toEqual({});
    expect(draftErrors({ mode: "controller_dials", addresses: [], urls: [] }, "node").addresses).toBeTruthy();
    expect(draftErrors({ mode: "controller_dials", addresses: [], urls: [] }, "group").addresses).toBeUndefined();
    expect(draftErrors({ mode: "", addresses: [{ role: "peer", lan: ":7401" }], urls: [] }, "node")["addresses.0.lan"]).toBeTruthy();
    expect(draftErrors({ mode: "", addresses: [{ role: "peer", public: "a:99999" }], urls: [] }, "node")["addresses.0.public"]).toBeTruthy();
    expect(
      draftErrors({ mode: "", addresses: [{ role: "peer", lan: "a:1" }, { role: "peer", lan: "b:1" }], urls: [] }, "node")["addresses.1.role"],
    ).toBeTruthy();
    expect(draftErrors({ mode: "", addresses: [], urls: ["http://x"] }, "node")["urls.0"]).toBeTruthy();
    expect(draftErrors({ mode: "", addresses: [], urls: ["https://x/path"] }, "node")["urls.0"]).toBeTruthy();
  });

  it("names value sources", () => {
    const g = (id: string) => (id === "grp_a" ? "Cloud" : id);
    expect(fromText("group:grp_a", g)).toBe("from group Cloud");
    expect(fromText("node", g)).toBe("set for this server");
    expect(fromText("listen", g)).toContain("Listen addresses");
  });

describe("group reach", () => {
  const grp: NodeReach = { schema: "eridian.node_reach/v1", scope: "group", id: "grp_a", controller_urls: ["https://ctl.lan:7404"], revision: 2 };

  it("drops addresses and lists mode and URL changes only", () => {
    const o = groupDraft({ ...grp, addresses: [{ role: "control", lan: "10.0.0.5:7405" }] });
    expect(o.addresses).toEqual([]);
    expect(groupChanges(o, { ...o, urls: ["https://ctl.lan:7404/", " "] })).toEqual([]);
    const ch = groupChanges(o, { ...o, mode: "controller_dials", urls: [] });
    expect(ch.map((c) => c.label)).toEqual(["Control connection", "Controller URLs"]);
    expect(ch[0]!.before).toContain("Inherit");
    expect(ch[1]).toEqual({ label: "Controller URLs", before: "https://ctl.lan:7404", after: "Inherit" });
    expect(requestOf({ ...o, mode: "controller_dials" })).toEqual({
      schema: "eridian.node_reach_request/v1",
      mode: "controller_dials",
      controller_urls: ["https://ctl.lan:7404"],
    });
  });
});
});

describe("edge exposure (card PD3)", () => {
  it("keeps the record's exposure on save and reviews changes", () => {
    const withEx: NodeReach = { ...rec, exposure: "internal" };
    const d = toDraft(withEx);
    expect(d.exposure).toBe("internal");
    // Saving an unrelated change must not drop the exposure.
    expect(requestOf({ ...d, urls: ["https://ctl.lan:7404"] })).toMatchObject({ exposure: "internal" });
    expect(sameDraft(d, { ...d, exposure: "public" })).toBe(false);
    const g = groupDraft({ schema: "eridian.node_reach/v1", scope: "group", id: "grp_a", revision: 1 });
    expect(groupChanges(g, { ...g, exposure: "internal" })).toEqual([{ label: "Edge exposure", before: "Inherit (site, else public)", after: "Internal" }]);
    expect(requestOf({ ...g, exposure: "" })).not.toHaveProperty("exposure");
    expect(fromText("site", () => "")).toBe("from its site");
  });
});
