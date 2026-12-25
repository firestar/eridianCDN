import { createElement as h } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { AddCloudAccount, ReauthFields, SecretFields } from "./AddCloudAccount";
import { credentialKind, type CloudProviderInfo } from "./api";
import {
  buildSecret,
  emptySecretForm,
  formField,
  gcpKeySummary,
  GUIDES,
  guideFor,
  isSecretProvider,
  SECRET_PROVIDERS,
  secretFields,
  withoutSecrets,
  type SecretErrors,
  type SecretProvider,
} from "./credentials";
import { OVH_SUBSIDIARIES } from "./providers";

const AWS_SECRET = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY";
const AZURE_SECRET = "azure~client.secret-value-123";
const GCP_KEY = JSON.stringify({
  type: "service_account",
  project_id: "eridian-demo",
  private_key_id: "abc",
  private_key: "-----BEGIN PRIVATE KEY-----\nMIIE...\n-----END PRIVATE KEY-----\n",
  client_email: "eridian@eridian-demo.iam.gserviceaccount.com",
});

const fields = (provider: SecretProvider, idPrefix: string, errors: SecretErrors = {}) =>
  renderToStaticMarkup(h(SecretFields, { provider, form: emptySecretForm(), set: () => {}, errors, idPrefix }));

describe("buildSecret", () => {
  it("builds the AWS block and validates shape", () => {
    const f = { ...emptySecretForm(), awsKeyId: " AKIAIOSFODNN7EXAMPLE ", awsSecret: AWS_SECRET };
    expect(buildSecret("aws", f)).toEqual({
      errors: {},
      data: { access_key_id: "AKIAIOSFODNN7EXAMPLE", secret_access_key: AWS_SECRET },
    });
    const bad = buildSecret("aws", { ...f, awsKeyId: "akia-lower", awsSecret: "short" });
    expect(bad.data).toBeUndefined();
    expect(Object.keys(bad.errors).sort()).toEqual(["awsKeyId", "awsSecret"]);
    // Messages never echo what was typed.
    expect(JSON.stringify(bad.errors)).not.toContain("short");
  });

  it("AWS: temporary ASIA keys with a session token", () => {
    const f = { ...emptySecretForm(), awsKeyId: "ASIAIOSFODNN7EXAMPLE", awsSecret: AWS_SECRET, awsSession: "FwoGZXIvYXdzEBYaDtoken" };
    expect(buildSecret("aws", f).data).toMatchObject({ access_key_id: "ASIAIOSFODNN7EXAMPLE", session_token: "FwoGZXIvYXdzEBYaDtoken" });
    const html = fields("aws", "k");
    expect(html).toContain("ASIA");
    expect(html).toContain("AKIA");
  });

  it("asks for no region, location or zone list: every one is offered, Allowed regions limits (1.1.2)", () => {
    const aws = buildSecret("aws", { ...emptySecretForm(), awsKeyId: "AKIAIOSFODNN7EXAMPLE", awsSecret: AWS_SECRET }).data;
    expect(aws).not.toHaveProperty("regions");
    const az = buildSecret("azure", {
      ...emptySecretForm(),
      azureTenant: "contoso.onmicrosoft.com",
      azureClient: "11111111-2222-3333-4444-555555555555",
      azureSecret: AZURE_SECRET,
      azureGroup: "eridian-nodes",
    }).data;
    expect(az).not.toHaveProperty("locations");
    expect(buildSecret("gcp", { ...emptySecretForm(), gcpKey: GCP_KEY }).data).not.toHaveProperty("zones");
    expect(emptySecretForm()).not.toHaveProperty("places");
    for (const [p, word, field] of [
      ["aws", "region", "regions"],
      ["azure", "location", "locations"],
      ["gcp", "zone", "zones"],
    ] as const) {
      const html = fields(p, "p");
      expect(html, p).not.toContain('name="p-places"');
      expect(html, p).not.toMatch(/(Regions|Locations|Zones) \(optional\)/);
      expect(html, p).toContain(`Every ${word} the provider offers is available`);
      expect(html, p).toContain("Allowed regions");
      // A controller error about a legacy list is not a form field (shown as a form error).
      expect(formField(p, `data.${field}`), p).toBeUndefined();
    }
  });

  it("builds the Azure block; subscription optional, resource group required", () => {
    const f = {
      ...emptySecretForm(),
      azureTenant: "contoso.onmicrosoft.com",
      azureClient: "11111111-2222-3333-4444-555555555555",
      azureSecret: AZURE_SECRET,
      azureGroup: "eridian-nodes",
    };
    expect(buildSecret("azure", f).data).toEqual({
      tenant_id: "contoso.onmicrosoft.com",
      client_id: "11111111-2222-3333-4444-555555555555",
      client_secret: AZURE_SECRET,
      resource_group: "eridian-nodes",
    });
    expect(buildSecret("azure", { ...f, azureGroup: "", azureSubscription: "nope" }).errors).toMatchObject({
      azureGroup: expect.any(String),
      azureSubscription: expect.any(String),
    });
  });

  it("Azure (CS3): uppercase tenant domain lowercased, Secret ID hint, SSH key", () => {
    const f = {
      ...emptySecretForm(),
      azureTenant: " Contoso.OnMicrosoft.COM ",
      azureClient: "11111111-2222-3333-4444-555555555555",
      azureSecret: AZURE_SECRET,
      azureGroup: "eridian-nodes",
    };
    const ok = buildSecret("azure", f);
    expect(ok.errors).toEqual({});
    expect(ok.data).toMatchObject({ tenant_id: "contoso.onmicrosoft.com" });
    // A GUID-shaped secret is the Secret ID, not the Value.
    expect(buildSecret("azure", { ...f, azureSecret: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" }).errors.azureSecret).toMatch(/Secret ID/);
    const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample you@host";
    expect(buildSecret("azure", { ...f, azureSshKey: key }).data).toMatchObject({ ssh_public_key: key });
    expect(buildSecret("azure", { ...f, azureSshKey: "not a key" }).errors.azureSshKey).toBeDefined();
    expect(buildSecret("azure", f).data).not.toHaveProperty("ssh_public_key");
    expect(formField("azure", "data.ssh_public_key")).toBe("azureSshKey");
    expect(formField("azure", "data.subscription_id")).toBe("azureSubscription");
    const html = fields("azure", "z");
    expect(html).toContain('name="z-azureSshKey"');
    expect(html).toContain("SSH public key (optional)");
  });

  it("Azure server options: disk_sku, public_ip (CS3 gap); no vm_sizes (ST2 gap: account settings)", () => {
    const f = {
      ...emptySecretForm(),
      azureTenant: "contoso.onmicrosoft.com",
      azureClient: "11111111-2222-3333-4444-555555555555",
      azureSecret: AZURE_SECRET,
      azureGroup: "eridian-nodes",
    };
    // Defaults: nothing sent (adapter: every size, Premium_LRS, public IP).
    const d = buildSecret("azure", f).data;
    expect(d).not.toHaveProperty("vm_sizes");
    expect(d).not.toHaveProperty("disk_sku");
    expect(d).not.toHaveProperty("public_ip");
    const ok = buildSecret("azure", { ...f, azureDiskSku: "Standard_LRS", azurePublicIp: false });
    expect(ok.errors).toEqual({});
    expect(ok.data).toMatchObject({ disk_sku: "Standard_LRS", public_ip: false });
    expect(ok.data).not.toHaveProperty("vm_sizes");
    expect(buildSecret("azure", { ...f, azureDiskSku: "UltraSSD_LRS" as never }).errors.azureDiskSku).toBeDefined();
    expect(formField("azure", "data.vm_sizes")).toBeUndefined();
    expect(formField("azure", "data.disk_sku")).toBe("azureDiskSku");
    expect(formField("azure", "data.public_ip")).toBe("azurePublicIp");
    expect(formField("aws", "data.vm_sizes")).toBeUndefined();
    const html = fields("azure", "z");
    expect(html).not.toContain("azureVmSizes");
    expect(html).toContain("allowed sizes");
    expect(html).toMatch(/<select[^>]*name="z-azureDiskSku"/);
    for (const v of ["Premium_LRS", "StandardSSD_LRS", "Standard_LRS"]) expect(html).toContain(`value="${v}"`);
    const sw = html.match(/<input[^>]*name="z-azurePublicIp"[^>]*>/)?.[0] ?? "";
    for (const a of ['type="checkbox"', 'role="switch"', 'checked=""', 'aria-describedby="z-azurePublicIp-hint"']) expect(sw).toContain(a);
    expect(html).toContain("Public IPv4 address per server");
    expect(fields("aws", "a")).not.toContain("azureDiskSku");
  });

  it("accepts a pasted GCP key file and rejects other JSON", () => {
    const ok = buildSecret("gcp", { ...emptySecretForm(), gcpKey: GCP_KEY });
    expect(ok.data).toEqual({ service_account_key: GCP_KEY });
    expect(buildSecret("gcp", { ...emptySecretForm(), gcpKey: "{not json" }).errors.gcpKey).toMatch(/whole JSON key/);
    expect(buildSecret("gcp", { ...emptySecretForm(), gcpKey: '{"type":"authorized_user"}' }).errors.gcpKey).toMatch(/service account/);
    expect(gcpKeySummary(GCP_KEY)).toBe("eridian@eridian-demo.iam.gserviceaccount.com · project eridian-demo");
    expect(gcpKeySummary(GCP_KEY)).not.toContain("PRIVATE");
  });

  it("maps server data fields to form fields per provider", () => {
    expect(formField("aws", "data.secret_access_key")).toBe("awsSecret");
    expect(formField("azure", "data.resource_group")).toBe("azureGroup");
    expect(formField("gcp", "data.service_account_key")).toBe("gcpKey");
    expect(formField("aws", "password")).toBeUndefined();
    expect(credentialKind("gcp")).toBe("cloud.gcp");
    expect(formField("aws", undefined)).toBeUndefined();
  });

  it("asks for the current password and an optional MFA code", () => {
    const html = renderToStaticMarkup(h(ReauthFields, { value: { password: "", code: "" }, set: () => {}, error: null, idPrefix: "r" }));
    expect(html.match(/<input[^>]*name="r-confirm-password"[^>]*>/)?.[0]).toContain('autoComplete="current-password"');
    expect(html.match(/<input[^>]*name="r-confirm-code"[^>]*>/)?.[0]).toContain('autoComplete="one-time-code"');
  });
});

describe("guides", () => {
  it("covers every console provider with steps (and permissions where a guide module exists)", () => {
    for (const p of SECRET_PROVIDERS) {
      expect(isSecretProvider(p)).toBe(true);
      expect(guideFor(p).steps.length, p).toBeGreaterThan(1);
      expect(guideFor(p).identity, p).not.toBe("");
    }
    for (const p of ["aws", "azure", "gcp"] as const) {
      expect(GUIDES[p].steps.length).toBeGreaterThan(2);
      expect(GUIDES[p].permissions.length).toBeGreaterThan(2);
    }
    expect(GUIDES.aws.permissions).toContain("ec2:RunInstances");
    expect(isSecretProvider("fake")).toBe(false);
  });
  it("generic guide for a provider without a module names the currency setting and Linux only", () => {
    const g = guideFor("__nomodule__");
    expect(g.permissions).toEqual([]);
    if (!GUIDES.hetzner) {
      const h = guideFor("hetzner");
      expect(h.identity).toContain("API token");
      expect(h.steps.join(" ")).toContain("Currency rates");
      expect(h.notes.join(" ")).toContain("Linux only");
    }
  });
});

describe("budget provider credentials (v49)", () => {
  const HZ = "a".repeat(32) + "B".repeat(32);
  it("token providers send only api_token and check the documented shape", () => {
    expect(buildSecret("hetzner", { ...emptySecretForm(), apiToken: ` ${HZ} ` })).toEqual({ errors: {}, data: { api_token: HZ } });
    expect(buildSecret("digitalocean", { ...emptySecretForm(), apiToken: "dop_v1_" + "0".repeat(64) }).data).toEqual({ api_token: "dop_v1_" + "0".repeat(64) });
    expect(buildSecret("vultr", { ...emptySecretForm(), apiToken: "A1".repeat(18) }).errors).toEqual({});
    expect(buildSecret("linode", { ...emptySecretForm(), apiToken: "f".repeat(64) }).errors).toEqual({});
    for (const [p, bad] of [
      ["hetzner", "short"],
      ["digitalocean", "dop_v1_xyz"],
      ["vultr", "a1".repeat(18)],
      ["linode", "F".repeat(64)],
    ] as const) {
      const r = buildSecret(p, { ...emptySecretForm(), apiToken: bad });
      expect(r.data, p).toBeUndefined();
      expect(r.errors.apiToken, p).toBeDefined();
      expect(r.errors.apiToken, p).not.toContain(bad);
    }
    expect(buildSecret("hetzner", { ...emptySecretForm(), apiToken: "a b" }).errors.apiToken).toMatch(/without spaces/);
    expect(formField("hetzner", "data.api_token")).toBe("apiToken");
    expect(credentialKind("vultr")).toBe("cloud.vultr");
  });
  it("OVHcloud: user, password, project and subsidiary; US uses OVHcloud US, others the default auth URL", () => {
    const f = { ...emptySecretForm(), ovhUser: "user-AbC123xyz", ovhPassword: "s3cret-pass", ovhProject: "0123456789ABCDEF0123456789abcdef" };
    // The subsidiary (B5) is always sent: it picks the OVH price catalog.
    expect(buildSecret("ovh", f)).toEqual({
      errors: {},
      data: { user_name: "user-AbC123xyz", password: "s3cret-pass", project_id: "0123456789abcdef0123456789abcdef", subsidiary: "FR" },
    });
    const ie = buildSecret("ovh", { ...f, ovhSubsidiary: "IE" }).data as { subsidiary?: string; auth_url?: string };
    expect(ie.subsidiary).toBe("IE");
    expect(ie.auth_url).toBeUndefined();
    expect(buildSecret("ovh", { ...f, ovhSubsidiary: "EU" }).data).toMatchObject({ subsidiary: "EU" });
    expect(buildSecret("ovh", { ...f, ovhSubsidiary: "US" }).data).toMatchObject({ auth_url: "https://auth.cloud.ovh.us/v3", subsidiary: "US" });
    const bad = buildSecret("ovh", { ...f, ovhUser: "admin", ovhPassword: "short", ovhProject: "xyz", ovhSubsidiary: "ZZ" });
    expect(Object.keys(bad.errors).sort()).toEqual(["ovhPassword", "ovhProject", "ovhSubsidiary", "ovhUser"]);
    expect(JSON.stringify(bad.errors)).not.toContain("short");
    expect(formField("ovh", "data.password")).toBe("ovhPassword");
    expect(formField("ovh", "data.project_id")).toBe("ovhProject");
    expect(formField("ovh", "data.auth_url")).toBe("ovhSubsidiary");
    expect(formField("ovh", "data.subsidiary")).toBe("ovhSubsidiary");
  });
  it("OVHcloud subsidiaries match api/v1 OVHSubsidiaries (25 IDs)", () => {
    const ids = OVH_SUBSIDIARIES.map((s) => s.value).sort();
    expect(ids).toEqual(
      ["ASIA", "AU", "CA", "CZ", "DE", "ES", "EU", "FI", "FR", "GB", "IE", "IN", "IT", "LT", "MA", "NL", "PL", "PT", "QC", "SG", "SN", "TN", "US", "WE", "WS"].sort(),
    );
  });
  it("token and OVH secrets are password inputs and wiped by withoutSecrets", () => {
    const html = fields("hetzner", "h");
    expect(html.match(/<input[^>]*name="h-apiToken"[^>]*>/)?.[0]).toContain('type="password"');
    expect(html).toContain("Every location the provider offers is available");
    const ovh = fields("ovh", "o");
    expect(ovh.match(/<input[^>]*name="o-ovhPassword"[^>]*>/)?.[0]).toContain('autoComplete="new-password"');
    expect(ovh.match(/<input[^>]*name="o-ovhUser"[^>]*>/)?.[0]).toContain('type="text"');
    // The subsidiary is a searchable list, not free text.
    expect(ovh).toContain("OVHcloud subsidiary");
    expect(ovh).toMatch(/role="combobox"/);
    expect(ovh).not.toContain('name="o-ovhSubsidiary"');
    const w = withoutSecrets({ ...emptySecretForm(), apiToken: "t", ovhPassword: "p", ovhUser: "user-x" });
    expect(w.apiToken).toBe("");
    expect(w.ovhPassword).toBe("");
    expect(w.ovhUser).toBe("user-x");
    expect(secretFields("linode")).toEqual(["apiToken"]);
    expect(secretFields("ovh")).toEqual(["ovhPassword"]);
  });
});

describe("SecretFields", () => {
  it("renders secrets as password inputs without browser autocomplete", () => {
    const html = fields("aws", "t");
    const secret = html.match(/<input[^>]*name="t-awsSecret"[^>]*>/)?.[0] ?? "";
    expect(secret).toContain('type="password"');
    expect(secret).toContain('autoComplete="new-password"');
    const id = html.match(/<input[^>]*name="t-awsKeyId"[^>]*>/)?.[0] ?? "";
    expect(id).toContain('autoComplete="off"');
    expect(html).not.toMatch(/autoComplete="on"/);
  });

  it("asks GCP users to paste the key file", () => {
    const html = fields("gcp", "g");
    expect(html).toContain("<textarea");
    expect(html).toContain("Service account JSON key");
  });

  it("shows field errors", () => {
    const html = fields("azure", "z", { azureClient: "Application (client) ID GUID." });
    expect(html).toContain("Application (client) ID GUID.");
    expect(html).toContain('aria-invalid="true"');
  });
});

describe("AddCloudAccount", () => {
  const providers: CloudProviderInfo[] = [
    { schema: "eridian.cloud_provider/v1", provider: "aws", available: true, credential_refs: [] },
    { schema: "eridian.cloud_provider/v1", provider: "azure", available: true, credential_refs: ["azure-dev"] },
    { schema: "eridian.cloud_provider/v1", provider: "gcp", available: false, credential_refs: [] },
  ];
  it("starts at the provider step with the config path offered", () => {
    const html = renderToStaticMarkup(h(AddCloudAccount, { providers, accounts: [], onSaved: () => {}, onCancel: () => {}, onUseConfig: () => {} }));
    expect(html).toContain("Add cloud account");
    expect(html).toContain('aria-current="step"');
    expect(html).toContain("Which provider?");
    expect(html).toContain("Use credentials from controller configuration");
    // GCP is not in this build: disabled.
    expect(html.match(/<input[^>]*value="gcp"[^>]*>/)?.[0]).toContain('disabled=""');
    expect(html).toContain('autoComplete="off"');
  });
  it("offers only providers the controller lists, in registry order, with their facts", () => {
    const all: CloudProviderInfo[] = ["ovh", "aws", "hetzner", "fake", "linode", "gcp", "digitalocean", "azure", "vultr"].map((p) => ({
      schema: "eridian.cloud_provider/v1",
      provider: p,
      available: true,
      credential_refs: [],
      ...(p === "hetzner" ? { label: "Hetzner Cloud", region_word: "location", capabilities: { windows: false, host_key: "generated", currency: "EUR" } } : {}),
    }));
    const html = renderToStaticMarkup(h(AddCloudAccount, { providers: all, accounts: [], onSaved: () => {}, onCancel: () => {} }));
    const radios = (s: string) => [...s.matchAll(/<input[^>]*name="cloud-provider"[^>]*>/g)].map((m) => /value="([a-z]+)"/.exec(m[0])?.[1]);
    const order = radios(html);
    expect(order).toEqual(["aws", "azure", "gcp", "hetzner", "digitalocean", "vultr", "linode", "ovh"]);
    expect(html).toContain("Linux only \u00b7 bills in EUR");
    // Only two are listed: the other six are not offered at all.
    const two = renderToStaticMarkup(h(AddCloudAccount, { providers: all.filter((p) => p.provider === "aws" || p.provider === "vultr"), accounts: [], onSaved: () => {}, onCancel: () => {} }));
    expect(radios(two)).toEqual(["aws", "vultr"]);
    expect(two).not.toContain("Hetzner");
  });
});
