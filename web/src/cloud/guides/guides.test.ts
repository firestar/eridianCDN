// Drift and content checks for the per-provider setup guides (v28). The
// fixture is generated from the Go adapters (internal/cloud
// TestGuidePermissionsFixture), so a permission added to an adapter fails
// here until its guide lists it and a copy block grants it.

import { createElement as h } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { CheckResult, CopyBlockView, ReadinessList } from "../AddCloudAccount";
import type { CloudReadiness } from "../api";
import { AZURE_GROUP_PERMISSIONS, AZURE_SUBSCRIPTION_PERMISSIONS } from "./azure";
import fixture from "./permissions.json";
import { GUIDES } from "./index";

const providers = ["aws", "azure", "gcp"] as const;
describe("guide registry (v49)", () => {
  it("every guide module has the adapter's generated permissions", () => {
    // A budget provider's guide (B1-B5) joins GUIDES by adding its module;
    // its adapter's permissions must then be in permissions.json too.
    for (const p of Object.keys(GUIDES)) expect(Object.keys(fixture.providers), p).toContain(p);
    for (const p of Object.keys(fixture.providers)) {
      const g = GUIDES[p];
      const want = (fixture.providers as Record<string, { permissions: string[]; optional?: string[] }>)[p]!;
      expect(g, p).toBeDefined();
      expect(g!.permissions).toEqual(want.permissions);
      expect((g!.optionalPermissions ?? []).map((o) => o.permission), p).toEqual(want.optional ?? []);
    }
  });
  it("lists every budget provider (B1-B5)", () => {
    for (const p of ["hetzner", "digitalocean", "vultr", "linode", "ovh"]) expect(Object.keys(fixture.providers)).toContain(p);
  });
});

describe("guide permissions match the adapters", () => {
  for (const p of providers) {
    it(`${p}: list equals the adapter's RequiredPermissions`, () => {
      expect(GUIDES[p].permissions).toEqual(fixture.providers[p].permissions);
    });
    it(`${p}: full names only, no abbreviations or wildcards`, () => {
      for (const perm of GUIDES[p].permissions) {
        expect(perm).not.toMatch(/[|*,\s]/);
      }
    });
    it(`${p}: every permission is granted by a copy block`, () => {
      const text = GUIDES[p].copyBlocks.map((b) => b.text).join("\n");
      for (const perm of GUIDES[p].permissions) expect(text).toContain(perm);
    });
    it(`${p}: steps name every copy block shown`, () => {
      const steps = GUIDES[p].steps.join("\n");
      for (const b of GUIDES[p].copyBlocks) expect(steps).toContain(`"${b.label}"`);
    });
  }
  it("optional permissions equal the adapters' (aws: nameserver servers)", () => {
    for (const p of providers) {
      const want = (fixture.providers[p] as { optional?: string[] }).optional ?? [];
      expect((GUIDES[p].optionalPermissions ?? []).map((o) => o.permission)).toEqual(want);
      for (const o of GUIDES[p].optionalPermissions ?? []) {
        expect(GUIDES[p].permissions).not.toContain(o.permission);
        expect(o.neededFor).not.toBe("");
      }
    }
    expect(GUIDES.aws.optionalPermissions).toEqual([
      { permission: "ec2:ModifyNetworkInterfaceAttribute", neededFor: "needed for nameserver servers" },
    ]);
  });
  it("gcp: APIs to enable equal the adapter's RequiredServices", () => {
    expect(GUIDES.gcp.services).toEqual(fixture.providers.gcp.services);
    const script = GUIDES.gcp.copyBlocks.find((b) => b.id === "gcp-cli")!.text;
    for (const s of fixture.providers.gcp.services) expect(script).toContain(s);
  });
});

describe("copy blocks are valid documents", () => {
  it("aws: the IAM policy is JSON allowing exactly the permissions", () => {
    const doc = JSON.parse(GUIDES.aws.copyBlocks.find((b) => b.id === "aws-policy")!.text);
    expect(doc.Version).toBe("2012-10-17");
    expect(doc.Statement[0].Effect).toBe("Allow");
    expect(doc.Statement[0].Action).toEqual(GUIDES.aws.permissions);
    // Optional permissions in their own, removable statement.
    expect(doc.Statement).toHaveLength(2);
    expect(doc.Statement[1]).toEqual({
      Sid: "EridianNameserver",
      Effect: "Allow",
      Action: ["ec2:ModifyNetworkInterfaceAttribute"],
      Resource: "*",
    });
  });
  it("azure: two role JSONs partition the permissions by scope", () => {
    const group = JSON.parse(GUIDES.azure.copyBlocks.find((b) => b.id === "azure-role-group")!.text);
    const sub = JSON.parse(GUIDES.azure.copyBlocks.find((b) => b.id === "azure-role-subscription")!.text);
    expect(group.Actions).toEqual(AZURE_GROUP_PERMISSIONS);
    expect(sub.Actions).toEqual(AZURE_SUBSCRIPTION_PERMISSIONS);
    expect([...group.Actions, ...sub.Actions]).toEqual(GUIDES.azure.permissions);
    expect(group.AssignableScopes[0]).toContain("/resourceGroups/");
    expect(sub.AssignableScopes[0]).not.toContain("/resourceGroups/");
    // The CLI script writes the same roles.
    const script = GUIDES.azure.copyBlocks.find((b) => b.id === "azure-cli")!.text;
    for (const a of GUIDES.azure.permissions) expect(script).toContain(a);
  });
  it("gcp: the role YAML includes exactly the permissions", () => {
    const yaml = GUIDES.gcp.copyBlocks.find((b) => b.id === "gcp-role")!.text;
    const included = yaml
      .split("\n")
      .filter((l) => l.startsWith("- "))
      .map((l) => l.slice(2));
    expect(included).toEqual(GUIDES.gcp.permissions);
    expect(yaml).toContain("includedPermissions:");
  });
});

describe("gcp guide content (CS4)", () => {
  const all = [...GUIDES.gcp.steps, ...GUIDES.gcp.notes, ...GUIDES.gcp.copyBlocks.map((b) => b.text)].join("\n");
  it("leads with the custom role and gcloud, without Network User", () => {
    expect(GUIDES.gcp.steps[0]).toContain('"gcloud script"');
    expect(GUIDES.gcp.steps[0]).toContain('"Custom role (YAML)"');
    expect(all).not.toMatch(/Network User|Instance Admin/);
  });
  it("links billing before enabling Compute Engine", () => {
    const script = GUIDES.gcp.copyBlocks.find((b) => b.id === "gcp-cli")!.text;
    expect(script.indexOf("gcloud billing projects link")).toBeGreaterThan(0);
    expect(script.indexOf("gcloud billing projects link")).toBeLessThan(script.indexOf("gcloud services enable"));
  });
  it("explains the key-creation org policy and its exception", () => {
    const ex = GUIDES.gcp.copyBlocks.find((b) => b.id === "gcp-key-policy")!.text;
    expect(ex).toContain("iam.disableServiceAccountKeyCreation");
    expect(ex).toContain("gcloud org-policies set-policy");
    expect(ex).toContain("enforce: false");
  });
  it("covers project overrides, the managed firewall and the controller's own access (PD2)", () => {
    expect(all).toMatch(/both projects/);
    for (const p of ["7401", "7402", "7403", "eridian-node", "eridian-control", "7405", "egress address", "serial port 1"]) expect(all).toContain(p);
    expect(all).not.toMatch(/Cloud NAT|callback/i);
  });
  it("names full permissions, never a|b|c shorthands", () => {
    expect(all).not.toMatch(/compute\.[a-zA-Z]+\.[a-zA-Z]+\|/);
    expect(all).not.toMatch(/\{[a-z]+,[a-z]+\}/);
  });
});

describe("guide UI pieces", () => {
  it("renders a copy block with a named copy button and focusable text", () => {
    const block = GUIDES.aws.copyBlocks[0]!;
    const html = renderToStaticMarkup(h(CopyBlockView, { block }));
    expect(html).toContain('aria-label="Copy IAM policy"');
    expect(html).toMatch(/<button type="button"/);
    expect(html).toMatch(/tabindex="0"/i);
    expect(html).toContain("ec2:RunInstances");
    expect(html).toContain("eridian-provisioner.json");
  });

  it("renders readiness checks with how-to-fix text", () => {
    const r: CloudReadiness = {
      schema: "eridian.cloud_readiness/v1",
      ready: false,
      egress: { addresses: [], source: "none" },
      control_port: 7405,
      packages: [],
      checks: [
        { id: "egress", status: "blocking", title: "The controller's egress address is unknown", fix: "Set the egress addresses in Settings > Cloud provisioning", setting_key: "cloud.egress_addresses", doc: "docs/operator-guide.md#x" },
        { id: "firewall", status: "ok", title: "Managed firewall: the controller dials in on 7405, nothing dials the controller" },
      ],
    };
    const html = renderToStaticMarkup(h(ReadinessList, { readiness: r }));
    expect(html).toContain("Blocking: ");
    expect(html).toContain("How to fix:");
    expect(html).toContain("Settings &gt; Cloud provisioning");
    expect(html).toContain("7405");
    expect(renderToStaticMarkup(h(ReadinessList, { readiness: r, only: ["blocking"] }))).not.toContain("7405");
  });

  it("check failure after authentication says what was reached and lists missing permissions once", () => {
    const html = renderToStaticMarkup(
      h(CheckResult, {
        chk: {
          schema: "eridian.credential_check/v1",
          checked_at: "2026-12-20T00:00:00Z",
          ok: false,
          account: "eridian-demo",
          missing: ["compute.instances.create", "service:compute.googleapis.com"],
          error: "the credentials reach eridian-demo but lack 2 required permission(s)",
          help: [{ item: "service:compute.googleapis.com", text: "Enable the compute.googleapis.com API", url: "https://console.cloud.google.com/apis/library/compute.googleapis.com" }],
        },
      }),
    );
    expect(html).toContain("Reached <code>eridian-demo</code>; missing permissions:");
    expect(html).not.toContain("Connection failed");
    expect(html.split("compute.instances.create").length).toBe(2);
    expect(html).toContain('href="https://console.cloud.google.com/apis/library/compute.googleapis.com"');
  });
  it("a passed check shows the AWS account reached and lists unverified permissions as not verified", () => {
    const html = renderToStaticMarkup(
      h(CheckResult, {
        chk: { schema: "eridian.credential_check/v1", checked_at: "", ok: true, account: "123456789012", unverified: ["ec2:RunInstances", "ec2:CreateTags"] },
      }),
    );
    expect(html).toContain("reaches <code>123456789012</code>");
    expect(html).toContain("Not verified");
    expect(html).toContain("<code>ec2:CreateTags</code>");
    expect(renderToStaticMarkup(h(CheckResult, { chk: { schema: "s", checked_at: "", ok: true, account: "123456789012" } }))).not.toContain("Not verified");
  });

  it("aws guide: managed security groups, pricing in us-east-1, KMS, Marketplace, no sts permission", () => {
    const text = [...GUIDES.aws.steps, ...GUIDES.aws.notes].join("\n");
    for (const s of ["eridian-nodes-agent", "7401", "7402", "7403", "us-east-1", "KMS", "Marketplace", "sts:GetCallerIdentity", "ec2:CreateAction"]) {
      expect(text).toContain(s);
    }
    expect(GUIDES.aws.permissions).not.toContain("sts:GetCallerIdentity");
  });


  it("check failure without authentication says the connection failed", () => {
    const html = renderToStaticMarkup(
      h(CheckResult, { chk: { schema: "s", checked_at: "", ok: false, error: "the provider rejected the credentials", error_code: "permission_denied" } }),
    );
    expect(html).toContain("Connection failed");
  });
});
