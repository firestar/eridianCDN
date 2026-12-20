import { createElement as h } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { AddCloudAccount, ReauthFields, SecretFields } from "./AddCloudAccount";
import { credentialKind, type CloudProviderInfo } from "./api";
import {
  AZURE_LOCATION,
  buildSecret,
  emptySecretForm,
  formField,
  gcpKeySummary,
  GUIDES,
  isSecretProvider,
  parsePlaces,
  SECRET_PROVIDERS,
  type SecretErrors,
  type SecretProvider,
} from "./credentials";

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
    const f = { ...emptySecretForm(), awsKeyId: " AKIAIOSFODNN7EXAMPLE ", awsSecret: AWS_SECRET, places: "us-east-1, eu-central-1" };
    expect(buildSecret("aws", f)).toEqual({
      errors: {},
      data: { access_key_id: "AKIAIOSFODNN7EXAMPLE", secret_access_key: AWS_SECRET, regions: ["us-east-1", "eu-central-1"] },
    });
    const bad = buildSecret("aws", { ...f, awsKeyId: "akia-lower", awsSecret: "short", places: "US East" });
    expect(bad.data).toBeUndefined();
    expect(Object.keys(bad.errors).sort()).toEqual(["awsKeyId", "awsSecret", "places"]);
    // Messages never echo what was typed.
    expect(JSON.stringify(bad.errors)).not.toContain("short");
  });

  it("AWS: temporary ASIA keys with a session token; regions must match the adapter's pattern", () => {
    const f = { ...emptySecretForm(), awsKeyId: "ASIAIOSFODNN7EXAMPLE", awsSecret: AWS_SECRET, awsSession: "FwoGZXIvYXdzEBYaDtoken" };
    expect(buildSecret("aws", f).data).toMatchObject({ access_key_id: "ASIAIOSFODNN7EXAMPLE", session_token: "FwoGZXIvYXdzEBYaDtoken" });
    // westeurope is a fine Azure location but not an AWS region.
    for (const p of ["westeurope", "us-central1-a", "us-east-10", "eu_central-1"]) {
      expect(buildSecret("aws", { ...f, places: p }).errors.places, p).toBeDefined();
    }
    for (const p of ["us-east-1", "ap-southeast-7", "us-gov-west-1", "mx-central-1"]) {
      expect(buildSecret("aws", { ...f, places: p }).errors.places, p).toBeUndefined();
    }
    expect(buildSecret("azure", { ...emptySecretForm(), places: "westeurope" }).errors.places).toBeUndefined();
    const html = fields("aws", "k");
    expect(html).toContain("ASIA");
    expect(html).toContain("AKIA");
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

  it("Azure (CS3): uppercase tenant domain lowercased, server's location pattern, Secret ID hint, SSH key", () => {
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
    // Azure location names never contain hyphens (adapter locationRe).
    for (const p of ["westeurope", "eastus2", "westeurope eastus2"]) expect(buildSecret("azure", { ...f, places: p }).errors.places, p).toBeUndefined();
    for (const p of ["west-europe", "us-east-1", "WestEurope", "x"]) expect(buildSecret("azure", { ...f, places: p }).errors.places, p).toBeDefined();
    expect(AZURE_LOCATION.source).toBe("^[a-z][a-z0-9]{2,39}$");
    // A GUID-shaped secret is the Secret ID, not the Value.
    expect(buildSecret("azure", { ...f, azureSecret: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" }).errors.azureSecret).toMatch(/Secret ID/);
    const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample you@host";
    expect(buildSecret("azure", { ...f, azureSshKey: key }).data).toMatchObject({ ssh_public_key: key });
    expect(buildSecret("azure", { ...f, azureSshKey: "not a key" }).errors.azureSshKey).toBeDefined();
    expect(buildSecret("azure", f).data).not.toHaveProperty("ssh_public_key");
    expect(formField("azure", "data.ssh_public_key")).toBe("azureSshKey");
    expect(formField("azure", "data.locations")).toBe("places");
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
    const ok = buildSecret("gcp", { ...emptySecretForm(), gcpKey: GCP_KEY, places: "us-central1-a" });
    expect(ok.data).toEqual({ service_account_key: GCP_KEY, zones: ["us-central1-a"] });
    expect(buildSecret("gcp", { ...emptySecretForm(), gcpKey: "{not json" }).errors.gcpKey).toMatch(/whole JSON key/);
    expect(buildSecret("gcp", { ...emptySecretForm(), gcpKey: '{"type":"authorized_user"}' }).errors.gcpKey).toMatch(/service account/);
    expect(gcpKeySummary(GCP_KEY)).toBe("eridian@eridian-demo.iam.gserviceaccount.com · project eridian-demo");
    expect(gcpKeySummary(GCP_KEY)).not.toContain("PRIVATE");
  });

  it("accepts only GCP zone names, not regions (CS4)", () => {
    const zones = (places: string) => buildSecret("gcp", { ...emptySecretForm(), gcpKey: GCP_KEY, places }).errors.places;
    expect(zones("us-central1-a europe-west4-b")).toBeUndefined();
    expect(zones("us-central1")).toMatch(/us-central1 is a region, not a zone/);
    expect(zones("us-central1-a, us-central1-ab")).toMatch(/zone names/);
    expect(zones("westeurope")).toMatch(/zone names/);
  });

  it("parses place lists", () => {
    expect(parsePlaces(" a-1,b-2  c-3 ,")).toEqual(["a-1", "b-2", "c-3"]);
  });

  it("maps server data fields to form fields per provider", () => {
    expect(formField("aws", "data.secret_access_key")).toBe("awsSecret");
    expect(formField("azure", "data.resource_group")).toBe("azureGroup");
    expect(formField("gcp", "data.zones")).toBe("places");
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
  it("covers every console provider with steps and permissions", () => {
    for (const p of SECRET_PROVIDERS) {
      expect(isSecretProvider(p)).toBe(true);
      expect(GUIDES[p].steps.length).toBeGreaterThan(2);
      expect(GUIDES[p].permissions.length).toBeGreaterThan(2);
    }
    expect(GUIDES.aws.permissions).toContain("ec2:RunInstances");
    expect(isSecretProvider("fake")).toBe(false);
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
});
