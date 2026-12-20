// Per-provider setup guides (v28). One module per provider so provider
// work edits only its own file.

import { aws } from "./aws";
import { azure } from "./azure";
import { gcp } from "./gcp";
import type { ProviderGuide } from "./types";

export type { CopyBlock, ProviderGuide } from "./types";

export const GUIDES = { aws, azure, gcp } satisfies Record<"aws" | "azure" | "gcp", ProviderGuide>;
