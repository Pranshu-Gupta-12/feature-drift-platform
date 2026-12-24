import { describe, expect, it } from "vitest";
import type { DriftTimeSeries } from "../api/client";
import { chartGeometry, metricScale, nearestPoint, seriesKey, seriesLabel, sharedScales } from "./series";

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

describe("chart axes", () => {
  const labels = (g: ReturnType<typeof chartGeometry>) => g.valueTicks.map((t) => t.label);
  const times = (g: ReturnType<typeof chartGeometry>) => g.timeTicks.map((t) => t.label);

  it("round values, from 0 for drift; small values stay small", () => {
    expect(labels(chartGeometry(series([0.04, 0.93]), 640, 200, metricScale("psi")))).toEqual(["0", "0.25", "0.50", "0.75", "1.00"]);
    const noise = chartGeometry(series([0.01, 0.02]), 640, 200, metricScale("psi"));
    expect(Number(labels(noise).at(-1))).toBeGreaterThanOrEqual(0.25);
    const { top, bottom } = noise.plot;
    for (const p of noise.points) expect(bottom - p.y).toBeLessThan((bottom - top) / 10);
    expect(labels(chartGeometry(series([12, 5200]), 640, 200, metricScale("chi_squared"))).at(-1)).toBe("6K");
  });

  it("accuracy near 1 keeps 1 as its top; bias always shows 0", () => {
    expect(labels(chartGeometry(series([0.97, 0.99]), 640, 200, metricScale("accuracy"))).at(-1)).toBe("1.00");
    const bias = chartGeometry(series([2, 3]), 640, 200, metricScale("bias"));
    expect(labels(bias)[0]).toBe("0");
    expect(bias.markY).toBe(bias.plot.bottom);
  });

  it("the area under the line is filled only down to 0", () => {
    expect(chartGeometry(series([0.1, 0.2]), 640, 200, metricScale("psi")).area).not.toBe("");
    expect(chartGeometry(series([0.8, 0.9]), 640, 200, metricScale("accuracy")).area).toBe("");
  });

  it("every value and tick lies inside the drawing area", () => {
    for (const metric of ["psi", "chi_squared", "accuracy", "bias", "rmse", "cusum_mae", "label_count"])
      for (const values of [[0], [0, 0], [0.2, 0.2], [-3, 4], [1e-7, 3e-7], [5, 123456]]) {
        const g = chartGeometry(series(values), 640, 200, metricScale(metric));
        for (const y of [...g.points.map((p) => p.y), ...g.valueTicks.map((t) => t.at)]) {
          expect(y, `${metric} ${values}`).toBeGreaterThanOrEqual(g.plot.top - 0.01);
          expect(y, `${metric} ${values}`).toBeLessThanOrEqual(g.plot.bottom + 0.01);
        }
        expect(new Set(labels(g)).size, `${metric} ${values}`).toBe(labels(g).length);
      }
  });

  it("round times (IST); a day's name at midnight; fewer on a narrow chart", () => {
    const day = series(Array.from({ length: 288 }, () => 0.1)); // from 12:00 UTC, 17:30 IST, on 7 October
    expect(times(chartGeometry(day, 640))).toEqual(["6:00 pm", "8 Oct", "6:00 am", "12:00 pm"]);
    expect(chartGeometry(day, 300).timeTicks.length).toBeLessThanOrEqual(3);
    expect(times(chartGeometry(series([1])))).toEqual(["5:30 pm"]);
  });

  it("charts of one measure share one scale", () => {
    const scales = sharedScales([series([0.1, 0.9]), series([0.01, 0.02]), { ...series([400]), metric_type: "chi_squared" }]);
    expect(scales.get("psi")).toMatchObject({ fromZero: true, reach: 0.9 });
    expect(scales.get("chi_squared")).toMatchObject({ reach: 400 });
  });

  it("finds the point nearest to the pointer", () => {
    const points = [{ x: 0 }, { x: 10 }, { x: 20 }];
    expect([-5, 4, 6, 99].map((x) => nearestPoint(points, x))).toEqual([0, 0, 1, 2]);
    expect(nearestPoint([], 1)).toBe(-1);
  });
});

describe("series identity", () => {
  it("distinguishes stream and batch series of the same feature and metric", () => {
    expect(seriesKey(series([1], "stream"))).not.toBe(seriesKey(series([1], "batch")));
    expect(seriesLabel(series([1], "batch"))).toBe("age, PSI (recalculated)");
    expect(seriesLabel({ ...series([1], "batch"), metric_type: "accuracy" })).toBe("age, Accuracy"); // always a batch result
  });
});
