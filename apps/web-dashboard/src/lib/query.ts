import type { DriftQuery, MetricType, Resolution } from "../api/client";

export const WINDOW_PRESETS = ["1h", "24h", "7d"] as const;
export type WindowPreset = (typeof WINDOW_PRESETS)[number];
export const DEFAULT_WINDOW: WindowPreset = "24h";

export const METRIC_TYPES: readonly MetricType[] = ["psi", "ks", "chi_squared", "js_divergence"];

/** Resolutions offered for a reprocess job's results (Task 32); daily by default. */
export const RESOLUTIONS: readonly Resolution[] = ["5m", "1h", "1d"];
export const DEFAULT_JOB_RESOLUTION: Resolution = "1d";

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
  const features = form.features.split("\n").filter((f) => f !== "");
  if (features.length > 0) {
    query.feature_name = features;
  }
  if (form.metrics.length > 0) {
    query.metric_type = [...form.metrics];
  }
  return { path: { id: form.modelId, version_id: form.versionId }, query };
}
