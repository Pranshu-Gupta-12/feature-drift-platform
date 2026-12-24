import { describe, expect, it } from "vitest";
import type { Alert } from "../api/client";
import { canAcknowledge, canResolve, timeText, updateErrorText, valueText } from "./alerts";

const base = {
  id: "i",
  alert_rule_id: "r",
  triggered_at: "2026-12-20T10:15:00Z",
  resolved_at: null,
  severity: "warning",
  model_id: "m",
  model_version_id: "v",
  feature_name: "f",
  metric_type: "psi",
  breach_count: 1,
} as const;
const a = (over: Partial<Alert>): Alert => ({ ...base, status: "new", ...over }) as Alert;

describe("Task 33 alert helpers", () => {
  it("allowed actions per status", () => {
    expect([canAcknowledge(a({ status: "new" })), canResolve(a({ status: "new" }))]).toEqual([true, true]);
    expect([canAcknowledge(a({ status: "escalated" })), canResolve(a({ status: "escalated" }))]).toEqual([true, true]);
    expect([canAcknowledge(a({ status: "acknowledged" })), canResolve(a({ status: "acknowledged" }))]).toEqual([false, true]);
    expect([canAcknowledge(a({ status: "resolved" })), canResolve(a({ status: "resolved" }))]).toEqual([false, false]);
  });

  it("value, comparison and time texts", () => {
    expect(valueText(a({ last_observed_value: 0.123456, threshold_at_trigger: 0.1, comparison_at_trigger: "gt" }))).toBe("0.1235 (limit > 0.1)");
    expect(valueText(a({ last_observed_value: 12, threshold_at_trigger: 20, comparison_at_trigger: "lte" }))).toBe("12 (limit ≤ 20)");
    expect(valueText(a({ last_observed_value: 0.42 }))).toBe("0.42");
    expect(timeText("2026-12-20T10:15:59Z")).toBe("20 Dec, 3:45 pm");
    expect(timeText(null)).toBe("–");
    expect(updateErrorText(500)).toMatch(/could not be reached/);
  });
});
