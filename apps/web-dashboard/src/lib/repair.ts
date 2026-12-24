// Pure helpers of the Repair view (Task 43, ADR-0035).
import type { ModelVersion, Repair, RepairCandidate, RepairResult } from "../api/client";
import { dayCount, MAX_DAYS, utcDay } from "./reprocess";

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
    { name: "missed_yes", label: "Cost of answering no when it was yes" },
    { name: "false_yes", label: "Cost of answering yes when it was no" },
  ],
  multiclass: [{ name: "wrong", label: "Cost of one wrong answer" }],
  regression: [{ name: "per_unit_off", label: "Cost of being off by 1" }],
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
  if (!target) return "Choose what to repair.";
  const n = dayCount(f.from, f.to);
  if (n === null) return "Enter both days.";
  if (n < 1) return "The first day must not be after the last day.";
  if (f.to > utcDay(now)) return "The last day must not be after today (UTC).";
  if (n > MAX_DAYS) return `At most ${MAX_DAYS} days.`;
  if (f.costs && !costNumbers(target.task, f.costs)) return "Enter every cost as a number, 0 or more, not all 0.";
  return null;
}

export const isOpenRepair = (r: Repair): boolean => r.status === "pending" || r.status === "running";

export const REPAIR_STATE: Record<Repair["status"], string> = { pending: "Waiting", running: "Training and testing", completed: "Finished", failed: "Could not repair" };

const FAILURE: Record<NonNullable<Repair["error_code"]>, string> = {
  not_enough_rows: "Too few rows with a known correct answer. At least 1,000 are needed.",
  not_enough_days: "The correct answers cover too few days. Rows from at least 5 different days are needed.",
  not_enough_per_group: "One of the answers is too rare. Each needs at least 50 rows.",
  one_answer_only: "Every correct answer is the same, so there is nothing to learn.",
  no_usable_inputs: "None of the inputs can be used: they are always the same or never repeat.",
  too_many_groups: "There are more than 50 different answers.",
  file_mismatch: "The new model's file did not give the same answers as the trained model, so it was thrown away.",
  too_large: "There is too much data, or the new model's file is too large. Choose fewer days.",
  training_off: "Training on stored data was turned off.",
  archive_unreadable: "The stored data could not be read.",
  worker_lost: "The repair stopped several times. Try again.",
  internal: "Something went wrong. Try again.",
};

export const repairFailure = (r: Repair): string => (r.error_code && FAILURE[r.error_code]) || FAILURE.internal;

export const CANDIDATE: Record<CandidateName, string> = {
  current: "Current model",
  quick_fix: "Quick fix",
  new_model: "New model",
  simple_guess: "Always the same answer",
};

/** One line of the list: what the repair found and what was decided. */
export function foundText(r: Repair): string {
  if (r.status === "failed") return repairFailure(r);
  if (r.status !== "completed") return "";
  if (r.decision === "approved") return `${CANDIDATE[r.chosen ?? "new_model"]} approved`;
  const found = r.best ? `${CANDIDATE[r.best]} is better` : "No better model found";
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
    { key: "accuracy", name: "Right answers", show: (n) => percent.format(n) },
    { key: "macro_f1", name: "Balanced score, 0 to 100", show: (n) => fine.format(n * 100) },
    { key: "missed_yes", name: "Said no when it was yes", show: amount },
    { key: "false_yes", name: "Said yes when it was no", show: amount },
    COST,
  ],
  multiclass: [
    { key: "accuracy", name: "Right answers", show: (n) => percent.format(n) },
    { key: "macro_f1", name: "Balanced score, 0 to 100", show: (n) => fine.format(n * 100) },
    COST,
  ],
  regression: [{ key: "mae", name: "Average error", show: amount }, { key: "rmse", name: "Error, big mistakes count more", show: amount }, COST],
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
  if (!r.best) return "No better model found. Keep your current model.";
  const m = MEASURES[r.task].find((x) => x.key === r.measure)!;
  const of = (name: CandidateName) => m.show(r.candidates.find((c) => c.name === name)?.metrics[r.measure] ?? NaN);
  return `${CANDIDATE[r.best]}: ${of(r.best)} instead of ${of("current")}.`;
}

export const measureHelp = (r: RepairResult): string =>
  r.measure === "macro_f1"
    ? "The balanced score decides: every kind of answer counts the same, also a rare one. Higher is better."
    : r.measure === "mae"
      ? "The average error decides: how far an answer is from the correct one. Lower is better."
      : "The cost per row decides, from the costs you entered. Lower is better.";

/** What the owner of the model has to change in their own system. */
export function howToUse(r: RepairResult, chosen: CandidateName): string {
  const c = r.candidates.find((x) => x.name === chosen);
  if (chosen === "quick_fix" && c?.cut_off !== undefined) return `In your own system, answer yes when the score is ${c.cut_off} or more.`;
  if (chosen === "quick_fix" && c?.add !== undefined) return c.add < 0 ? `In your own system, subtract ${amount(-c.add)} from every answer.` : `In your own system, add ${amount(c.add)} to every answer.`;
  return "Download the file and put it into your own system in place of the old model.";
}

const LEFT_OUT: Record<RepairResult["left_out"][number]["reason"], string> = {
  always_the_same: "always the same",
  no_common_words: "its words hardly ever repeat",
  unsupported: "lists cannot be used",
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
      return "The request was rejected (400).";
    case 403:
      return "Your role cannot do this.";
    case 404:
      return "Not found.";
    case 409:
      return "This is not possible now.";
    case 410:
      return "The file has been deleted (after 30 days).";
    case 429:
      return "Three repairs are already waiting. Wait for one to finish.";
    default:
      return "The Model Registry could not be reached. Try again.";
  }
}
