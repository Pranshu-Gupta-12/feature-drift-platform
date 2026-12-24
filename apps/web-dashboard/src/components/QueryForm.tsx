import type { FormEvent } from "react";
import type { MetricType, Resolution } from "../api/client";
import { chosenFeatures, METRIC_HINTS, METRIC_TYPES, RESOLUTIONS, WINDOW_PRESETS, WINDOW_TEXT, type QueryFormState, type WindowPreset } from "../lib/query";
import { Arrow } from "./Icons";
import { MultiSelect } from "./MultiSelect";

interface Props {
  form: QueryFormState;
  /** The version's inputs; null when they are not known (IDs typed by hand). */
  featureNames: readonly string[] | null;
  disabled: boolean;
  /** Task 32: the form shows a reprocess job's results (Time range off, Resolution on). */
  jobResults: boolean;
  onChange: (form: QueryFormState) => void;
  onSubmit: () => void;
}

const METRICS = METRIC_TYPES.map((m) => ({ value: m, label: m, hint: METRIC_HINTS[m] }));

export function QueryForm({ form, featureNames, disabled, jobResults, onChange, onSubmit }: Props) {
  const submit = (e: FormEvent) => {
    e.preventDefault();
    onSubmit();
  };
  // Without a version there is nothing to choose from yet.
  const names = featureNames ?? (form.versionId === "" ? [] : null);
  return (
    <form className="query-form" onSubmit={submit} aria-label="Drift query">
      <label>
        Time range
        <select
          value={form.window}
          onChange={(e) => onChange({ ...form, window: e.target.value as WindowPreset })}
          disabled={disabled || jobResults}
        >
          {WINDOW_PRESETS.map((w) => (
            <option key={w} value={w}>
              {WINDOW_TEXT[w]}
            </option>
          ))}
        </select>
      </label>
      {jobResults && (
        <label>
          Resolution
          <select value={form.resolution} onChange={(e) => onChange({ ...form, resolution: e.target.value as Resolution })} disabled={disabled}>
            {RESOLUTIONS.map((r) => (
              <option key={r} value={r}>
                {r}
              </option>
            ))}
          </select>
        </label>
      )}
      {names ? (
        <MultiSelect
          label="Features"
          all="All features"
          choices={names.map((f) => ({ value: f, label: f }))}
          value={chosenFeatures(form.features)}
          disabled={disabled || names.length === 0}
          onChange={(f) => onChange({ ...form, features: f.join("\n") })}
        />
      ) : (
        <label>
          Features (one per line)
          <textarea placeholder="All features" value={form.features} rows={1} onChange={(e) => onChange({ ...form, features: e.target.value })} disabled={disabled} />
        </label>
      )}
      <MultiSelect<MetricType> label="Measures" all="All measures" choices={METRICS} value={form.metrics} disabled={disabled} onChange={(metrics) => onChange({ ...form, metrics })} />
      <button type="submit" disabled={disabled}>
        Show charts
        <Arrow />
      </button>
      <p className="note">{jobResults ? "The job's results over its days." : "One value every 5 minutes. Charts of the same measure share one scale, so you can compare them."}</p>
    </form>
  );
}
