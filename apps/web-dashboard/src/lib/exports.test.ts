import { describe, expect, it } from "vitest";
import { exportErrorText, exportFileName, exportProblem, exportStateText } from "./exports";

const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";
const NOW = new Date("2026-12-24T10:00:00Z");

describe("Task 39D: results download helpers", () => {
  it.each([
    ["", "2026-12-01", "2026-12-24", "Select a model and a version above."],
    [VERSION, "", "2026-12-24", "Enter both dates."],
    [VERSION, "2026-12-24", "2026-12-23", "The start date must not be after the end date."],
    [VERSION, "2026-12-24", "2026-12-25", "The end date has not begun yet. Each day begins at 5:30 am IST."],
    [VERSION, "2025-12-23", "2026-12-24", "The maximum period is 366 days."],
    [VERSION, "2025-12-24", "2026-12-24", null],
    [VERSION, "2026-12-24", "2026-12-24", null],
  ])("%s %s to %s: %s", (v, from, to, want) => {
    expect(exportProblem(v, from, to, NOW)).toBe(want);
  });

  it("job states in plain words", () => {
    const j = { job_id: "x" };
    expect(exportStateText({ ...j, status: "completed", row_count: 1 })).toContain("(1 row)");
    expect(exportStateText({ ...j, status: "completed", row_count: 0 })).toContain("No results");
    expect(exportStateText({ ...j, status: "failed", error: "too_many_rows" })).toContain("select a shorter period");
    expect(exportStateText({ ...j, status: "failed", error: "<b>x</b>" })).toBe("The file could not be prepared. Please try again.");
    expect(exportStateText({ ...j, status: "expired" })).toContain("expired");
    expect(exportErrorText(429)).toContain("Three files");
    expect(exportErrorText(0)).toContain("could not be reached");
  });

  it("the file name says what is inside", () => {
    expect(exportFileName(VERSION, "1d", "2026-12-01", "2026-12-24")).toBe("drift-results-a1a1a1a1-daily-2026-12-01-to-2026-12-24.csv");
  });
});
