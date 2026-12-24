import type { DriftTimeSeries } from "../api/client";
import { CHANGE_LEVEL } from "./accuracy";

/** A series is identified by (feature_name, metric_type, computed_by). */
export function seriesKey(s: DriftTimeSeries): string {
  return JSON.stringify([s.feature_name, s.metric_type, s.computed_by]);
}

export function seriesLabel(s: DriftTimeSeries): string {
  return `${s.feature_name} · ${s.metric_type} · ${s.computed_by}`;
}

/** How a chart's value axis is chosen. Without any of it: just around the values. */
export interface ChartScale {
  /** The axis starts at 0. */
  fromZero?: boolean;
  /** The axis reaches at least this value. */
  reach?: number;
  /** The axis covers at least this much, so tiny changes look tiny. */
  span?: number;
  /** No value can be above this. */
  limit?: number;
  /** A value drawn as a line of its own; always inside the chart. */
  mark?: number;
}

/** Measures whose best value is 1. */
const SHARES = new Set(["accuracy", "f1", "macro_f1", "auc"]);
/** Drift measures whose small values are chance: their axis goes at least this high. */
const DRIFT_REACH = 0.25;
const DRIFT = new Set(["psi", "ks", "js_divergence"]);

/** The value axis that suits a measure. */
export function metricScale(metric: string): ChartScale {
  if (SHARES.has(metric)) return { span: 0.2, limit: 1 };
  if (metric === "bias") return { mark: 0 };
  if (metric.startsWith("cusum_")) return { fromZero: true, mark: CHANGE_LEVEL };
  return DRIFT.has(metric) ? { fromZero: true, reach: DRIFT_REACH } : { fromZero: true };
}

/**
 * One value axis per drift measure: every chart of a measure reaches its
 * highest value, so a feature that moved stands out from one that did not.
 */
export function sharedScales(series: DriftTimeSeries[]): Map<string, ChartScale> {
  const scales = new Map<string, ChartScale>();
  for (const s of series) {
    const scale = scales.get(s.metric_type) ?? metricScale(s.metric_type);
    scales.set(s.metric_type, { ...scale, reach: s.points.reduce((top, p) => Math.max(top, p.value), scale.reach ?? 0) });
  }
  return scales;
}

export interface Tick {
  at: number;
  label: string;
}

export interface ChartGeometry {
  width: number;
  height: number;
  /** The drawing area inside the axes. */
  plot: { left: number; right: number; top: number; bottom: number };
  /** SVG path for two or more points; empty for a single point. */
  path: string;
  /** The same path closed along 0; empty when the axis does not start at 0. */
  area: string;
  /** Marker coordinates, one per point. */
  points: { x: number; y: number }[];
  valueTicks: Tick[];
  timeTicks: Tick[];
  minValue: number;
  maxValue: number;
  /** y of the marked value, when one was asked for. */
  markY?: number;
}

const LEFT = 44;
const RIGHT = 14;
const TOP = 12;
const BOTTOM = 26;

/**
 * Projects one series into SVG coordinates. Time maps to x, value to y.
 * A zero range (single point, or all values equal) is widened so no
 * coordinate is ever NaN or infinite. The value axis starts and ends on a
 * round number.
 */
export function chartGeometry(s: DriftTimeSeries, width = 640, height = 200, scale: ChartScale = {}): ChartGeometry {
  const plot = { left: LEFT, right: Math.max(width - RIGHT, LEFT + 1), top: TOP, bottom: height - BOTTOM };
  const times = s.points.map((p) => Date.parse(p.window_start));
  const values = s.points.map((p) => p.value);
  const [minT, maxT] = widen(Math.min(...times), Math.max(...times), 1);
  const axis = valueAxis(values, scale);

  const xOf = (t: number) => round(plot.left + ((t - minT) / (maxT - minT)) * (plot.right - plot.left));
  const yOf = (v: number) => round(plot.bottom - ((v - axis.min) / (axis.max - axis.min)) * (plot.bottom - plot.top));
  const points = s.points.map((_, i) => ({ x: xOf(times[i]!), y: yOf(values[i]!) }));
  const path = points.length >= 2 ? points.map((p, i) => `${i === 0 ? "M" : "L"}${p.x},${p.y}`).join(" ") : "";
  const first = points[0];
  const last = points[points.length - 1];
  return {
    width,
    height,
    plot,
    path,
    area: path !== "" && axis.min === 0 && first && last ? `${path} L${last.x},${plot.bottom} L${first.x},${plot.bottom} Z` : "",
    points,
    valueTicks: axis.ticks.map((t) => ({ at: yOf(t.at), label: t.label })),
    timeTicks: timeTicks(s, minT, maxT, plot.right - plot.left).map((t) => ({ at: xOf(t.at), label: t.label })),
    minValue: Math.min(...values),
    maxValue: Math.max(...values),
    ...(scale.mark === undefined ? {} : { markY: yOf(scale.mark) }),
  };
}

/** The index of the point nearest to x; -1 without points. */
export function nearestPoint(points: { x: number }[], x: number): number {
  let best = -1;
  points.forEach((p, i) => {
    if (best < 0 || Math.abs(p.x - x) < Math.abs(points[best]!.x - x)) best = i;
  });
  return best;
}

function widen(min: number, max: number, by: number): [number, number] {
  return max > min ? [min, max] : [min - by, max + by];
}

function valueAxis(values: number[], scale: ChartScale): { min: number; max: number; ticks: Tick[] } {
  const seen = scale.mark === undefined ? values : [...values, scale.mark];
  let min = Math.min(...seen, ...(scale.fromZero ? [0] : []));
  let max = Math.max(...seen, ...(scale.reach === undefined ? [] : [scale.reach]));
  if (scale.span !== undefined && max - min < scale.span) {
    max = Math.min((min + max) / 2 + scale.span / 2, scale.limit ?? Infinity);
    min = max - scale.span;
  }
  if (!(max > min)) {
    if (scale.fromZero && max === 0) max = 1;
    else [min, max] = widen(min, max, min === 0 ? 1 : Math.abs(min) * 0.1);
  }
  const step = roundStep((max - min) / 4);
  const from = Math.floor(min / step + 1e-9);
  const to = Math.ceil(max / step - 1e-9);
  const ticks = Array.from({ length: to - from + 1 }, (_, i) => ({ at: (from + i) * step, label: tickLabel((from + i) * step, step) }));
  return { min: from * step, max: to * step, ticks };
}

/** 1, 2, 2.5, 5 or 10 times a power of ten, at least `raw`. */
function roundStep(raw: number): number {
  const power = 10 ** Math.floor(Math.log10(raw));
  return ([1, 2, 2.5, 5, 10].find((n) => n * power >= raw * (1 - 1e-9)) ?? 10) * power;
}

function tickLabel(v: number, step: number): string {
  if (Math.abs(v) < step / 2) return "0";
  if (step >= 1000) return `${Number((v / 1000).toPrecision(6))}K`;
  if (step < 0.0001) return v.toExponential(1);
  let digits = 0;
  while (digits < 6 && Math.abs(step * 10 ** digits - Math.round(step * 10 ** digits)) > 1e-6) digits++;
  return v.toFixed(digits);
}

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;
const TIME_STEPS = [5 * MINUTE, 10 * MINUTE, 15 * MINUTE, 30 * MINUTE, HOUR, 2 * HOUR, 3 * HOUR, 6 * HOUR, 12 * HOUR, DAY, 2 * DAY, 5 * DAY, 10 * DAY, 15 * DAY, 30 * DAY];

/** Round times (UTC), at most about one per 90 pixels; only days for daily values. */
function timeTicks(s: DriftTimeSeries, min: number, max: number, width: number): Tick[] {
  const first = s.points[0];
  if (!first) return [];
  const start = Date.parse(first.window_start);
  const daily = Date.parse(first.window_end) - start >= DAY;
  if (s.points.length === 1) return [{ at: start, label: daily ? dayText(start) : clockText(start) }];
  const room = Math.max(2, Math.floor(width / 90));
  const step = TIME_STEPS.find((t) => (!daily || t >= DAY) && (max - min) / t <= room) ?? Math.ceil((max - min) / room / DAY) * DAY;
  const ticks: Tick[] = [];
  // Daily values are counted from the first day shown, clock times from midnight.
  for (let t = daily ? min : Math.ceil(min / step) * step; t <= max; t += step) {
    ticks.push({ at: t, label: t % DAY === 0 || step >= DAY ? dayText(t) : clockText(t) });
  }
  return ticks;
}

const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/** "24 Dec" (UTC). */
export function dayText(t: number): string {
  const d = new Date(t);
  return Number.isNaN(d.getTime()) ? "" : `${d.getUTCDate()} ${MONTHS[d.getUTCMonth()]}`;
}

/** "09:15" (UTC). */
export function clockText(t: number): string {
  const d = new Date(t);
  return Number.isNaN(d.getTime()) ? "" : d.toISOString().slice(11, 16);
}

function round(n: number): number {
  return Math.round(n * 100) / 100;
}
