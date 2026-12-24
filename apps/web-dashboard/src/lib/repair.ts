// Pure helpers of the Repair view (Task 43, ADR-0035).
import type { ModelVersion, Repair, RepairCandidate, RepairResult } from "../api/client";
import { dayCount, MAX_DAYS, utcDay } from "./reprocess";
import { LAST_DAY_PROBLEM } from "./time";

export const REPAIR_POLL_MS = 5_000;

export type CandidateName = RepairCandidate["name"];
type Task = RepairResult["task"];

export interface Target {
  label: string;
  task: Task;
}

/** The outputs whose correct answers can be known (the version's performance_spec). */
export function targetsOf(v: Pick<ModelVersion, "performance_spec">): Target[] {
  return (v.performance_spec?.targets ?? []).map((t) => ({ label: t.label, task: t.task }));
}

/** Only an owner or admin may change the setting; undefined in development (the server decides). */
export const canAllowTraining = (role: string | undefined): boolean => role === undefined || role === "owner" || role === "admin";

/** What a mistake can cost, per kind of answer. */
export const COSTS: Record<Task, { name: string; label: string }[]> = {
  binary: [
    { name: "missed_yes", label: "Cost of a missed “yes”" },
    { name: "false_yes", label: "Cost of a wrong “yes”" },
  ],
  multiclass: [{ name: "wrong", label: "Cost of a wrong prediction" }],
  regression: [{ name: "per_unit_off", label: "Cost per unit of error" }],
};

export interface RepairForm {
  from: string;
  to: string;
  target: string;
  /** Null: every kind of mistake counts the same. */
  costs: Record<string, string> | null;
}

export const initialRepairForm = (now: Date): RepairForm => ({ from: utcDay(now, -29), to: utcDay(now), target: "", costs: null });

/** The costs as numbers, or null when one is missing or wrong. */
export function costNumbers(task: Task, costs: Record<string, string>): Record<string, number> | null {
  const out: Record<string, number> = {};
  for (const { name } of COSTS[task]) {
    const text = (costs[name] ?? "").trim();
    const n = Number(text);
    if (text === "" || !Number.isFinite(n) || n < 0) return null;
    out[name] = n;
  }
  return Object.values(out).some((n) => n > 0) ? out : null;
}

/** Why Try to repair is disabled, or null when the request may be sent. */
export function repairProblem(f: RepairForm, target: Target | undefined, now: Date): string | null {
  if (!target) return "Select an output.";
  const n = dayCount(f.from, f.to);
  if (n === null) return "Enter both dates.";
  if (n < 1) return "The start date must not be after the end date.";
  if (f.to > utcDay(now)) return LAST_DAY_PROBLEM;
  if (n > MAX_DAYS) return `The maximum period is ${MAX_DAYS} days.`;
  if (f.costs && !costNumbers(target.task, f.costs)) return "Enter each cost as a number of 0 or more. At least one must be above 0.";
  return null;
}

export const isOpenRepair = (r: Repair): boolean => r.status === "pending" || r.status === "running";

export const REPAIR_STATE: Record<Repair["status"], string> = { pending: "Waiting", running: "In progress", completed: "Completed", failed: "Failed" };

const FAILURE: Record<NonNullable<Repair["error_code"]>, string> = {
  not_enough_rows: "At least 1,000 rows with correct answers are required.",
  not_enough_days: "Correct answers from at least 5 different days are required.",
  not_enough_per_group: "Each outcome requires at least 50 rows.",
  one_answer_only: "All correct answers are identical.",
  no_usable_inputs: "None of the inputs can be used for training.",
  too_many_groups: "More than 50 different outcomes are not supported.",
  file_mismatch: "The new model file did not pass validation and was deleted.",
  too_large: "The data or the model file is too large. Please select a shorter period.",
  training_off: "Training was disabled.",
  archive_unreadable: "The stored data could not be read.",
  worker_lost: "The repair was interrupted. Please try again.",
  internal: "An unexpected error occurred. Please try again.",
};

export const repairFailure = (r: Repair): string => (r.error_code && FAILURE[r.error_code]) || FAILURE.internal;

export const CANDIDATE: Record<CandidateName, string> = {
  current: "Current model",
  quick_fix: "Adjusted model",
  new_model: "New model",
  simple_guess: "Constant answer",
};

/** One line of the list: what the repair found and what was decided. */
export function foundText(r: Repair): string {
  if (r.status === "failed") return repairFailure(r);
  if (r.status !== "completed") return "";
  if (r.decision === "approved") return `${CANDIDATE[r.chosen ?? "new_model"]} approved`;
  const found = r.best ? `${CANDIDATE[r.best]} performs better` : "No better model found";
  return r.decision === "rejected" ? `${found}; rejected` : found;
}

const whole = new Intl.NumberFormat("en-US", { maximumFractionDigits: 0 });
const fine = new Intl.NumberFormat("en-US", { maximumSignificantDigits: 3 });
const percent = new Intl.NumberFormat("en-US", { style: "percent", maximumFractionDigits: 1 });

/** Large numbers without decimals, small ones with three digits that matter. */
export const amount = (n: number): string => (Math.abs(n) >= 1000 ? whole : fine).format(n);

interface Measure {
  key: string;
  name: string;
  show: (n: number) => string;
}

const COST: Measure = { key: "cost_per_row", name: "Cost per row", show: amount };
const MEASURES: Record<Task, Measure[]> = {
  binary: [
    { key: "accuracy", name: "Accuracy", show: (n) => percent.format(n) },
    { key: "macro_f1", name: "Balanced score (0–100)", show: (n) => fine.format(n * 100) },
    { key: "missed_yes", name: "Missed “yes” cases", show: amount },
    { key: "false_yes", name: "Wrong “yes” cases", show: amount },
    COST,
  ],
  multiclass: [
    { key: "accuracy", name: "Accuracy", show: (n) => percent.format(n) },
    { key: "macro_f1", name: "Balanced score (0–100)", show: (n) => fine.format(n * 100) },
    COST,
  ],
  regression: [{ key: "mae", name: "Average error", show: amount }, { key: "rmse", name: "Root mean square error", show: amount }, COST],
};

/** The comparison's rows; the first one is the measure that decides. */
export function comparison(r: RepairResult): { name: string; decides: boolean; values: string[] }[] {
  return MEASURES[r.task]
    .filter((m) => r.candidates.some((c) => c.metrics[m.key] !== undefined))
    .map((m) => ({
      name: m.name,
      decides: m.key === r.measure,
      values: r.candidates.map((c) => (c.metrics[m.key] === undefined ? "–" : m.show(c.metrics[m.key]!))),
    }))
    .sort((a, b) => Number(b.decides) - Number(a.decides));
}

export const betterOnes = (r: RepairResult): RepairCandidate[] => r.candidates.filter((c) => c.better);

/** The result in one sentence. */
export function headline(r: RepairResult): string {
  if (!r.best) return "No better model was found. Keep the current model.";
  const m = MEASURES[r.task].find((x) => x.key === r.measure)!;
  const of = (name: CandidateName) => m.show(r.candidates.find((c) => c.name === name)?.metrics[r.measure] ?? NaN);
  return `The ${CANDIDATE[r.best].toLowerCase()} performs better: ${of(r.best)} compared with ${of("current")}.`;
}

export const measureHelp = (r: RepairResult): string =>
  r.measure === "macro_f1"
    ? "The balanced score is decisive; higher is better."
    : r.measure === "mae"
      ? "The average error is decisive; lower is better."
      : "The cost per row is decisive; lower is better.";

/** What the owner of the model has to change in their own system. */
export function howToUse(r: RepairResult, chosen: CandidateName): string {
  const c = r.candidates.find((x) => x.name === chosen);
  if (chosen === "quick_fix" && c?.cut_off !== undefined) return `In your system, answer “yes” when the score is ${c.cut_off} or higher.`;
  if (chosen === "quick_fix" && c?.add !== undefined) return c.add < 0 ? `In your system, subtract ${amount(-c.add)} from every answer.` : `In your system, add ${amount(c.add)} to every answer.`;
  return "Download the file and replace the model in your system.";
}

const LEFT_OUT: Record<RepairResult["left_out"][number]["reason"], string> = {
  always_the_same: "constant value",
  no_common_words: "no recurring words",
  unsupported: "lists are not supported",
};

export const leftOutText = (r: RepairResult): string => r.left_out.map((x) => `${x.name} (${LEFT_OUT[x.reason]})`).join(", ");

/** A free name for the next version: v1 becomes v2, "spring" becomes "spring-2". */
export function nextLabel(label: string, taken: string[]): string {
  const m = /^(.*?)(\d{1,9})$/.exec(label);
  const base = m ? m[1]! : `${label}-`;
  let n = m ? Number(m[2]) + 1 : 2;
  while (taken.includes(`${base}${n}`)) n += 1;
  return `${base}${n}`;
}

export const modelFileName = (label: string): string => `${label.replace(/[^A-Za-z0-9._-]+/g, "-") || "model"}.onnx`;

export function repairErrorText(status: number): string {
  switch (status) {
    case 400:
      return "The request was not accepted.";
    case 403:
      return "Your role does not permit this action.";
    case 404:
      return "The repair was not found.";
    case 409:
      return "This action is currently not possible.";
    case 410:
      return "The file has expired.";
    case 429:
      return "Three repairs are already waiting. Please wait for one to finish.";
    default:
      return "The service could not be reached. Please try again.";
  }
}
