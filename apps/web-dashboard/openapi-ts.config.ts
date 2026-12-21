import { defineConfig } from "@hey-api/openapi-ts";

// Generates the dashboard's typed API client from the single source of
// truth, packages/schema-contracts/openapi/openapi.yaml (EDD §25, §26).
// The output in src/api/generated/ is committed; CI regenerates it and
// fails on any difference.
export default defineConfig({
  input: "../../packages/schema-contracts/openapi/openapi.yaml",
  output: { path: "src/api/generated" },
  plugins: ["@hey-api/client-fetch", "@hey-api/typescript", "@hey-api/sdk"],
});
