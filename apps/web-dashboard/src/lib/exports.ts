// Pure helpers of "Download results" (Task 39D; the operations: Task 39C,
// ADR-0031). Every date is a UTC calendar day written YYYY-MM-DD.
import type { DriftExportRequest, ExportJob } from "../api/client";
import { dayCount, isUuid, utcDay } from "./reprocess";
import { LAST_DAY_PROBLEM } from "./time";

export const MAX_EXPORT_DAYS = 366;
export const EXPORT_POLL_MS = 3_000;

export type ExportResolution = NonNullable<DriftExportRequest["resolution"]>;

/** Why Prepare is disabled, or null when the request may be sent. */
export function exportProblem(versionId: string, from: string, to: string, now: Date): string | null {
  if (!isUuid(versionId)) return "Select a model and a version above.";
  const n = dayCount(from, to);
  if (n === null) return "Enter both dates.";
  if (n < 1) return "The start date must not be after the end date.";
  if (to > utcDay(now)) return LAST_DAY_PROBLEM;
  if (n > MAX_EXPORT_DAYS) return `The maximum period is ${MAX_EXPORT_DAYS} days.`;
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
      return j.row_count === 0 ? "No results are available for this period." : `The file is ready (${j.row_count} ${j.row_count === 1 ? "row" : "rows"}). It is available for 7 days.`;
    case "expired":
      return "The file has expired. Please prepare it again.";
    default:
      return j.error === "too_many_rows" ? "The file would be too large. Please select a shorter period or daily detail." : "The file could not be prepared. Please try again.";
  }
}

export function exportErrorText(status: number): string {
  switch (status) {
    case 400:
      return "The request was not accepted.";
    case 403:
      return "Your role does not permit downloading results.";
    case 404:
      return "The model version or file was not found.";
    case 409:
      return "The file is not ready yet.";
    case 410:
      return "The file has expired. Please prepare it again.";
    case 429:
      return "Three files are already being prepared. Please wait for one to finish.";
    case 503:
      return "Downloads are not enabled.";
    default:
      return "The service could not be reached. Please try again.";
  }
}

export function exportFileName(versionId: string, resolution: ExportResolution, from: string, to: string): string {
  return `drift-results-${versionId.slice(0, 8)}-${resolution === "1d" ? "daily" : "hourly"}-${from}-to-${to}.csv`;
}
