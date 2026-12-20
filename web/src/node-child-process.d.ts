// The one Node API a unit test uses (guides/copyblocks.test.ts runs
// `bash -n` on the setup guides' shell scripts). The console has no
// @types/node dependency; vitest runs tests in Node, where this exists.
declare module "node:child_process" {
  export function spawnSync(
    command: string,
    args?: readonly string[],
    options?: { input?: string; encoding?: "utf8" },
  ): { status: number | null; stdout: string; stderr: string; error?: Error };
}
