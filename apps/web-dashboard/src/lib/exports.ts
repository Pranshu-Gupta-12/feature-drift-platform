// Pure helpers of "Download results" (Task 39D; the operations: Task 39C,
// ADR-0031). Every date is a UTC calendar day written YYYY-MM-DD.
import type { DriftExportRequest, ExportJob } from "../api/client";
import { dayCount, isUuid, utcDay } from "./reprocess";

export const MAX_EXPORT_DAYS = 366;
export const EXPORT_POLL_MS = 3_000;

export type ExportResolution = NonNullable<DriftExportRequest["resolution"]>;

/** Why Prepare is disabled, or null when the request may be sent. */
export function exportProblem(versionId: string, from: string, to: string, now: Date): string | null {
  if (!isUuid(versionId)) return "Enter a model version ID above.";
  const n = dayCount(from, to);
  if (n === null) return "Enter both days.";
  if (n < 1) return "The first day must not be after the last day.";
  if (to > utcDay(now)) return "The last day must not be after today (UTC).";
  if (n > MAX_EXPORT_DAYS) return `At most ${MAX_EXPORT_DAYS} days.`;
  return null;
}

export const isOpen = (j: ExportJob): boolean => j.status === "pending" || j.status === "running";

export function exportStateText(j: ExportJob): string {
  switch (j.status) {
    case "pending":
      return "Waiting to start…";
    case "running":
      return "Preparing the file…";
    case "completed":
      return j.row_count === 0 ? "The file is ready, but there are no results in these days." : `The file is ready: ${j.row_count} ${j.row_count === 1 ? "row" : "rows"}. It is deleted after 7 days.`;
    case "expired":
      return "The file has been deleted (after 7 days). Prepare it again.";
    default:
      return j.error === "too_many_rows" ? "Too many results for one file. Choose fewer days, or one row per day." : "The file could not be prepared. Try again.";
  }
}

export function exportErrorText(status: number): string {
  switch (status) {
    case 400:
      return "The request was rejected (400).";
    case 403:
      return "Your role cannot download results.";
    case 404:
      return "Model version or file not found.";
    case 409:
      return "The file is not ready.";
    case 410:
      return "The file has been deleted (after 7 days). Prepare it again.";
    case 429:
      return "This workspace is already preparing 3 files. Wait for one to finish.";
    case 503:
      return "Downloads are not switched on here.";
    default:
      return "The Query Service could not be reached. Try again.";
  }
}

export function exportFileName(versionId: string, resolution: ExportResolution, from: string, to: string): string {
  return `drift-results-${versionId.slice(0, 8)}-${resolution === "1d" ? "daily" : "hourly"}-${from}-to-${to}.csv`;
}
