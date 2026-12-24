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
  accuracy: { name: "Accuracy", help: "Share of predictions that were right. Lower is worse." },
  f1: { name: "F1 score", help: "Balance between missed cases and false alarms, 0 to 1. Lower is worse." },
  macro_f1: { name: "F1 score, average over classes", help: "Every class counts the same, 0 to 1. Lower is worse." },
  auc: { name: "Ranking quality (AUC)", help: "How well the score separates the classes; 0.5 is guessing. Lower is worse." },
  brier: { name: "Score error (Brier)", help: "How far the predicted probability is from what happened. Higher is worse." },
  ece: { name: "Calibration error (ECE)", help: "How far the model's confidence is from how often it is right. Higher is worse." },
  mae: { name: "Average error", help: "Average size of the mistakes, in the label's own unit. Higher is worse." },
  rmse: { name: "Error, big mistakes count more", help: "In the label's own unit. Higher is worse." },
  bias: { name: "Too high or too low", help: "Above 0 the model guesses too high, below 0 too low. Further from 0 is worse." },
  label_count: { name: "Correct answers received", help: "Predictions whose true outcome is known. Metrics need at least 30 a day." },
};

/** The plain name and explanation; a metric without one keeps its own name. */
export function metricText(metric: string): MetricText {
  if (metric.startsWith("cusum_")) {
    const of = metricText(metric.slice("cusum_".length));
    return { name: `Change signal: ${of.name}`, help: `At ${CHANGE_LEVEL} (the marked line) or above, the metric has clearly got worse.` };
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
      ? "No change signal in this range. It needs 14 days of results first."
      : "No results in this range. They need the true outcomes (labels) of at least 30 predictions a day, and appear after the nightly run. Also check what the model predicts.";
  }
  const asked = accuracyQuery(f).metric_type ?? [];
  if (asked.some((m) => m !== "label_count") && series.every((s) => s.metric_type === "label_count")) {
    return "Only the number of correct answers is known: a day needs at least 30, and the model version must say how it is scored. Also check what the model predicts.";
  }
  return null;
}
