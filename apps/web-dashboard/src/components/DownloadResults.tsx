import { useEffect, useId, useState, type FormEvent } from "react";
import { createExport, fetchExport, fetchExportFile, type ApiResult, type ExportJob } from "../api/client";
import { EXPORT_POLL_MS, exportErrorText, exportFileName, exportProblem, exportStateText, isOpen, type ExportResolution } from "../lib/exports";
import { utcDay } from "../lib/reprocess";

interface Props {
  token: string;
  versionId: string;
  /** True while the view is shown: a hidden view does not poll. */
  active: boolean;
  onUnauthorized?: () => void;
  pollMs?: number;
}

/** Hands a file to the browser's own download. */
function save(file: Blob, name: string) {
  const url = URL.createObjectURL(file);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

/**
 * "Download results" (Task 39D; the operations: Task 39C, ADR-0031): asks for
 * a CSV file of one version's results, follows the job while the view is
 * shown and the page visible, then downloads it. The job lives in React
 * state only, so a reload forgets it.
 */
export function DownloadResults({ token, versionId, active, onUnauthorized, pollMs = EXPORT_POLL_MS }: Props) {
  const heading = useId();
  const [from, setFrom] = useState(() => utcDay(new Date(), -29));
  const [to, setTo] = useState(() => utcDay(new Date()));
  const [resolution, setResolution] = useState<ExportResolution>("1d");
  const [job, setJob] = useState<{ job: ExportJob; id: string; versionId: string; name: string } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [visible, setVisible] = useState(() => document.visibilityState !== "hidden");

  /** True when `r` is an error; shows it (or ends the session on a 401). */
  const failed = (r: ApiResult<unknown>): boolean => {
    if (r.kind === "ok") return false;
    if (r.kind === "error" && r.status === 401 && onUnauthorized) onUnauthorized();
    else setError(exportErrorText(r.kind === "error" ? r.status : 0));
    return true;
  };

  useEffect(() => {
    const onVis = () => setVisible(document.visibilityState !== "hidden");
    document.addEventListener("visibilitychange", onVis);
    return () => document.removeEventListener("visibilitychange", onVis);
  }, []);

  const openId = job && isOpen(job.job) ? job.id : null;
  useEffect(() => {
    if (!openId || !active || !visible) return;
    let stop = false;
    let timer: ReturnType<typeof setTimeout>;
    const tick = async () => {
      const r = await fetchExport(openId, token);
      if (stop) return;
      if (r.kind === "ok") {
        setJob((cur) => (cur?.id === openId ? { ...cur, job: r.data } : cur));
        if (!isOpen(r.data)) return;
      } else if (r.kind === "error" && r.status < 500) {
        failed(r);
        setJob(null);
        return;
      }
      timer = setTimeout(() => void tick(), pollMs); // a passing failure: ask again
    };
    timer = setTimeout(() => void tick(), pollMs);
    return () => {
      stop = true;
      clearTimeout(timer);
    };
  }, [openId, active, visible, token, pollMs]);

  const problem = exportProblem(versionId, from, to, new Date());
  const waiting = openId !== null;

  const prepare = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setJob(null);
    const r = await createExport({ model_version_id: versionId, resolution, from, to }, token);
    setBusy(false);
    if (failed(r) || r.kind !== "ok") return;
    setJob({ job: r.data, id: r.data.job_id, versionId, name: exportFileName(versionId, resolution, from, to) });
  };

  const download = async () => {
    if (!job) return;
    setBusy(true);
    setError(null);
    const r = await fetchExportFile(job.id, token);
    setBusy(false);
    if (failed(r) || r.kind !== "ok") return;
    save(r.data, job.name);
  };

  return (
    <section className="download" aria-labelledby={heading}>
      <h3 id={heading}>Download results</h3>
      <p className="note">A CSV file with every drift and accuracy result of this version. It opens in Excel. Predictions are not included.</p>
      <form onSubmit={(e) => void prepare(e)} aria-label="Download results">
        <label>
          Download from (UTC day)
          <input type="date" value={from} disabled={busy || waiting} onChange={(e) => setFrom(e.target.value)} />
        </label>
        <label>
          Download to (UTC day)
          <input type="date" value={to} disabled={busy || waiting} onChange={(e) => setTo(e.target.value)} />
        </label>
        <label>
          One row per
          <select value={resolution} disabled={busy || waiting} onChange={(e) => setResolution(e.target.value as ExportResolution)}>
            <option value="1d">day (with accuracy)</option>
            <option value="1h">hour (drift only, last 90 days)</option>
          </select>
        </label>
        <button type="submit" className="secondary" disabled={busy || waiting || problem !== null}>
          Prepare file
        </button>
      </form>
      {problem && <p className="note">{problem}</p>}
      {error && (
        <p role="alert" className="status error">
          {error}
        </p>
      )}
      {job && (
        <div className="status">
          <p role="status">
            {exportStateText(job.job)} <span className="note num">Version {job.versionId.slice(0, 8)}…</span>
          </p>
          {job.job.status === "completed" && (job.job.row_count ?? 0) > 0 && (
            <button type="button" disabled={busy} onClick={() => void download()}>
              Download CSV
            </button>
          )}
        </div>
      )}
    </section>
  );
}
