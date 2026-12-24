// Per-provider setup guides (v28; v49 registry). One module per provider
// (<provider id>.ts exporting `const <provider id>: ProviderGuide`), so an
// adapter card adds its guide by adding its file: every module here is
// picked up, nothing else is edited. A provider the controller offers
// without a guide module yet gets a short generic guide (guideFor).

import { providerMeta } from "../providers";
import type { ProviderGuide } from "./types";

export type { CopyBlock, ProviderGuide } from "./types";

const modules = import.meta.glob<Record<string, unknown>>(["./*.ts", "!./*.test.ts", "!./index.ts", "!./types.ts"], { eager: true });

function collect(): Record<string, ProviderGuide> {
  const out: Record<string, ProviderGuide> = {};
  for (const [path, mod] of Object.entries(modules)) {
    const id = path.replace(/^\.\//, "").replace(/\.ts$/, "");
    const g = mod[id] as ProviderGuide | undefined;
    if (g && Array.isArray(g.steps) && Array.isArray(g.permissions)) out[id] = g;
  }
  return out;
}

/** Guides by provider ID: aws, azure and gcp always, each budget provider once its module exists. */
export const GUIDES = collect() as Record<"aws" | "azure" | "gcp", ProviderGuide> & Partial<Record<string, ProviderGuide>>;

/** The provider's guide, or a generic one naming what to create (no permission list to check). */
export function guideFor(provider: string): ProviderGuide {
  const g = GUIDES[provider];
  if (g) return g;
  const m = providerMeta(provider);
  return {
    identity: m.identity,
    steps: [
      `In the ${m.name} console create ${m.identity} for Eridian, ideally in a project or account used only by Eridian.`,
      "Copy it and paste it on the next step; Test connection checks it before anything is saved.",
      ...(m.currency !== "USD" ? [`${m.name} bills in ${m.currency}: set its USD rate under Settings > Currency rates before provisioning.`] : []),
    ],
    permissions: [],
    copyBlocks: [],
    notes: m.linuxOnly ? [`Linux only: Eridian does not provision Windows servers on ${m.name}.`] : [],
  };
}
