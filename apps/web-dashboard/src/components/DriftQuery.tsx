import { useEffect, useMemo, useRef, useState } from "react";
import { fetchDrift, type DriftTimeSeries } from "../api/client";
import { buildDriftRequest, type QueryFormState } from "../lib/query";
import { seriesKey, sharedScales } from "../lib/series";
import { dateRange } from "../lib/time";
import { DownloadResults } from "./DownloadResults";
import { PointsTable } from "./PointsTable";
import { QueryForm } from "./QueryForm";
import { SeriesChart } from "./SeriesChart";
import { StatusBanner, type ViewStatus } from "./StatusBanner";

/** A reprocess job whose results the drift view shows (Task 32). */
export interface JobRef {
  id: string;
  from: string;
  to: string;
  /** Bumped on every "View results" click, so the same job runs again. */
  seq: number;
}

interface Props {
  /** Development only: a pasted bearer token. Production: "" (the session cookie is sent instead). */
  token: string;
  form: QueryFormState;
  /** The version's inputs; null when they are not known. */
  featureNames: readonly string[] | null;
  onFormChange: (form: QueryFormState) => void;
  job: JobRef | null;
  onClearJob: () => void;
  /** True while this view is shown. */
  active: boolean;
  onLoadingChange?: (loading: boolean) => void;
  /** Called on a 401 (production: the session has ended). */
  onUnauthorized?: () => void;
}

/** The drift query form, its status and one chart per series. */
export function DriftQuery({ token, form, featureNames, onFormChange, job, onClearJob, active, onLoadingChange, onUnauthorized }: Props) {
  const [status, setStatus] = useState<ViewStatus>({ kind: "idle" });
  const [series, setSeries] = useState<DriftTimeSeries[]>([]);
  const latest = useRef({ form, job });
  latest.current = { form, job };
  const scales = useMemo(() => sharedScales(series), [series]);

  const submit = async () => {
    const { form: f, job: j } = latest.current;
    setStatus({ kind: "loading" });
    onLoadingChange?.(true);
    setSeries([]);
    const { path, query } = buildDriftRequest(f, j?.id);
    const res = await fetchDrift(path, query, token);
    onLoadingChange?.(false);
    if (res.kind === "ok") {
      setSeries(res.series);
      setStatus(res.series.length === 0 ? { kind: "empty" } : { kind: "idle" });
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

  // "View results" (Task 32) runs the query for the chosen job at once.
  useEffect(() => {
    if (job) void submit();
  }, [job?.id, job?.seq]);

  return (
    <>
      {job && (
        <p className="chip" data-testid="job-chip">
          <span>
            Job results: {dateRange(job.from, job.to)}
          </span>
          <button type="button" className="text-button" onClick={onClearJob}>
            Clear
          </button>
        </p>
      )}
      <QueryForm form={form} featureNames={featureNames} disabled={status.kind === "loading"} jobResults={job !== null} onChange={onFormChange} onSubmit={submit} />
      <StatusBanner status={status} />
      {series.length > 0 && (
        <div className="series-grid">
          {series.map((s) => (
            <section key={seriesKey(s)} className="series-block">
              <SeriesChart series={s} scale={scales.get(s.metric_type)} />
              <PointsTable series={s} />
            </section>
          ))}
        </div>
      )}
      {/* The file holds the live series, not a reprocess job's results. */}
      {!job && <DownloadResults token={token} versionId={form.versionId} active={active} onUnauthorized={onUnauthorized} />}
    </>
  );
}
