// Pure helpers of the API keys part of the Settings view (Task 45,
// ADR-0037). The scopes are those the services check (apps/rbac-service).
import type { ApiKey, KeyScope, ModelVersion } from "../api/client";
import { shortText } from "./time";

/** undefined in development (the server decides). */
export const canManageKeys = (role: string | undefined): boolean => role === undefined || role === "owner" || role === "admin";
export const canSeeKeys = (role: string | undefined): boolean => canManageKeys(role) || role === "ml_engineer";

export const ACCESS: { value: string; label: string; scopes: KeyScope[] }[] = [
  { value: "send", label: "Send data", scopes: ["ingest"] },
  { value: "read", label: "Read results", scopes: ["query:read"] },
  { value: "both", label: "Send data and read results", scopes: ["ingest", "query:read"] },
];

export const canSend = (scopes: readonly string[]): boolean => scopes.includes("ingest");

export function accessText(scopes: readonly string[]): string {
  const same = ACCESS.find((a) => a.scopes.length === scopes.length && a.scopes.every((s) => scopes.includes(s)));
  return same?.label ?? scopes.join(", ");
}

export function keyStatusText(k: ApiKey): string {
  if (k.status === "active") return "Active";
  return k.status === "rotating" && k.revoked_at ? `Works until ${shortText(k.revoked_at)}` : "Revoked";
}

const SAMPLE: Partial<Record<string, unknown>> = { number: 1, string: "text", boolean: true, "number-array": [1, 2] };

const sampleRow = (schema: Record<string, unknown>) => Object.fromEntries(Object.entries(schema).map(([name, type]) => [name, SAMPLE[String(type)] ?? "text"]));

const exampleRow = (v: ModelVersion | undefined) =>
  v ? { features: sampleRow(v.feature_schema), prediction: sampleRow(v.prediction_schema ?? {}) } : { features: { INPUT: 1 }, prediction: { OUTPUT: 1 } };

const LIBRARY = "git+https://github.com/Pranshu-Gupta-12/feature-drift-platform#subdirectory=sdks/python-sdk";

/** A sample value as Python writes it: JSON, but for True. */
const python = (value: unknown): string => (value === true ? "True" : JSON.stringify(value).replaceAll(",", ", "));
const pythonRow = (row: Record<string, unknown>) =>
  `{${Object.entries(row)
    .map(([name, value]) => `${JSON.stringify(name)}: ${python(value)}`)
    .join(", ")}}`;

/** The same prediction with the Python library (Task 46, ADR-0038), which reads the key itself. */
export function pythonExample(apiBase: string, v: ModelVersion | undefined): string {
  const row = exampleRow(v);
  return `# Installation: pip install "${LIBRARY}"
# The key is read from the environment variable FDDP_API_KEY.
from fddp import Client

client = Client(
    url=${JSON.stringify(apiBase.replace(/\/v1$/, ""))},
    model_id=${JSON.stringify(v?.model_id ?? "MODEL_ID")},
    version_id=${JSON.stringify(v?.id ?? "VERSION_ID")},
)
receipt = client.send(
    features=${pythonRow(row.features)},
    prediction=${pythonRow(row.prediction)},
)`;
}

/** One prediction of the selected version, sent with curl. The service takes one per request. */
export function sendExample(apiBase: string, v: ModelVersion | undefined): string {
  const row = exampleRow(v);
  // An apostrophe would end the quoted text.
  const json = (value: unknown) => JSON.stringify(value).replaceAll("'", "\\u0027");
  return `curl -X POST ${apiBase}/predictions \\
  -H "X-Api-Key: YOUR_API_KEY" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model_id": ${json(v?.model_id ?? "MODEL_ID")},
    "model_version_id": ${json(v?.id ?? "VERSION_ID")},
    "events": [{
      "features": ${json(row.features)},
      "prediction": ${json(row.prediction)}
    }]
  }'`;
}

export function keyErrorText(status: number): string {
  switch (status) {
    case 400:
      return "The request was not accepted.";
    case 403:
      return "Your role does not permit managing API keys.";
    case 404:
      return "The API key was not found.";
    case 409:
      return "This key has already been replaced or revoked.";
    default:
      return "The service could not be reached. Please try again.";
  }
}
