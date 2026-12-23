// Pure helpers of the Reprocess jobs view (Task 32, ADR-0022). Every date
// is a UTC calendar day written YYYY-MM-DD.
import type { BaselineSummary, ReprocessJob } from "../api/client";

export const MAX_DAYS = 92;
export const PAGE_SIZE = 20;
export const BASELINE_PAGE = 100;
export const POLL_MS = 10_000;

const UUID = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;
const DAY = /^\d{4}-\d{2}-\d{2}$/;

export const isUuid = (s: string): boolean => UUID.test(s);

/** The UTC day of `now`, plus `offset` days. */
export function utcDay(now: Date, offset = 0): string {
  const d = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() + offset));
  return d.toISOString().slice(0, 10);
}

function dayMs(day: string): number | null {
  if (!DAY.test(day)) return null;
  const ms = Date.parse(`${day}T00:00:00Z`);
  return Number.isNaN(ms) || new Date(ms).toISOString().slice(0, 10) !== day ? null : ms;
}

/** Days from `from` to `to` inclusive; null when either is not a valid day. */
export function dayCount(from: string, to: string): number | null {
  const a = dayMs(from);
  const b = dayMs(to);
  if (a === null || b === null) return null;
  return Math.round((b - a) / 86_400_000) + 1;
}

export interface StartInput {
  baselineId: string;
  from: string;
  to: string;
}

/** Why Start is disabled, or null when the request may be sent. */
export function startProblem(input: StartInput, now: Date): string | null {
  if (!isUuid(input.baselineId)) return "Choose a baseline whose statistics are ready.";
  const n = dayCount(input.from, input.to);
  if (n === null) return "Enter both days.";
  if (n < 1) return "The first day must not be after the last day.";
  if (input.to > utcDay(now)) return "The last day must not be after today (UTC).";
  if (n > MAX_DAYS) return `At most ${MAX_DAYS} days.`;
  return null;
}

export const isActive = (j: ReprocessJob): boolean => j.status === "pending" || j.status === "running";

export const range = (j: ReprocessJob): string => `${j.from} – ${j.to}`;

const ERROR_TEXT: Record<string, string> = {
  baseline_unusable: "The baseline's statistics could not be used",
  too_many_events: "More than 2,000,000 events in one day",
  invalid_data: "The archive held data that could not be read",
  day_failed: "The day kept failing after retries",
  job_missing: "The job could not be run",
  invalid_request: "The job could not be run",
  invalid_range: "The job could not be run",
};

/** The failure reason shown under a failed job (codes are never rendered as HTML). */
export function failureText(j: ReprocessJob): string {
  const code = j.error?.code ?? "";
  const text = ERROR_TEXT[code] ?? (code || "Unknown error");
  return j.error?.day ? `${text} on ${j.error.day}` : text;
}

export type JobState = "pending" | "running" | "cancelling" | "completed" | "failed" | "cancelled";

export function jobState(j: ReprocessJob): JobState {
  if (j.status === "running" && j.cancel_requested) return "cancelling";
  return j.status;
}

export const STATE_TEXT: Record<JobState, string> = {
  pending: "Pending",
  running: "Running",
  cancelling: "Cancelling after the current day",
  completed: "Completed",
  failed: "Failed",
  cancelled: "Cancelled",
};

/** True when the job's results have been deleted (expires_at in the past). */
export function isExpired(j: ReprocessJob, now: Date): boolean {
  return typeof j.expires_at === "string" && Date.parse(j.expires_at) < now.getTime();
}

export function canViewResults(j: ReprocessJob, now: Date): boolean {
  if (isExpired(j, now)) return false;
  return j.status === "completed" || ((j.status === "failed" || j.status === "cancelled") && j.days_done > 0);
}

export function canCancel(j: ReprocessJob): boolean {
  return j.status === "pending" || (j.status === "running" && !j.cancel_requested);
}

/** "12-19 09:14" (UTC) from an RFC 3339 time. */
export function createdText(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toISOString().slice(5, 16).replace("T", " ");
}

/** The live-region sentence for a job that changed state, or null. */
export function changeAnnouncement(before: ReprocessJob | undefined, after: ReprocessJob): string | null {
  if (!before || before.status === after.status) return null;
  switch (after.status) {
    case "completed":
      return `Job ${range(after)} completed`;
    case "failed":
      return `Job ${range(after)} failed: ${failureText(after)}`;
    case "cancelled":
      return `Job ${range(after)} cancelled`;
    case "running":
      return `Job ${range(after)} started`;
    default:
      return null;
  }
}

/** The start request's error texts (Task 32 handoff spec, Edge cases). */
export function startErrorText(status: number): string {
  switch (status) {
    case 403:
      return "Your role cannot start or cancel reprocess jobs.";
    case 404:
      return "Model version or baseline not found.";
    case 409:
      return "This baseline cannot be used: its statistics are not ready yet, or it is a rolling baseline.";
    case 429:
      return "This tenant already has 3 jobs waiting. Wait for one to start, or cancel one.";
    case 400:
      return "The request was rejected (400).";
    default:
      return "The Model Registry could not be reached. Try again.";
  }
}

/** A job's days share one reference, so only a static, ready baseline fits (Task 39B). */
export const canReprocessWith = (b: BaselineSummary): boolean => b.type === "static" && b.stats_status === "ready";

/** The baseline dropdown's label: short id, type (with a rolling window's length), status and day created. */
export function baselineLabel(b: BaselineSummary): string {
  const status = b.stats_status === "ready" ? "ready" : b.stats_status === "pending" ? "statistics pending" : "statistics failed";
  const type = b.rolling_window_config ? `rolling, last ${b.rolling_window_config.days} days` : b.type;
  return `${b.id.slice(0, 8)}… · ${type} · ${status} · ${b.created_at.slice(0, 10)}`;
}

/** Roles that may start and cancel (RBAC update on model versions); undefined = development mode, the server decides. */
export function canEdit(role: string | undefined): boolean {
  return role === undefined || role === "owner" || role === "admin" || role === "ml_engineer";
}
