import { describe, expect, it } from "vitest";
import type { DriftTimeSeries } from "../api/client";
import { chartGeometry, seriesKey, seriesLabel } from "./series";

function series(values: number[], by: "stream" | "batch" = "stream"): DriftTimeSeries {
  return {
    model_version_id: "v",
    feature_name: "age",
    metric_type: "psi",
    computed_by: by,
    points: values.map((value, i) => ({
      window_start: new Date(Date.UTC(2026, 9, 7, 12, i * 5)).toISOString(),
      window_end: new Date(Date.UTC(2026, 9, 7, 12, i * 5 + 5)).toISOString(),
      value,
      sample_count: 10,
    })),
  };
}

function finite(g: ReturnType<typeof chartGeometry>): boolean {
  return g.points.every((p) => Number.isFinite(p.x) && Number.isFinite(p.y)) && !g.path.includes("NaN") && !g.path.includes("Infinity");
}

describe("chartGeometry", () => {
  it("W-19: a single point yields a marker and no path", () => {
    const g = chartGeometry(series([0.4]));
    expect(g.path).toBe("");
    expect(g.points).toHaveLength(1);
    expect(finite(g)).toBe(true);
  });

  it("W-20: a constant series yields a finite, flat path", () => {
    const g = chartGeometry(series([0.2, 0.2, 0.2]));
    expect(finite(g)).toBe(true);
    expect(new Set(g.points.map((p) => p.y)).size).toBe(1);
  });

  it("handles all-zero values", () => {
    expect(finite(chartGeometry(series([0, 0])))).toBe(true);
  });

  it("maps values into the drawing area", () => {
    const g = chartGeometry(series([0, 1, 0.5]));
    expect(g.path.startsWith("M")).toBe(true);
    expect(g.points[0]!.y).toBeGreaterThan(g.points[1]!.y);
    expect(g.minValue).toBe(0);
    expect(g.maxValue).toBe(1);
  });
});

describe("series identity", () => {
  it("distinguishes stream and batch series of the same feature and metric", () => {
    expect(seriesKey(series([1], "stream"))).not.toBe(seriesKey(series([1], "batch")));
    expect(seriesLabel(series([1], "batch"))).toBe("age · psi · batch");
  });
});
