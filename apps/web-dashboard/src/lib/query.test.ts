import { describe, expect, it } from "vitest";
import { buildDriftRequest, DEFAULT_WINDOW, initialFormState, WINDOW_PRESETS } from "./query";

describe("buildDriftRequest", () => {
  it("uses the 24h default window and no filters", () => {
    expect(DEFAULT_WINDOW).toBe("24h");
    const r = buildDriftRequest({ ...initialFormState, modelId: "m", versionId: "v" });
    expect(r).toEqual({ path: { id: "m", version_id: "v" }, query: { window: "24h" } });
  });

  it("offers exactly the 1h / 24h / 7d presets (7d is the maximum)", () => {
    expect([...WINDOW_PRESETS]).toEqual(["1h", "24h", "7d"]);
    for (const w of WINDOW_PRESETS) {
      expect(buildDriftRequest({ ...initialFormState, window: w }).query.window).toBe(w);
    }
  });

  it("passes feature names exactly (one per line, blank lines dropped, no trimming)", () => {
    const r = buildDriftRequest({ ...initialFormState, features: "age\n\n country \na&b\n" });
    expect(r.query.feature_name).toEqual(["age", " country ", "a&b"]);
  });

  it("passes selected metric types", () => {
    const r = buildDriftRequest({ ...initialFormState, metrics: ["psi", "ks"] });
    expect(r.query.metric_type).toEqual(["psi", "ks"]);
  });
});
