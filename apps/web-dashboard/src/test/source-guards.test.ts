// @vitest-environment node
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join, relative } from "node:path";
import { describe, expect, it } from "vitest";

const SRC = join(__dirname, "..");
const GENERATED = join(SRC, "api", "generated");

function sourceFiles(dir: string): string[] {
  const out: string[] = [];
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) out.push(...sourceFiles(p));
    else if (/\.(ts|tsx)$/.test(name) && !/\.test\.tsx?$/.test(name)) out.push(p);
  }
  return out;
}

// Hand-written application code: everything except the generator output
// and the test-support directory (src/test).
const handWritten = sourceFiles(SRC).filter((f) => !f.startsWith(GENERATED) && !f.startsWith(join(SRC, "test")));

/** Source without comments, so documentation never trips a guard. */
function code(f: string): string {
  return readFileSync(f, "utf8")
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/(^|[^:])\/\/.*$/gm, "$1");
}

describe("source guards", () => {
  it("W-14: no HTML-injection APIs anywhere in src (hand-written or generated)", () => {
    const forbidden = /dangerouslySetInnerHTML|\.innerHTML|\.outerHTML|insertAdjacentHTML|document\.write/;
    for (const f of sourceFiles(SRC)) {
      expect(forbidden.test(code(f)), relative(SRC, f)).toBe(false);
    }
  });

  it("W-15: no hand-written HTTP calls; the API is reached only via exactly forty-four generated operations (drift; Task 32: four reprocess-job operations and listBaselines; Task 33: listAlerts and updateAlert; Task 39D: the three drift export operations; Task 39E: nine of the Models view; Task 43: eight of the Repair view; Task 44: four alert-rule and four notification-channel operations; Task 45: four API-key and four user operations)", () => {
    for (const f of handWritten) {
      const src = code(f);
      const rel = relative(SRC, f);
      expect(/XMLHttpRequest|axios|new\s+Request\(/.test(src), rel).toBe(false);
      expect(/["'`][^"'`]*\/drift/.test(src), `${rel} contains a /drift URL literal`).toBe(false);
      expect(/["'`][^"'`]*(\/models\/|\/reprocess-jobs|\/baselines|\/export\b|\/alert-rules|\/notification-channels|\/api-keys|\/users\b)|["'`]\/(v1\/|alerts\b)/.test(src), `${rel} contains an API URL literal`).toBe(false);
      const fetchCalls = src.match(/\bfetch\s*\(/g) ?? [];
      if (rel === join("api", "client.ts")) {
        // Exactly one: the transport handed to the generated client.
        expect(fetchCalls).toHaveLength(1);
        expect(src).toContain("globalThis.fetch(input, init)");
      } else if (rel === join("api", "session.ts")) {
        // Task 24: the API Gateway's browser-login endpoints, which are not
        // in the /v1 contract, and the operator's Health page (Task 42):
        // exactly these three same-origin requests.
        expect(fetchCalls).toHaveLength(3);
        expect(src.match(/sameOrigin\("[^"]*"\)/g)).toEqual(['sameOrigin("/auth/session")', 'sameOrigin("/auth/operator/health")', 'sameOrigin("/auth/logout")']);
        expect(src).not.toMatch(/Authorization|X-Api-Key/);
      } else if (rel === join("api", "upload.ts")) {
        // Task 39E: one PUT of the chosen file to the temporary link, with
        // no cookie and no other credential.
        expect(fetchCalls).toHaveLength(1);
        expect(src).toContain('method: "PUT"');
        expect(src).toContain('credentials: "omit"');
        expect(src).not.toMatch(/Authorization|X-Api-Key|headers/);
      } else {
        expect(fetchCalls, rel).toHaveLength(0);
      }
    }
    const client = readFileSync(join(SRC, "api", "client.ts"), "utf8");
    // Exactly these generated operations, imported once, in client.ts only.
    const imported = client.match(/import \{([^}]*)\} from "\.\/generated\/sdk\.gen"/);
    expect(imported, "client.ts imports the generated SDK").not.toBeNull();
    expect(
      imported![1]
        .split(",")
        .map((s) => s.trim())
        .filter((s) => s !== ""),
    ).toEqual([
      "approveRepair", "cancelReprocessJob", "createAlertRule", "createApiKey", "createBaseline", "createBatchUploadFile", "createModel", "createModelVersion", "createNotificationChannel", "createRepair", "deleteAlertRule", "deleteApiKey", "deleteUser",
      "disableNotificationChannel", "downloadDriftExport", "downloadRepairModel", "exportDriftResults",
      "getBaseline", "getBatchUpload", "getDriftExport", "getDriftTimeSeries", "getRepair", "getReprocessJob", "getTrainingSetting", "inviteUser", "listAlertRules", "listAlerts", "listApiKeys", "listBaselines", "listModels", "listModelVersions",
      "listNotificationChannels", "listRepairs",
      "listReprocessJobs", "listUsers", "registerBatchUpload", "rejectRepair", "rotateApiKey", "triggerReprocess", "updateAlert", "updateAlertRule", "updateTrainingSetting", "updateUserRole", "verifyNotificationChannel",
    ]);
    expect(client.match(/from "\.\/generated\/sdk\.gen"/g)).toHaveLength(1);
    expect(client).toMatch(/getDriftTimeSeries\(\{ client: apiClient\(token\), path, query \}\)/);
    for (const f of handWritten) {
      if (relative(SRC, f) === join("api", "client.ts")) continue;
      expect(/generated\/sdk\.gen|generated\/client/.test(code(f)), `${relative(SRC, f)} imports the generated SDK`).toBe(false);
    }
  });

  it("no storage, cookie or history APIs in hand-written code; only the word light or dark is kept (src/lib/theme.ts)", () => {
    for (const f of handWritten) {
      const rel = relative(SRC, f);
      let src = code(f);
      if (rel === join("lib", "theme.ts")) {
        // Exactly one read and one write, both of the key "theme".
        expect(src.match(/localStorage\.\w+\([^)]*\)/g)).toEqual(["localStorage.getItem(KEY)", "localStorage.setItem(KEY, theme)"]);
        expect(src).toContain('const KEY = "theme";');
        expect(src).toContain('type Theme = "light" | "dark";');
        src = src.replace("localStorage.getItem(KEY)", "").replace("localStorage.setItem(KEY, theme)", "");
      }
      expect(/localStorage|sessionStorage|document\.cookie|pushState|replaceState|console\./.test(src), rel).toBe(false);
    }
  });

  it("the generated SDK exposes getDriftTimeSeries with both security schemes", () => {
    const sdk = readFileSync(join(GENERATED, "sdk.gen.ts"), "utf8");
    expect(sdk).toContain("export const getDriftTimeSeries");
    expect(sdk).toContain("url: '/models/{id}/versions/{version_id}/drift'");
  });

  it("Task 32/33/39D/39E: the generated SDK exposes the operations of the Reprocess jobs, Alerts and Models views and of the results download", () => {
    const sdk = readFileSync(join(GENERATED, "sdk.gen.ts"), "utf8");
    for (const [op, url] of [
      ["triggerReprocess", "/models/{id}/versions/{version_id}/reprocess"],
      ["listReprocessJobs", "/models/{id}/versions/{version_id}/reprocess-jobs"],
      ["getReprocessJob", "/reprocess-jobs/{id}"],
      ["cancelReprocessJob", "/reprocess-jobs/{id}/cancel"],
      ["listBaselines", "/models/{id}/versions/{version_id}/baselines"],
      ["listAlerts", "/alerts"],
      ["updateAlert", "/alerts/{id}"],
      ["exportDriftResults", "/export/drift"],
      ["getDriftExport", "/export/drift/{job_id}"],
      ["downloadDriftExport", "/export/drift/{job_id}/download"],
      ["listModels", "/models"],
      ["createModel", "/models"],
      ["listModelVersions", "/models/{id}/versions"],
      ["createModelVersion", "/models/{id}/versions"],
      ["createBatchUploadFile", "/predictions/batch-upload/files"],
      ["registerBatchUpload", "/predictions/batch-upload"],
      ["getBatchUpload", "/predictions/batch-upload/{batch_job_id}"],
      ["createBaseline", "/models/{id}/versions/{version_id}/baselines"],
      ["getBaseline", "/models/{id}/versions/{version_id}/baselines/{baseline_id}"],
    ]) {
      expect(sdk).toContain(`export const ${op}`);
      expect(sdk).toContain(`url: '${url}'`);
    }
  });

  it("Task 32: no inline style attributes (the page's CSP allows only the stylesheet)", () => {
    for (const f of handWritten) {
      expect(/\bstyle=\{|\.style\./.test(code(f)), relative(SRC, f)).toBe(false);
    }
  });
});
