import { describe, expect, it } from "vitest";
import type { ModelVersion } from "../api/client";
import { accessText, canManageKeys, canSeeKeys, keyErrorText, keyStatusText, sendExample } from "./keys";

// Task 45 (ADR-0037): the API keys part of the Settings view.

const VERSION: ModelVersion = {
  id: "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1",
  model_id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  version_label: "v1",
  feature_schema: { amount: "number", shop: "string", online: "boolean", vector: "number-array" },
  prediction_schema: { is_fraud: "boolean" },
};

describe("API keys", () => {
  it("owners and administrators manage keys, ML engineers see them, others neither", () => {
    expect(["owner", "admin", "ml_engineer", "viewer", "billing_admin"].map(canSeeKeys)).toEqual([true, true, true, false, false]);
    expect(["owner", "admin", "ml_engineer", "viewer", "billing_admin"].map(canManageKeys)).toEqual([true, true, false, false, false]);
  });

  it("says what a key may do, in any order", () => {
    expect(accessText(["ingest"])).toBe("Send data");
    expect(accessText(["query:read"])).toBe("Read results");
    expect(accessText(["query:read", "ingest"])).toBe("Send data and read results");
    expect(accessText(["other"])).toBe("other");
  });

  it("says whether a key works; a replaced one until when", () => {
    const key = { id: "k", scopes: ["ingest"], created_at: "2026-12-24T09:15:00Z" };
    expect(keyStatusText({ ...key, status: "active" })).toBe("Active");
    expect(keyStatusText({ ...key, status: "revoked", revoked_at: "2026-12-24T10:00:00Z" })).toBe("Revoked");
    expect(keyStatusText({ ...key, status: "rotating", revoked_at: "2026-12-25T09:15:00Z" })).toBe("Works until 25 Dec, 2:45 pm");
  });

  const body = (text: string) => JSON.parse(text.slice(text.indexOf("-d '") + 4, -1)) as unknown;

  it("the example sends one row of the selected version", () => {
    const text = sendExample("https://drift.example/v1", VERSION);
    expect(text.startsWith("curl -X POST https://drift.example/v1/predictions")).toBe(true);
    expect(text).toContain('-H "X-Api-Key: YOUR_API_KEY"');
    expect(body(text)).toEqual({
      model_id: VERSION.model_id,
      model_version_id: VERSION.id,
      events: [{ features: { amount: 1, shop: "text", online: true, vector: [1, 2] }, prediction: { is_fraud: true } }],
    });
  });

  it("without a version it names what to fill in", () => {
    expect(body(sendExample("https://drift.example/v1", undefined))).toEqual({
      model_id: "MODEL_ID",
      model_version_id: "VERSION_ID",
      events: [{ features: { INPUT: 1 }, prediction: { OUTPUT: 1 } }],
    });
  });

  it("an apostrophe in a name cannot end the quoted text", () => {
    const text = sendExample("https://drift.example/v1", { ...VERSION, feature_schema: { "shop's": "string" } });
    expect(text.match(/'/g)).toHaveLength(2);
    expect(body(text)).toMatchObject({ events: [{ features: { "shop's": "text" } }] });
  });

  it("explains a refusal", () => {
    expect(keyErrorText(403)).toBe("Your role does not permit managing API keys.");
    expect(keyErrorText(404)).toBe("The API key was not found.");
    expect(keyErrorText(409)).toBe("This key has already been replaced or revoked.");
    expect(keyErrorText(0)).toBe("The service could not be reached. Please try again.");
  });
});
