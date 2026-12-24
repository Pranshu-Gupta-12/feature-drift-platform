import { describe, expect, it } from "vitest";
import type { BaselineSummary, ModelVersion } from "../api/client";
import { currentBaseline, fileColumns, versionDraft, versionProblem, type Output } from "./models";

const input = { name: "age", type: "number" } as const;
const output = (over: Partial<Output> = {}): Output => ({ name: "approved", type: "boolean", scored: true, ...over });

describe("models: a version's columns", () => {
  it("says what is missing", () => {
    expect(versionProblem("", [input], [output()])).toBe("Enter a version name.");
    expect(versionProblem("v1", [{ name: " ", type: "number" }], [output()])).toBe("Enter a name for every input.");
    expect(versionProblem("v1", [input], [])).toBe("Enter a name for every output.");
    expect(versionProblem("v1", [input, { name: " age ", type: "string" }], [output()])).toBe("Each input must have a unique name.");
    expect(versionProblem("v1", [input], Array.from({ length: 17 }, (_, i) => output({ name: `o${i}` })))).toBe("Accuracy can be measured for a maximum of 16 outputs.");
    expect(versionProblem("v1", [input], [output()])).toBeNull();
  });

  it("scores each output by its type, and only those asked for", () => {
    expect(
      versionDraft(" v1 ", [input], [output(), output({ name: "price", type: "number" }), output({ name: "kind", type: "string" }), output({ name: "vec", type: "number-array" }), output({ name: "skip", scored: false })]),
    ).toEqual({
      version_label: "v1",
      feature_schema: { age: "number" },
      prediction_schema: { approved: "boolean", price: "number", kind: "string", vec: "number-array", skip: "boolean" },
      performance_spec: {
        targets: [
          { label: "approved", task: "binary" },
          { label: "price", task: "regression" },
          { label: "kind", task: "multiclass" },
        ],
      },
    });
    expect(versionDraft("v1", [input], [output({ scored: false })])).not.toHaveProperty("performance_spec");
  });

  it("the file's header line is the one the ingestion service expects, quoted where CSV needs it", () => {
    const v = { id: "x", version_label: "v1", feature_schema: { age: "number", 'a "b", c': "string" }, prediction_schema: { ok: "boolean" } } as ModelVersion;
    expect(fileColumns(v)).toEqual({ required: 'features.age,"features.a ""b"", c",prediction.ok', answers: "ground_truth.ok" });
    expect(fileColumns({ ...v, prediction_schema: undefined }).answers).toBe("");
  });

  it("compares with the newest baseline that is ready", () => {
    const b = (id: string, stats_status: string) => ({ id, stats_status }) as BaselineSummary;
    expect(currentBaseline([b("1", "pending"), b("2", "ready"), b("3", "ready")])?.id).toBe("2");
    expect(currentBaseline([b("1", "failed")])).toBeUndefined();
  });
});
