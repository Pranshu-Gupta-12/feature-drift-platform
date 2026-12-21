// @vitest-environment node
//
// W-17: the committed generated client is exactly what the pinned
// generator produces from packages/schema-contracts/openapi/openapi.yaml,
// and generation is deterministic. CI additionally runs
// `npm run generate:api && git diff --exit-code src/api/generated`.
import { createClient } from "@hey-api/openapi-ts";
import { mkdtempSync, readdirSync, readFileSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, relative } from "node:path";
import { afterAll, describe, expect, it } from "vitest";
import config from "../../openapi-ts.config";

const ROOT = join(__dirname, "..", "..");
const COMMITTED = join(ROOT, "src", "api", "generated");

function tree(dir: string): Map<string, string> {
  const out = new Map<string, string>();
  const walk = (d: string) => {
    for (const name of readdirSync(d)) {
      const p = join(d, name);
      if (statSync(p).isDirectory()) walk(p);
      else out.set(relative(dir, p), readFileSync(p, "utf8"));
    }
  };
  walk(dir);
  return out;
}

const tmp: string[] = [];
afterAll(() => tmp.forEach((d) => rmSync(d, { recursive: true, force: true })));

async function generate(): Promise<Map<string, string>> {
  const out = mkdtempSync(join(tmpdir(), "fddp-gen-"));
  tmp.push(out);
  // defineConfig() returns a Promise of the user config.
  const cfg = (await config) as unknown as Record<string, unknown>;
  await createClient({
    ...cfg,
    input: join(ROOT, String(cfg.input)),
    output: { path: out },
    logs: { level: "silent" },
  } as Parameters<typeof createClient>[0]);
  return tree(out);
}

describe("generated client", () => {
  it("is deterministic and identical to the committed output", async () => {
    const a = await generate();
    const b = await generate();
    expect([...a.keys()].sort()).toEqual([...b.keys()].sort());
    for (const [k, v] of a) expect(b.get(k), k).toBe(v);
    const committed = tree(COMMITTED);
    expect([...committed.keys()].sort()).toEqual([...a.keys()].sort());
    for (const [k, v] of a) expect(committed.get(k), `committed ${k} is stale`).toBe(v);
  }, 60_000);
});
