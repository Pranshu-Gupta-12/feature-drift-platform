import type { DriftTimeSeries } from "../api/client";

/** A series is identified by (feature_name, metric_type, computed_by). */
export function seriesKey(s: DriftTimeSeries): string {
  return JSON.stringify([s.feature_name, s.metric_type, s.computed_by]);
}

export function seriesLabel(s: DriftTimeSeries): string {
  return `${s.feature_name} · ${s.metric_type} · ${s.computed_by}`;
}

export interface ChartGeometry {
  width: number;
  height: number;
  /** SVG path for two or more points; empty for a single point. */
  path: string;
  /** Marker coordinates (used when the series has exactly one point). */
  points: { x: number; y: number }[];
  minValue: number;
  maxValue: number;
  /** y of the marked value, when one was asked for. */
  markY?: number;
}

const PAD = 8;

/**
 * Projects one series into SVG coordinates. Time maps to x, value to y.
 * A zero range (single point, or all values equal) is padded so no
 * coordinate is ever NaN or infinite. A marked value (Task 39D) is always
 * inside the chart.
 */
export function chartGeometry(s: DriftTimeSeries, width = 640, height = 160, mark?: number): ChartGeometry {
  const times = s.points.map((p) => Date.parse(p.window_start));
  const values = s.points.map((p) => p.value);
  let minT = Math.min(...times);
  let maxT = Math.max(...times);
  const scale = mark === undefined ? values : [...values, mark];
  let minV = Math.min(...scale);
  let maxV = Math.max(...scale);
  if (!(maxT > minT)) {
    minT -= 1;
    maxT += 1;
  }
  if (!(maxV > minV)) {
    const pad = minV === 0 ? 1 : Math.abs(minV) * 0.1;
    minV -= pad;
    maxV += pad;
  }
  const yOf = (v: number) => round(height - PAD - ((v - minV) / (maxV - minV)) * (height - 2 * PAD));
  const points = s.points.map((_, i) => ({
    x: round(PAD + ((times[i]! - minT) / (maxT - minT)) * (width - 2 * PAD)),
    y: yOf(values[i]!),
  }));
  const path = points.length >= 2 ? points.map((p, i) => `${i === 0 ? "M" : "L"}${p.x},${p.y}`).join(" ") : "";
  return { width, height, path, points, minValue: Math.min(...values), maxValue: Math.max(...values), ...(mark === undefined ? {} : { markY: yOf(mark) }) };
}

function round(n: number): number {
  return Math.round(n * 100) / 100;
}
