import { describe, expect, it } from "vitest";
import type { BaselineSummary, ReprocessJob } from "../api/client";
import { buildDriftRequest, initialFormState } from "./query";
import {
  baselineLabel,
  canCancel,
  canEdit,
  canReprocessWith,
  canViewResults,
  changeAnnouncement,
  createdText,
  dayCount,
  failureText,
  jobState,
  startErrorText,
  startProblem,
  utcDay,
} from "./reprocess";

const NOW = new Date("2026-12-20T15:00:00Z");
const B = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";

function job(over: Partial<ReprocessJob> = {}): ReprocessJob {
  return {
    id: "j1111111-1111-4111-8111-111111111111",
    model_version_id: "v",
    baseline_id: B,
    from: "2026-11-01",
    to: "2026-11-30",
    status: "pending",
    days_total: 30,
    days_done: 0,
    created_at: "2026-12-19T09:14:00Z",
    ...over,
  };
}

describe("Task 32 helpers", () => {
  it("UTC days and inclusive day counts", () => {
    expect(utcDay(NOW)).toBe("2026-12-20");
    expect(utcDay(NOW, -1)).toBe("2026-12-19");
    expect(utcDay(new Date("2026-03-01T00:30:00+02:00"), 0)).toBe("2026-02-28");
    expect(dayCount("2026-11-01", "2026-11-30")).toBe(30);
    expect(dayCount("2026-11-01", "2026-11-01")).toBe(1);
    expect(dayCount("2026-11-02", "2026-11-01")).toBe(0);
    expect(dayCount("2026-02-30", "2026-03-01")).toBeNull();
    expect(dayCount("", "2026-03-01")).toBeNull();
  });

  it("Start is allowed only with a baseline UUID, both days, first <= last <= today (UTC), at most 92 days", () => {
    const ok = { baselineId: B, from: "2026-11-01", to: "2026-11-30" };
    expect(startProblem(ok, NOW)).toBeNull();
    expect(startProblem({ ...ok, baselineId: "" }, NOW)).toMatch(/baseline/);
    expect(startProblem({ ...ok, from: "" }, NOW)).toMatch(/both days/);
    expect(startProblem({ ...ok, from: "2026-12-01" }, NOW)).toMatch(/first day/);
    expect(startProblem({ ...ok, to: "2026-12-21" }, NOW)).toMatch(/after today/);
    expect(startProblem({ ...ok, to: "2026-12-20" }, NOW)).toBeNull();
    expect(startProblem({ ...ok, from: "2026-09-20", to: "2026-12-20" }, NOW)).toBeNull(); // 92 days
    expect(startProblem({ ...ok, from: "2026-09-19", to: "2026-12-20" }, NOW)).toMatch(/92/); // 93 days
  });

  it("job states, actions and failure texts", () => {
    expect(jobState(job({ status: "running", cancel_requested: true }))).toBe("cancelling");
    expect(canCancel(job({ status: "running", cancel_requested: true }))).toBe(false);
    expect(canCancel(job({ status: "pending" }))).toBe(true);
    expect(canCancel(job({ status: "completed" }))).toBe(false);
    expect(canViewResults(job({ status: "completed", days_done: 30 }), NOW)).toBe(true);
    expect(canViewResults(job({ status: "failed", days_done: 0 }), NOW)).toBe(false);
    expect(canViewResults(job({ status: "cancelled", days_done: 3 }), NOW)).toBe(true);
    expect(canViewResults(job({ status: "completed", expires_at: "2026-12-01T00:00:00Z" }), NOW)).toBe(false);
    expect(failureText(job({ status: "failed", error: { code: "baseline_unusable", day: "2026-11-01" } }))).toBe(
      "The baseline's statistics could not be used on 2026-11-01",
    );
    expect(failureText(job({ status: "failed", error: { code: "<b>new_code</b>" } }))).toBe("<b>new_code</b>");
    expect(createdText("2026-12-19T09:14:33Z")).toBe("12-19 09:14");
  });

  it("announces state changes once", () => {
    expect(changeAnnouncement(job(), job())).toBeNull();
    expect(changeAnnouncement(undefined, job({ status: "completed" }))).toBeNull();
    expect(changeAnnouncement(job({ status: "running" }), job({ status: "completed" }))).toBe("Job 2026-11-01 – 2026-11-30 completed");
    expect(changeAnnouncement(job({ status: "running" }), job({ status: "failed", error: { code: "day_failed" } }))).toBe(
      "Job 2026-11-01 – 2026-11-30 failed: The day kept failing after retries",
    );
  });

  it("start error texts and roles", () => {
    expect(startErrorText(429)).toMatch(/3 jobs waiting/);
    expect(startErrorText(409)).toMatch(/not ready/);
    expect(startErrorText(404)).toMatch(/not found/);
    expect(startErrorText(403)).toMatch(/cannot start or cancel/);
    expect(startErrorText(500)).toMatch(/could not be reached/);
    expect(canEdit("viewer")).toBe(false);
    expect(canEdit("billing_admin")).toBe(false);
    expect(canEdit("ml_engineer")).toBe(true);
    expect(canEdit(undefined)).toBe(true);
  });

  it("a job's results: reprocess_job_id and resolution, never a window", () => {
    const r = buildDriftRequest({ ...initialFormState, modelId: "m", versionId: "v", metrics: ["psi"] }, "job-1");
    expect(r.query).toEqual({ reprocess_job_id: "job-1", resolution: "1d", metric_type: ["psi"] });
  });

  it("Task 39B: a job takes only a ready static baseline; a rolling one shows its window's length", () => {
    const b = (over: Partial<BaselineSummary>): BaselineSummary => ({
      id: B, model_version_id: "v", type: "static", stats_status: "ready", created_at: "2026-12-18T08:00:00Z", ...over });
    const rolling = b({ type: "rolling", rolling_window_config: { days: 30 } });
    expect([b({}), b({ stats_status: "pending" }), rolling].map(canReprocessWith)).toEqual([true, false, false]);
    expect(baselineLabel(rolling)).toBe("bbbbbbbb… · rolling, last 30 days · ready · 2026-12-18");
    expect(baselineLabel(b({}))).toBe("bbbbbbbb… · static · ready · 2026-12-18");
  });
});
