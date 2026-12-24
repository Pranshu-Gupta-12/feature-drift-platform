// Pure helpers of the Limits part of the Alerts view (Task 44, ADR-0036).
// The measures, ranges and reminders are those the Alert Rule Service
// accepts (apps/alert-rule-service, validation.go).
import type { AlertRule, AlertRuleDraft, MetricType, ModelVersion } from "../api/client";

type Measure = AlertRule["metric_type"];
export type Comparison = AlertRule["comparison"];

/** What a limit is set on: an input, or an answer whose accuracy is measured. */
export interface Subject {
  group: "input" | "answer";
  name: string;
  measures: Measure[];
}

const INPUT_MEASURES: Partial<Record<string, Measure[]>> = {
  number: ["psi", "ks"],
  // Chi-squared grows with the number of rows, so it is not offered first.
  string: ["js_divergence", "chi_squared"],
  boolean: ["js_divergence", "chi_squared"],
};

function answerMeasures(task: string, score: boolean): Measure[] {
  const plain: Measure[] =
    task === "regression" ? ["mae", "rmse", "bias"] : task === "multiclass" ? ["accuracy", "macro_f1"] : ["accuracy", "f1", ...(score ? (["auc", "brier", "ece"] as const) : [])];
  const changes = plain.filter((m) => m !== "bias").map((m) => `cusum_${m}` as Measure);
  return [...plain, "label_count", ...changes];
}

export function subjectsOf(v: Pick<ModelVersion, "feature_schema" | "performance_spec">): Subject[] {
  const inputs = Object.entries(v.feature_schema).flatMap(([name, type]): Subject[] => {
    const measures = INPUT_MEASURES[String(type)];
    return measures ? [{ group: "input", name, measures }] : [];
  });
  const answers = (v.performance_spec?.targets ?? []).map((t): Subject => ({ group: "answer", name: t.label, measures: answerMeasures(t.task, t.score !== undefined) }));
  return [...inputs, ...answers];
}

const DRIFT: readonly string[] = ["psi", "ks", "js_divergence", "chi_squared"];
/** Accuracy measures are calculated once a day, from the correct answers. */
export const isDaily = (m: MetricType): boolean => !DRIFT.includes(m);

const LOW_IS_BAD: readonly string[] = ["accuracy", "f1", "macro_f1", "auc", "label_count"];

/** The side (or sides) on which a measure's values are bad. */
export function conditions(m: MetricType): Comparison[] {
  if (m === "bias") return ["gt", "lt"];
  if (m.startsWith("cusum_")) return ["gte"];
  return [LOW_IS_BAD.includes(m) ? "lt" : "gt"];
}

export const CONDITION_TEXT: Record<Comparison, string> = { gt: "above", gte: "at least", lt: "below", lte: "at most" };

/** The number a new limit starts with; only where there is a usual one. */
export const startValue = (m: MetricType): string => (m === "psi" ? "0.2" : m.startsWith("cusum_") ? "5" : "");

const SHARES: readonly string[] = ["ks", "js_divergence", "accuracy", "f1", "macro_f1", "auc", "brier", "ece"];

/** Why the number cannot be saved, or null. */
export function limitProblem(m: MetricType, text: string): string | null {
  const n = Number(text);
  if (text.trim() === "" || !Number.isFinite(n)) return "Enter a limit.";
  if (SHARES.includes(m)) return n < 0 || n > 1 ? "Enter a value from 0 to 1." : null;
  return m !== "bias" && n < 0 ? "Enter a value of 0 or more." : null;
}

/** "Every 24 hours" for "24h"; null is the platform's own setting. */
export function reminderText(window: string | null): string {
  const m = /^(\d+)([mhd])$/.exec(window ?? "");
  if (!m) return "Default";
  const unit = { m: "minute", h: "hour", d: "day" }[m[2] as "m" | "h" | "d"];
  return m[1] === "1" ? `Every ${unit}` : `Every ${m[1]} ${unit}s`;
}

export const startReminder = (m: MetricType): string => (isDaily(m) ? "7d" : "24h");

/** The reminders offered; a stored one that is not among them comes first. "" is the platform's own setting. */
export function reminders(m: MetricType, stored?: string | null): { value: string; label: string }[] {
  const usual = isDaily(m) ? ["1d", "7d", "30d"] : ["1h", "6h", "24h", "168h"];
  const all = stored === undefined || usual.includes(stored ?? "") ? usual : [stored ?? "", ...usual];
  return all.map((value) => ({ value, label: reminderText(value) }));
}

/** "Above 0.2". */
export function conditionText(r: Pick<AlertRule, "comparison" | "threshold">): string {
  const side = CONDITION_TEXT[r.comparison];
  return `${side.charAt(0).toUpperCase()}${side.slice(1)} ${r.threshold}`;
}

/** The server would keep both; two equal limits raise every alert twice. */
export const isTaken = (rules: readonly AlertRule[], d: Pick<AlertRuleDraft, "feature_name" | "metric_type" | "comparison">): boolean =>
  rules.some((r) => r.feature_name === d.feature_name && r.metric_type === d.metric_type && r.comparison === d.comparison);

export function limitErrorText(status: number): string {
  switch (status) {
    case 400:
      return "The limit was not accepted.";
    case 403:
      return "Your role does not permit this action on limits.";
    case 404:
      return "The model version or limit was not found.";
    case 409:
      return "This limit has already raised an alert and cannot be deleted. Please turn it off instead.";
    default:
      return "The service could not be reached. Please try again.";
  }
}
