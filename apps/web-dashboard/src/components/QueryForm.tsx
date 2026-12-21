import type { FormEvent } from "react";
import type { MetricType, Resolution } from "../api/client";
import { METRIC_TYPES, RESOLUTIONS, WINDOW_PRESETS, type QueryFormState, type WindowPreset } from "../lib/query";

interface Props {
  form: QueryFormState;
  disabled: boolean;
  /** Task 32: the form shows a reprocess job's results (Window off, Resolution on). */
  jobResults: boolean;
  onChange: (form: QueryFormState) => void;
  onSubmit: () => void;
}

export function QueryForm({ form, disabled, jobResults, onChange, onSubmit }: Props) {
  const submit = (e: FormEvent) => {
    e.preventDefault();
    onSubmit();
  };
  const toggleMetric = (m: MetricType) =>
    onChange({
      ...form,
      metrics: form.metrics.includes(m) ? form.metrics.filter((x) => x !== m) : [...form.metrics, m],
    });
  return (
    <form className="query-form" onSubmit={submit} aria-label="Drift query">
      <label>
        Window
        <select
          value={form.window}
          onChange={(e) => onChange({ ...form, window: e.target.value as WindowPreset })}
          disabled={disabled || jobResults}
        >
          {WINDOW_PRESETS.map((w) => (
            <option key={w} value={w}>
              {w}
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
      <label className="wide">
        Features (one per line; empty = all)
        <textarea value={form.features} rows={3} onChange={(e) => onChange({ ...form, features: e.target.value })} disabled={disabled} />
      </label>
      <fieldset disabled={disabled} className="wide">
        <legend>Metric types (none = all)</legend>
        {METRIC_TYPES.map((m) => (
          <label key={m} className="inline">
            <input type="checkbox" checked={form.metrics.includes(m)} onChange={() => toggleMetric(m)} />
            {m}
          </label>
        ))}
      </fieldset>
      <button type="submit" disabled={disabled}>
        Query
      </button>
      <p className="note">{jobResults ? "The job's results over its days." : "Raw 5-minute metrics; maximum 7 days."}</p>
    </form>
  );
}
