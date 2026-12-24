// Pure helpers of the Models view (Task 39E, ADR-0033): a version's columns,
// the file they make, and the texts.
import type { BaselineSummary, Model, ModelVersion, VersionDraft } from "../api/client";

export type FieldType = "number" | "string" | "boolean" | "number-array";

export const TYPE_TEXT: Record<FieldType, string> = {
  number: "Number",
  string: "Text",
  boolean: "True or false",
  "number-array": "List of numbers (not compared)",
};

export interface Column {
  name: string;
  type: FieldType;
}
/** An output; `scored` measures accuracy once the correct answers are known. */
export interface Output extends Column {
  scored: boolean;
}

/** How each kind of output is scored (PerformanceTarget.task). */
const TASK = { number: "regression", boolean: "binary", string: "multiclass" } as const;

export const canScore = (t: FieldType): t is keyof typeof TASK => t !== "number-array";

const MAX_SCORED = 16;

function columnsProblem(what: string, columns: Column[]): string | null {
  if (columns.length === 0 || columns.some((c) => c.name.trim() === "")) return `Enter a name for every ${what}.`;
  if (new Set(columns.map((c) => c.name.trim())).size !== columns.length) return `Each ${what} must have a unique name.`;
  return null;
}

/** Why "Add version" is disabled, or null when the request may be sent. */
export function versionProblem(label: string, inputs: Column[], outputs: Output[]): string | null {
  if (label.trim() === "") return "Enter a version name.";
  const p = columnsProblem("input", inputs) ?? columnsProblem("output", outputs);
  if (p) return p;
  return outputs.filter((o) => o.scored && canScore(o.type)).length > MAX_SCORED ? `Accuracy can be measured for a maximum of ${MAX_SCORED} outputs.` : null;
}

export function versionDraft(label: string, inputs: Column[], outputs: Output[]): VersionDraft {
  const schema = (cs: Column[]) => Object.fromEntries(cs.map((c) => [c.name.trim(), c.type]));
  const targets = outputs.flatMap((o) => (o.scored && canScore(o.type) ? [{ label: o.name.trim(), task: TASK[o.type] }] : []));
  return {
    version_label: label.trim(),
    feature_schema: schema(inputs),
    prediction_schema: schema(outputs),
    ...(targets.length > 0 ? { performance_spec: { targets } } : {}),
  };
}

const cell = (s: string) => (/[",\r\n]/.test(s) ? `"${s.replaceAll('"', '""')}"` : s);

export interface FileColumns {
  /** The header line a CSV file must start with. */
  required: string;
  /** Columns that may be added: the correct answers. */
  answers: string;
}

export function fileColumns(v: ModelVersion): FileColumns {
  const outputs = Object.keys(v.prediction_schema ?? {});
  const list = (prefix: string, names: string[]) => names.map((n) => cell(`${prefix}.${n}`));
  return {
    required: [...list("features", Object.keys(v.feature_schema)), ...list("prediction", outputs)].join(","),
    answers: list("ground_truth", outputs).join(","),
  };
}

export const byName = (a: Model, b: Model) => a.name.localeCompare(b.name);
export const byLabel = (a: ModelVersion, b: ModelVersion) => a.version_label.localeCompare(b.version_label);

/** The baseline new data is compared with: the newest one that is ready (the list is newest first). */
export const currentBaseline = (list: BaselineSummary[]): BaselineSummary | undefined => list.find((b) => b.stats_status === "ready");

export function saveErrorText(what: "model" | "version", status: number): string {
  switch (status) {
    case 400:
      return "The request was not accepted.";
    case 403:
      return `Your role does not permit adding a ${what}.`;
    case 404:
      return "The model was not found.";
    case 409:
      return `A ${what} with this name already exists.`;
    default:
      return "The service could not be reached. Please try again.";
  }
}
