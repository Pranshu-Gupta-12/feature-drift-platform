// Pure helpers of the Accuracy view (Task 39D, ADR-0032): the daily metrics
// computed from ground-truth labels (ADR-0017, ADR-0030).
import type { DriftQuery, DriftTimeSeries, MetricType } from "../api/client";

export const RANGES = [7, 30, 90] as const;
export type RangeDays = (typeof RANGES)[number];
export const DEFAULT_RANGE: RangeDays = 30;

/** What the model predicts; no operation returns it, so the user says it. */
export type TargetKind = "category" | "number";

/** A cusum_ statistic at or above this counts as a change (ADR-0017, C5). */
export const CHANGE_LEVEL = 5;

const CATEGORY: MetricType[] = ["accuracy", "f1", "macro_f1", "auc", "brier", "ece"];
const NUMBER: MetricType[] = ["mae", "rmse", "bias"];
const CHANGE: Record<TargetKind, MetricType[]> = {
  category: ["cusum_accuracy", "cusum_f1", "cusum_macro_f1", "cusum_auc", "cusum_brier", "cusum_ece"],
  number: ["cusum_mae", "cusum_rmse"],
};

interface MetricText {
  name: string;
  help: string;
}

const TEXT: Partial<Record<MetricType, MetricText>> = {
  accuracy: { name: "Accuracy", help: "Share of correct predictions. Higher is better." },
  f1: { name: "F1 score", help: "Balance of missed cases and false alarms. Higher is better." },
  macro_f1: { name: "F1 score (class average)", help: "All classes count equally. Higher is better." },
  auc: { name: "Ranking quality (AUC)", help: "0.5 is equivalent to guessing. Higher is better." },
  brier: { name: "Probability error (Brier)", help: "Error of the predicted probabilities. Lower is better." },
  ece: { name: "Calibration error (ECE)", help: "Gap between confidence and actual accuracy. Lower is better." },
  mae: { name: "Average error", help: "Average size of the errors. Lower is better." },
  rmse: { name: "Root mean square error", help: "Large errors count more. Lower is better." },
  bias: { name: "Bias", help: "Above 0, predictions are too high; below 0, too low." },
  label_count: { name: "Correct answers received", help: "At least 30 per day are required." },
};

/** The plain name and explanation; a metric without one keeps its own name. */
export function metricText(metric: string): MetricText {
  if (metric.startsWith("cusum_")) {
    const of = metricText(metric.slice("cusum_".length));
    return { name: `Change signal: ${of.name}`, help: `A value of ${CHANGE_LEVEL} or more indicates a clear decline.` };
  }
  return TEXT[metric as MetricType] ?? { name: metric, help: "" };
}

export interface AccuracyForm {
  days: RangeDays;
  kind: TargetKind;
  changes: boolean;
  /** The measures to show; none (or absent) means all of them. */
  measures?: MetricType[];
}

export const initialAccuracyForm: AccuracyForm = { days: DEFAULT_RANGE, kind: "category", changes: false };

/** Every measure there is for what the model predicts. */
export function accuracyMeasures(f: AccuracyForm): MetricType[] {
  return f.changes ? CHANGE[f.kind] : [...(f.kind === "category" ? CATEGORY : NUMBER), "label_count" as const];
}

export function accuracyQuery(f: AccuracyForm): DriftQuery {
  const all = accuracyMeasures(f);
  const chosen = all.filter((m) => f.measures?.includes(m));
  return { resolution: "1d", window: `${f.days}d`, metric_type: chosen.length > 0 ? chosen : all };
}

/** Series by label, then in the order the metrics were asked for. */
export function sortSeries(series: DriftTimeSeries[], f: AccuracyForm): DriftTimeSeries[] {
  const order = accuracyQuery(f).metric_type ?? [];
  const at = (s: DriftTimeSeries) => order.indexOf(s.metric_type as MetricType);
  return [...series].sort((a, b) => (a.feature_name < b.feature_name ? -1 : a.feature_name > b.feature_name ? 1 : at(a) - at(b)));
}

/** Why there is little or nothing to see, or null. */
export function accuracyNote(series: DriftTimeSeries[], f: AccuracyForm): string | null {
  if (series.length === 0) {
    return f.changes
      ? "No change signal is available. It requires 14 days of results."
      : "No results for this period. Results are calculated nightly and require 30 correct answers per day. Please also check the prediction type.";
  }
  const asked = accuracyQuery(f).metric_type ?? [];
  if (asked.some((m) => m !== "label_count") && series.every((s) => s.metric_type === "label_count")) {
    return "Only the number of correct answers is available. Accuracy requires 30 per day and a version that measures accuracy. Please also check the prediction type.";
  }
  return null;
}
