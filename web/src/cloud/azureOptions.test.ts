import { describe, expect, it } from "vitest";
import {
  addUnique,
  changedText,
  formFromOptions,
  legacyLocations,
  legacySizes,
  optionsFormField,
  optionsPatch,
  optionsSummary,
  validateOptions,
} from "./azureOptions";
import type { AzureOptions } from "./credentialsApi";

const stored: AzureOptions = {
  tenant_id: "contoso.onmicrosoft.com",
  client_id: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
  resource_group: "eridian-nodes",
  locations: [],
  vm_sizes: [],
  disk_sku: "Premium_LRS",
  public_ip: true,
};

describe("Azure server options (v32)", () => {
  it("patches only changed fields and never secret ones", () => {
    const f = formFromOptions(stored);
    expect(optionsPatch(stored, f)).toEqual({});
    const p = optionsPatch(stored, { ...f, diskSku: "StandardSSD_LRS", publicIp: false });
    expect(p).toEqual({ disk_sku: "StandardSSD_LRS", public_ip: false });
    expect(p).not.toHaveProperty("client_secret");
    expect(optionsPatch(stored, { ...f, sshKey: "  " })).toEqual({});
  });

  it("clears a legacy vm_sizes list on save (ST2 gap: sizes are account settings)", () => {
    const legacy = { ...stored, vm_sizes: ["Standard_D2s_v5"] };
    expect(legacySizes(legacy)).toEqual(["Standard_D2s_v5"]);
    const f = formFromOptions(legacy);
    expect(f).not.toHaveProperty("vmSizes");
    expect(optionsPatch(legacy, f)).toEqual({ vm_sizes: [] });
    expect(optionsPatch(legacy, { ...f, publicIp: false })).toEqual({ public_ip: false, vm_sizes: [] });
  });

  it("offers no location list; clears a legacy one on save (1.1.2: Allowed regions limits locations)", () => {
    const legacy = { ...stored, locations: ["westeurope", "eastus"] };
    expect(legacyLocations(legacy)).toEqual(["westeurope", "eastus"]);
    const f = formFromOptions(legacy);
    expect(f).not.toHaveProperty("locations");
    expect(optionsPatch(legacy, f)).toEqual({ locations: [] });
    expect(optionsPatch({ ...legacy, vm_sizes: ["Standard_D2s_v5"] }, { ...f, publicIp: false })).toEqual({
      public_ip: false,
      locations: [],
      vm_sizes: [],
    });
    expect(optionsFormField("options.locations")).toBeUndefined();
    expect(optionsSummary(stored).locations).toBe("every location, limited by account Settings (allowed regions)");
    expect(optionsSummary(legacy).locations).toMatch(/legacy list in the credential ignored: westeurope, eastus$/);
    expect(changedText(["locations"])).toBe("legacy location list removed");
  });

  it("adds entries once, case-insensitively", () => {
    expect(addUnique(["westeurope"], " WestEurope ")).toEqual(["westeurope"]);
    expect(addUnique(["westeurope"], "eastus")).toEqual(["westeurope", "eastus"]);
    expect(addUnique([], "")).toEqual([]);
  });

  it("validates the SSH key like api/v1", () => {
    const f = formFromOptions(stored);
    expect(validateOptions(f)).toEqual({});
    expect(validateOptions({ ...f, sshKey: "not a key" }).sshKey).toBeDefined();
    expect(validateOptions({ ...f, sshKey: "ssh-ed25519 AAAAC3Nza you@host" })).toEqual({});
  });

  it("maps controller fields and summarizes", () => {
    expect(optionsFormField("options.vm_sizes")).toBeUndefined();
    expect(optionsFormField("options.disk_sku")).toBe("diskSku");
    expect(optionsFormField("data.client_secret")).toBeUndefined();
    const s = optionsSummary({ ...stored, vm_sizes: ["A", "B", "C", "D", "E", "F"], public_ip: false, disk_sku: "Standard_LRS" });
    expect(s.sizes).toBe("account Settings (allowed sizes); legacy list in the credential ignored: A, B, C, D and 2 more");
    expect(s.disk).toBe("Standard HDD");
    expect(s.publicIp).toMatch(/^none/);
    expect(optionsSummary(stored).sizes).toBe("account Settings (allowed sizes)");
    expect(changedText(["vm_sizes", "public_ip"])).toBe("legacy VM size list removed, public IPv4");
  });
});
