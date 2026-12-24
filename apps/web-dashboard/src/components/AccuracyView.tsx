import { useRef, useState, type FormEvent } from "react";
import { fetchDrift, type DriftTimeSeries } from "../api/client";
import {
  accuracyMeasures,
  accuracyNote,
  accuracyQuery,
  CHANGE_LEVEL,
  initialAccuracyForm,
  metricText,
  RANGES,
  sortSeries,
  type AccuracyForm,
  type RangeDays,
  type TargetKind,
} from "../lib/accuracy";
import { isUuid } from "../lib/reprocess";
import { seriesKey } from "../lib/series";
import { DownloadResults } from "./DownloadResults";
import { Arrow } from "./Icons";
import { MultiSelect } from "./MultiSelect";
import { PointsTable } from "./PointsTable";
import { SeriesChart } from "./SeriesChart";
import { StatusBanner, type ViewStatus } from "./StatusBanner";

interface Props {
  token: string;
  modelId: string;
  versionId: string;
  active: boolean;
  /** Opens the Repair view for this version (Task 43). */
  onRepair: () => void;
  onUnauthorized?: () => void;
}

/**
 * The Accuracy view (Task 39D, ADR-0032): one chart per label and metric of
 * the daily results computed from ground truth, up to 90 days back.
 */
export function AccuracyView({ token, modelId, versionId, active, onRepair, onUnauthorized }: Props) {
  const [form, setForm] = useState<AccuracyForm>(initialAccuracyForm);
  const [status, setStatus] = useState<ViewStatus>({ kind: "idle" });
  const [shown, setShown] = useState<{ form: AccuracyForm; versionId: string; series: DriftTimeSeries[] } | null>(null);
  const run = useRef(0);
  const idsValid = isUuid(modelId) && isUuid(versionId);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const id = ++run.current;
    setStatus({ kind: "loading" });
    setShown(null);
    const res = await fetchDrift({ id: modelId, version_id: versionId }, accuracyQuery(form), token);
    if (id !== run.current) return;
    if (res.kind === "ok") {
      setStatus({ kind: "idle" });
      setShown({ form, versionId, series: sortSeries(res.series, form) });
    } else if (res.kind === "error") {
      if (res.status === 401 && onUnauthorized) {
        onUnauthorized();
        return;
      }
      setStatus({ kind: "error", status: res.status, messages: res.messages });
    } else {
      setStatus({ kind: "network" });
    }
  };

  // Charts of another version than the one entered above would mislead.
  const current = shown && shown.versionId === versionId ? shown : null;
  const note = current ? accuracyNote(current.series, current.form) : null;
  const loading = status.kind === "loading";
  return (
    <div className="accuracy">
      <form className="query-form" onSubmit={(e) => void submit(e)} aria-label="Accuracy query">
        <label>
          Days back
          <select value={form.days} disabled={loading} onChange={(e) => setForm({ ...form, days: Number(e.target.value) as RangeDays })}>
            {RANGES.map((d) => (
              <option key={d} value={d}>
                {d} days
              </option>
            ))}
          </select>
        </label>
        <label>
          What the model predicts
          <select value={form.kind} disabled={loading} onChange={(e) => setForm({ ...form, kind: e.target.value as TargetKind, measures: [] })}>
            <option value="category">A category</option>
            <option value="number">A number</option>
          </select>
        </label>
        <MultiSelect
          label="Measures"
          all="All measures"
          choices={accuracyMeasures(form).map((m) => ({ value: m, label: metricText(m).name }))}
          value={form.measures ?? []}
          disabled={loading}
          onChange={(measures) => setForm({ ...form, measures })}
        />
        <label className="inline">
          <input type="checkbox" checked={form.changes} disabled={loading} onChange={(e) => setForm({ ...form, changes: e.target.checked, measures: [] })} />
          Show the change signal
        </label>
        <button type="submit" disabled={loading || !idsValid}>
          Show charts
          <Arrow />
        </button>
        <p className="note">{idsValid ? "One point per day (UTC), from the nightly run. A category is an answer like fraud or not fraud; a number is one like a price." : "Enter a model ID and a model version ID above."}</p>
      </form>
      <StatusBanner status={status} />
      {note && (
        <p role="status" className="status">
          {note}
        </p>
      )}
      {current && current.series.length > 0 && (
        <div className="series-grid">
          {current.series.map((s) => {
            const text = metricText(s.metric_type);
            return (
              <section key={seriesKey(s)} className="series-block">
                <SeriesChart
                  series={s}
                  daily={{ title: text.name, subtitle: `${s.feature_name} · ${s.metric_type}`, help: text.help }}
                  markName={current.form.changes ? `Clear change: ${CHANGE_LEVEL}` : undefined}
                />
                <PointsTable series={s} />
              </section>
            );
          })}
        </div>
      )}
      {current && current.series.length > 0 && (
        <p className="next-step">
          Has it got worse?{" "}
          <button type="button" className="text-button" onClick={onRepair}>
            Try to repair this model
          </button>
        </p>
      )}
      <DownloadResults token={token} versionId={versionId} active={active} onUnauthorized={onUnauthorized} />
    </div>
  );
}
