import { describe, expect, it } from "vitest";
import type { AlertRule } from "../api/client";
import { conditionText, conditions, isTaken, limitProblem, reminders, reminderText, startValue, subjectsOf } from "./limits";

// Task 44 (ADR-0036): what may be limited, and how a limit reads. The
// measures and ranges are the alert rule service's (validation.go).

const rule = (over: Partial<AlertRule> = {}): AlertRule => ({
  id: "r1",
  model_version_id: "v1",
  feature_name: "amount",
  metric_type: "psi",
  threshold: 0.2,
  comparison: "gt",
  suppression_window: "24h",
  critical_threshold: null,
  critical_after: null,
  enabled: true,
  ...over,
});

describe("limits", () => {
  it("offers the measures that suit each input and each scored answer", () => {
    const subjects = subjectsOf({
      feature_schema: { amount: "number", shop: "string", card: "boolean", picture: "number-array" },
      performance_spec: {
        targets: [
          { label: "is_fraud", task: "binary", score: "p" },
          { label: "late", task: "binary" },
          { label: "topic", task: "multiclass" },
          { label: "price", task: "regression" },
        ],
      },
    });
    expect(subjects.map((s) => [s.group, s.name, s.measures.join(" ")])).toEqual([
      ["input", "amount", "psi ks"],
      ["input", "shop", "js_divergence chi_squared"],
      ["input", "card", "js_divergence chi_squared"],
      ["answer", "is_fraud", "accuracy f1 auc brier ece label_count cusum_accuracy cusum_f1 cusum_auc cusum_brier cusum_ece"],
      ["answer", "late", "accuracy f1 label_count cusum_accuracy cusum_f1"],
      ["answer", "topic", "accuracy macro_f1 label_count cusum_accuracy cusum_macro_f1"],
      ["answer", "price", "mae rmse bias label_count cusum_mae cusum_rmse"],
    ]);
  });

  it("raises an alert on the bad side of each measure", () => {
    expect(conditions("psi")).toEqual(["gt"]);
    expect(conditions("accuracy")).toEqual(["lt"]);
    expect(conditions("label_count")).toEqual(["lt"]);
    expect(conditions("mae")).toEqual(["gt"]);
    expect(conditions("cusum_accuracy")).toEqual(["gte"]);
    expect(conditions("bias")).toEqual(["gt", "lt"]);
  });

  it("starts at 0.2 for PSI and 5 for a change signal, empty for the rest", () => {
    expect([startValue("psi"), startValue("cusum_mae"), startValue("js_divergence"), startValue("accuracy")]).toEqual(["0.2", "5", "", ""]);
  });

  it("accepts only numbers in the measure's range", () => {
    expect(limitProblem("psi", "")).toBe("Enter a limit.");
    expect(limitProblem("psi", "abc")).toBe("Enter a limit.");
    expect(limitProblem("psi", "-0.1")).toBe("Enter a value of 0 or more.");
    expect(limitProblem("psi", "3")).toBeNull();
    expect(limitProblem("accuracy", "80")).toBe("Enter a value from 0 to 1.");
    expect(limitProblem("js_divergence", "1")).toBeNull();
    expect(limitProblem("bias", "-4")).toBeNull();
  });

  it("offers days for accuracy and hours for drift, and keeps an unusual stored value", () => {
    expect(reminders("psi").map((r) => r.value)).toEqual(["1h", "6h", "24h", "168h"]);
    expect(reminders("accuracy").map((r) => r.value)).toEqual(["1d", "7d", "30d"]);
    expect(reminders("psi", "30m").map((r) => r.value)).toEqual(["30m", "1h", "6h", "24h", "168h"]);
    expect(reminders("psi", "24h")).toHaveLength(4);
  });

  it("says a limit in words", () => {
    expect(conditionText(rule())).toBe("Above 0.2");
    expect(conditionText(rule({ comparison: "gte", threshold: 5 }))).toBe("At least 5");
    expect(conditionText(rule({ comparison: "lt", threshold: 0.8 }))).toBe("Below 0.8");
    expect(conditionText(rule({ comparison: "lte" }))).toBe("At most 0.2");
    expect(reminderText("24h")).toBe("Every 24 hours");
    expect(reminderText("1h")).toBe("Every hour");
    expect(reminderText("30m")).toBe("Every 30 minutes");
    expect(reminderText("1d")).toBe("Every day");
    expect(reminderText(null)).toBe("Default");
  });

  it("finds a limit that is already set for the same input, measure and side", () => {
    const list = [rule(), rule({ feature_name: "price", metric_type: "bias", comparison: "lt" })];
    expect(isTaken(list, { feature_name: "amount", metric_type: "psi", comparison: "gt" })).toBe(true);
    expect(isTaken(list, { feature_name: "amount", metric_type: "ks", comparison: "gt" })).toBe(false);
    expect(isTaken(list, { feature_name: "price", metric_type: "bias", comparison: "gt" })).toBe(false);
  });
});
