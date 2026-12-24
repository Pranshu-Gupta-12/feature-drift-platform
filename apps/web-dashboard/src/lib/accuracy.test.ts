import { describe, expect, it } from "vitest";
import type { DriftTimeSeries } from "../api/client";
import { accuracyMeasures, accuracyNote, accuracyQuery, initialAccuracyForm, metricText, RANGES, sortSeries, type TargetKind } from "./accuracy";
import { chartGeometry } from "./series";

const s = (feature: string, metric: string, values = [0.9]): DriftTimeSeries =>
  ({
    model_version_id: "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1",
    feature_name: feature,
    metric_type: metric,
    computed_by: "batch",
    points: values.map((value, i) => ({
      window_start: new Date(Date.UTC(2026, 10, 1 + i)).toISOString(),
      window_end: new Date(Date.UTC(2026, 10, 2 + i)).toISOString(),
      value,
      sample_count: 50,
    })),
  }) as DriftTimeSeries;

describe("Task 39D: accuracy helpers", () => {
  it("asks for daily results, at most eight metrics, within 90 days", () => {
    expect([...RANGES]).toEqual([7, 30, 90]);
    expect(accuracyQuery(initialAccuracyForm)).toEqual({
      resolution: "1d",
      window: "30d",
      metric_type: ["accuracy", "f1", "macro_f1", "auc", "brier", "ece", "label_count"],
    });
    expect(accuracyQuery({ days: 90, kind: "number", changes: false }).metric_type).toEqual(["mae", "rmse", "bias", "label_count"]);
    expect(accuracyQuery({ days: 7, kind: "number", changes: true }).metric_type).toEqual(["cusum_mae", "cusum_rmse"]);
    for (const kind of ["category", "number"] as TargetKind[])
      for (const changes of [false, true]) {
        const m = accuracyQuery({ days: 30, kind, changes }).metric_type!;
        expect(m.length).toBeLessThanOrEqual(8);
        for (const name of m) expect(metricText(name).name, name).not.toContain(name);
      }
  });

  it("an unknown metric keeps its own name", () => {
    expect(metricText("something_new")).toEqual({ name: "something_new", help: "" });
  });

  it("orders by label, then by the metrics' order, and leaves its input alone", () => {
    const input = [s("b", "auc"), s("a", "label_count"), s("a", "accuracy")];
    expect(sortSeries(input, initialAccuracyForm).map((x) => `${x.feature_name} ${x.metric_type}`)).toEqual(["a accuracy", "a label_count", "b auc"]);
    expect(input[0]!.feature_name).toBe("b");
  });

  it("explains an empty answer and one with only label counts", () => {
    expect(accuracyNote([], initialAccuracyForm)).toContain("at least 30 predictions a day");
    expect(accuracyNote([], { ...initialAccuracyForm, changes: true })).toContain("14 days");
    expect(accuracyNote([s("a", "label_count")], initialAccuracyForm)).toContain("at least 30");
    expect(accuracyNote([s("a", "accuracy")], initialAccuracyForm)).toBeNull();
  });

  it("asks only for the chosen measures; none, or none that fit, means all", () => {
    expect(accuracyQuery({ ...initialAccuracyForm, measures: ["auc", "f1"] }).metric_type).toEqual(["f1", "auc"]);
    expect(accuracyQuery({ ...initialAccuracyForm, measures: [] }).metric_type).toEqual(accuracyMeasures(initialAccuracyForm));
    expect(accuracyQuery({ days: 30, kind: "number", changes: false, measures: ["auc"] }).metric_type).toEqual(["mae", "rmse", "bias", "label_count"]);
  });

  it("label counts alone are only explained when more was asked for", () => {
    expect(accuracyNote([s("a", "label_count")], { ...initialAccuracyForm, measures: ["label_count"] })).toBeNull();
    expect(accuracyNote([s("a", "label_count")], { ...initialAccuracyForm, measures: ["label_count", "auc"] })).toContain("at least 30");
  });

  it("a marked value is always inside the chart and does not change the peak", () => {
    const g = chartGeometry(s("a", "cusum_accuracy", [0, 1, 2]), 640, 180, { mark: 5 });
    expect(g.markY).toBeGreaterThanOrEqual(0);
    expect(g.markY!).toBeLessThan(g.points[2]!.y);
    expect([g.minValue, g.maxValue]).toEqual([0, 2]);
    expect(chartGeometry(s("a", "accuracy", [1, 2]), 640, 180).markY).toBeUndefined();
  });
});
