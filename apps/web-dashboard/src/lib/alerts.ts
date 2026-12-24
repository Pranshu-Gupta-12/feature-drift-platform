// Pure helpers of the Alerts view (Task 33, ADR-0023).
import type { Alert, AlertQuery } from "../api/client";
import type { Choice } from "../components/MultiSelect";

export const ALERT_PAGE = 20;

export const STATUS_TEXT: Record<Alert["status"], string> = {
  new: "New",
  escalated: "Escalated",
  acknowledged: "Acknowledged",
  resolved: "Resolved",
};

export const STATUS_CHOICES: readonly Choice<Alert["status"]>[] = (["new", "escalated", "acknowledged", "resolved"] as const).map((s) => ({ value: s, label: STATUS_TEXT[s] }));
export const SEVERITY_CHOICES: readonly Choice<Alert["severity"]>[] = [
  { value: "warning", label: "Warning" },
  { value: "critical", label: "Critical" },
];

/**
 * The alerts of one request and where its next page starts. The operation
 * filters by one status, so several chosen statuses are several lists.
 */
export interface AlertPages {
  query: AlertQuery;
  alerts: Alert[];
  cursor?: string;
}

const triggered = (a: Alert): number => Date.parse(a.triggered_at);

/**
 * The lists as one, newest first like the server's (time, then ID). While a
 * list has more pages, alerts older than its last one wait: something
 * between them may not be loaded yet.
 */
export function newestFirst(lists: readonly AlertPages[]): Alert[] {
  if (lists.length === 1) return lists[0]!.alerts;
  const known = Math.max(...lists.map((l) => (l.cursor && l.alerts.length > 0 ? triggered(l.alerts[l.alerts.length - 1]!) : -Infinity)));
  const byId = new Map(lists.flatMap((l) => l.alerts).map((a) => [a.id, a]));
  return [...byId.values()].filter((a) => triggered(a) >= known).sort((a, b) => triggered(b) - triggered(a) || (a.id < b.id ? 1 : -1));
}

export const canAcknowledge = (a: Alert): boolean => a.status === "new" || a.status === "escalated";
export const canResolve = (a: Alert): boolean => a.status !== "resolved";

const COMPARISON: Record<string, string> = { gt: ">", gte: "≥", lt: "<", lte: "≤" };

function num(v: number | null | undefined): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "–";
  return Math.abs(v) >= 1000 || (Math.abs(v) > 0 && Math.abs(v) < 0.001) ? v.toExponential(2) : String(Math.round(v * 10000) / 10000);
}

/** "0.42 (rule ≥ 0.25)", or "–" when the alert predates the evidence columns. */
export function valueText(a: Alert): string {
  const rule = a.threshold_at_trigger !== null && a.threshold_at_trigger !== undefined
    ? ` (rule ${COMPARISON[a.comparison_at_trigger ?? ""] ?? a.comparison_at_trigger ?? ""} ${num(a.threshold_at_trigger)})`
    : "";
  return `${num(a.last_observed_value)}${rule}`;
}

/** "12-19 09:14" (UTC). */
export function timeText(iso: string | null | undefined): string {
  if (!iso) return "–";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toISOString().slice(5, 16).replace("T", " ");
}

export function updateErrorText(status: number): string {
  switch (status) {
    case 403:
      return "Your role cannot acknowledge or resolve alerts.";
    case 404:
      return "Alert not found.";
    case 409:
      return "The alert was already resolved.";
    default:
      return "The Alert Rule Service could not be reached. Try again.";
  }
}

export function listErrorText(status: number): string {
  switch (status) {
    case 403:
      return "Your role cannot read alerts.";
    case 400:
      return "The request was rejected (400).";
    default:
      return "The Alert Rule Service could not be reached. Try again.";
  }
}
