import { describe, expect, it } from "vitest";
import type { Repair, RepairResult } from "../api/client";
import { amount, canAllowTraining, comparison, costNumbers, foundText, headline, howToUse, initialRepairForm, leftOutText, modelFileName, nextLabel, repairFailure, repairProblem, targetsOf } from "./repair";

const NOW = new Date("2026-12-24T10:00:00Z");
const base = { rows: { used: 5000, learn: 3000, tune: 1000, test: 1000 }, days: { from: "2026-12-01", to: "2026-12-23", test_from: "2026-12-19T04:00:00Z" }, inputs: [], left_out: [] };
const yesNo: RepairResult = {
  ...base,
  task: "binary",
  measure: "macro_f1",
  best: "new_model",
  candidates: [
    { name: "current", metrics: { accuracy: 0.612, macro_f1: 0.43, missed_yes: 300, false_yes: 88 } },
    { name: "quick_fix", metrics: { accuracy: 0.7, macro_f1: 0.44, missed_yes: 1200, false_yes: 0 }, better: false, cut_off: 0.35 },
    { name: "new_model", metrics: { accuracy: 0.9, macro_f1: 0.861, missed_yes: 40, false_yes: 60 }, better: true, cut_off: 0.5 },
    { name: "simple_guess", metrics: { accuracy: 0.6, macro_f1: 0.38, missed_yes: 400, false_yes: 0 } },
  ],
};
const numbers: RepairResult = {
  ...base,
  task: "regression",
  measure: "mae",
  best: "quick_fix",
  candidates: [
    { name: "current", metrics: { mae: 93504.2, rmse: 100000 } },
    { name: "quick_fix", metrics: { mae: 24177.4, rmse: 30000 }, better: true, add: -80250 },
  ],
};

describe("repair helpers", () => {
  it("says what decided, in the measure that decides, and puts it first", () => {
    expect(headline(yesNo)).toBe("The new model performs better: 86.1 compared with 43.");
    expect(headline(numbers)).toBe("The adjusted model performs better: 24,177 compared with 93,504.");
    expect(headline({ ...yesNo, best: null })).toBe("No better model was found. Keep the current model.");
    expect(comparison(yesNo)[0]).toEqual({ name: "Balanced score (0–100)", decides: true, values: ["43", "44", "86.1", "38"] });
    expect(comparison(yesNo)[1]).toMatchObject({ name: "Accuracy", values: ["61.2%", "70%", "90%", "60%"] });
    expect(comparison(yesNo).map((m) => m.name)).not.toContain("Cost per row");
    const paid: RepairResult = { ...yesNo, measure: "cost_per_row", candidates: yesNo.candidates.map((c, i) => ({ ...c, metrics: { ...c.metrics, cost_per_row: i + 0.125 } })) };
    expect(comparison(paid)[0]).toMatchObject({ name: "Cost per row", decides: true });
    expect(headline(paid)).toBe("The new model performs better: 2.13 compared with 0.125.");
  });

  it("tells the user what to change in their own system", () => {
    expect(howToUse(yesNo, "quick_fix")).toContain("0.35 or higher");
    expect(howToUse(numbers, "quick_fix")).toContain("subtract 80,250");
    expect(howToUse(yesNo, "new_model")).toContain("Download the file");
  });

  it("checks the form: target, days, costs", () => {
    const f = { ...initialRepairForm(NOW), target: "bad" };
    const t = { label: "bad", task: "binary" as const };
    expect(f).toMatchObject({ from: "2026-11-25", to: "2026-12-24" });
    expect(repairProblem(f, t, NOW)).toBeNull();
    expect(repairProblem(f, undefined, NOW)).toMatch(/Select/);
    expect(repairProblem({ ...f, to: "" }, t, NOW)).toMatch(/both dates/);
    expect(repairProblem({ ...f, from: "2026-12-25" }, t, NOW)).toMatch(/start date/);
    expect(repairProblem({ ...f, to: "2026-12-25" }, t, NOW)).toMatch(/not begun yet/);
    expect(repairProblem({ ...f, from: "2026-09-01" }, t, NOW)).toMatch(/maximum period is 92/);
    expect(repairProblem({ ...f, costs: { missed_yes: "5" } }, t, NOW)).toMatch(/each cost/);
    expect(repairProblem({ ...f, costs: { missed_yes: "5", false_yes: "0" } }, t, NOW)).toBeNull();
    for (const bad of ["", " ", "-1", "a", "Infinity"]) expect(costNumbers("multiclass", { wrong: bad })).toBeNull();
    expect(costNumbers("binary", { missed_yes: "0", false_yes: "0" })).toBeNull();
    expect(costNumbers("regression", { per_unit_off: "0.5" })).toEqual({ per_unit_off: 0.5 });
  });

  it("describes a repair in the list", () => {
    const r = { id: "1", status: "completed", best: "new_model" } as Repair;
    expect(foundText(r)).toBe("New model performs better");
    expect(foundText({ ...r, best: undefined })).toBe("No better model found");
    expect(foundText({ ...r, decision: "rejected" })).toBe("New model performs better; rejected");
    expect(foundText({ ...r, decision: "approved", chosen: "quick_fix" })).toBe("Adjusted model approved");
    expect(foundText({ ...r, status: "failed", error_code: "not_enough_days" })).toMatch(/5 different days/);
    expect(repairFailure({ ...r, status: "failed", error_code: "brand_new" as never })).toMatch(/unexpected error/);
  });

  it("small things", () => {
    expect(nextLabel("v1", ["v1", "v2"])).toBe("v3");
    expect(nextLabel("spring", ["spring"])).toBe("spring-2");
    expect(modelFileName("v 2/ä")).toBe("v-2-.onnx");
    expect([amount(1234.5), amount(0.12345), amount(0)]).toEqual(["1,235", "0.123", "0"]);
    expect(leftOutText({ ...yesNo, left_out: [{ name: "id", reason: "no_common_words" }] })).toBe("id (no recurring words)");
    expect(["owner", "admin", undefined, "ml_engineer", "viewer"].map(canAllowTraining)).toEqual([true, true, true, false, false]);
    expect(targetsOf({ performance_spec: { targets: [{ label: "a", task: "regression" }] } })).toEqual([{ label: "a", task: "regression" }]);
    expect(targetsOf({})).toEqual([]);
  });
});
