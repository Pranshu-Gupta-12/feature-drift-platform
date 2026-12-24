import type { DriftQuery, MetricType, Resolution } from "../api/client";
import { metricText } from "./accuracy";

export const WINDOW_PRESETS = ["1h", "24h", "7d"] as const;
export type WindowPreset = (typeof WINDOW_PRESETS)[number];
export const DEFAULT_WINDOW: WindowPreset = "24h";
export const WINDOW_TEXT: Record<WindowPreset, string> = { "1h": "Last hour", "24h": "Last 24 hours", "7d": "Last 7 days" };

export const METRIC_TYPES: readonly MetricType[] = ["psi", "ks", "chi_squared", "js_divergence"];
const DRIFT_NAME: Partial<Record<string, string>> = { psi: "PSI", ks: "KS", chi_squared: "Chi-squared", js_divergence: "JS divergence" };
/** The name of a drift or accuracy measure. */
export const metricName = (metric: string): string => DRIFT_NAME[metric] ?? metricText(metric).name;
/** Drift scores of a batch run beside the live ones; accuracy is always computed in a batch. */
export const isRecalculated = (s: { metric_type: string; computed_by: string }): boolean => s.computed_by === "batch" && s.metric_type in DRIFT_NAME;
/** What each drift measure says (packages/drift-engine, detectors.py). */
export const METRIC_HINTS: Partial<Record<MetricType, string>> = {
  psi: "Numeric inputs: overall shift",
  ks: "Numeric inputs: largest gap, 0 to 1",
  chi_squared: "Category inputs: increases with data volume",
  js_divergence: "Category inputs: 0 identical, 1 completely different",
};

/** Resolutions offered for a reprocess job's results (Task 32); daily by default. */
export const RESOLUTIONS: readonly Resolution[] = ["5m", "1h", "1d"];
export const DEFAULT_JOB_RESOLUTION: Resolution = "1d";
export const RESOLUTION_TEXT: Partial<Record<Resolution, string>> = { "5m": "5 minutes", "1h": "Hourly", "1d": "Daily" };

export interface QueryFormState {
  modelId: string;
  versionId: string;
  window: WindowPreset;
  /** One feature name per line; blank lines are ignored, names are not trimmed. */
  features: string;
  metrics: MetricType[];
  /** Used only with a reprocess job's results. */
  resolution: Resolution;
}

export const initialFormState: QueryFormState = {
  modelId: "",
  versionId: "",
  window: DEFAULT_WINDOW,
  features: "",
  metrics: [],
  resolution: DEFAULT_JOB_RESOLUTION,
};

/** The feature names in the form's text. */
export const chosenFeatures = (features: string): string[] => features.split("\n").filter((f) => f !== "");

/**
 * Builds the generated operation's path and query from the form. With a
 * reprocess job (Task 32) the query asks for that job's results at the
 * chosen resolution, without a window (the contract refuses both).
 */
export function buildDriftRequest(
  form: QueryFormState,
  reprocessJobId?: string,
): {
  path: { id: string; version_id: string };
  query: DriftQuery;
} {
  const query: DriftQuery = reprocessJobId ? { reprocess_job_id: reprocessJobId, resolution: form.resolution } : { window: form.window };
  const features = chosenFeatures(form.features);
  if (features.length > 0) {
    query.feature_name = features;
  }
  if (form.metrics.length > 0) {
    query.metric_type = [...form.metrics];
  }
  return { path: { id: form.modelId, version_id: form.versionId }, query };
}
