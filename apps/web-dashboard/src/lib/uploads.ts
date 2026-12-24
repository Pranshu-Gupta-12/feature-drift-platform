// Uploading a file from the Models view (Task 39E, ADR-0033), without React:
// link → storage → register → wait for the rows; for normal data then also
// wait for the archive and make a static baseline from it.
import type { ApiResult, Baseline, UploadFile, UploadJob, UploadFormat } from "../api/client";
import type { PutResult } from "../api/upload";

/** The live comparison groups rows by the 5 minutes they arrive in. */
const WINDOW_MS = 5 * 60_000;
/** The archive writes rows at most about a minute after they arrive. */
export const ARCHIVE_WAIT_MS = 65_000;
const AGAIN_MS = 30_000;
const TRIES = 6;
const POLL_MS = 3_000;
const MAX_MISSES = 20;
const MAX_BASELINE_POLLS = 100;
/** The statistics use at most this many rows. */
const MAX_STATS_ROWS = 1_000_000;

/** The statistics worker's reasons that only mean "not archived yet". */
const NOT_ARCHIVED = ["no archive files under reference_pointer", "no archived rows of this model version under reference_pointer"];

export interface UploadApi {
  createFile(format: UploadFormat, size: number): Promise<ApiResult<UploadFile>>;
  put(link: string, file: Blob): Promise<PutResult>;
  register(pointer: string): Promise<ApiResult<{ batch_job_id: string }>>;
  job(id: string): Promise<ApiResult<UploadJob>>;
  createBaseline(pointer: string): Promise<ApiResult<Baseline>>;
  baseline(id: string): Promise<ApiResult<Baseline>>;
}

export type Step = "sending" | "checking" | "saving" | "learning";
export const STEP_TEXT: Record<Step, string> = {
  sending: "Sending the file…",
  checking: "Checking the rows…",
  saving: "Rows accepted. Waiting about a minute until they are saved…",
  learning: "Working out what normal looks like…",
};

export type Outcome =
  | { kind: "done"; job: UploadJob }
  | { kind: "failed"; text: string; job?: UploadJob }
  | { kind: "signed-out" }
  | { kind: "stopped" };

export interface Run {
  signal: AbortSignal;
  onStep(step: Step, job?: UploadJob): void;
  /** Tests only. */
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
}

const sleepFor = (ms: number, signal: AbortSignal) =>
  new Promise<void>((done) => {
    const t = setTimeout(done, ms);
    signal.addEventListener("abort", () => (clearTimeout(t), done()), { once: true });
  });

export const fileFormat = (name: string): UploadFormat | null => (/\.csv$/i.test(name) ? "csv" : /\.parquet$/i.test(name) ? "parquet" : null);

const JOB_ERROR: Record<string, string> = {
  unreadable_file: "The file could not be read. Save it again as CSV (UTF-8) or Parquet.",
  invalid_columns: "The columns do not match this version. Compare them with the header line above.",
  too_many_rows: "The file has too many rows. Split it into smaller files.",
  model_version_unavailable: "This version no longer accepts data.",
};

function errorText(r: { kind: "error"; status: number; messages: string[] } | { kind: "network" }): string {
  if (r.kind === "network") return "The service could not be reached. Try again.";
  switch (r.status) {
    case 400:
      return `The file was not accepted: ${r.messages.join("; ") || "the request was rejected (400)"}.`;
    case 403:
      return "Your role cannot upload files.";
    case 404:
      return "This version was not found.";
    case 429:
      return "Too many files are still being processed. Wait for one to finish.";
    case 503:
      return "File uploads are not switched on here, or are unavailable. Try again later.";
    default:
      return "The service could not be reached. Try again.";
  }
}

const passing = (r: ApiResult<unknown>) => r.kind === "network" || (r.kind === "error" && r.status >= 500);
const signedOut = (r: ApiResult<unknown>) => r.kind === "error" && r.status === 401;

/** The rows a baseline's statistics hold: every accepted row has every column, so one column's counts add up to them. */
export function rowsUsed(b: Baseline): number | null {
  const features = (b.computed_stats as { features?: Record<string, { counts?: unknown }> } | undefined)?.features;
  const counts = Object.values(features ?? {})[0]?.counts;
  if (typeof counts !== "object" || counts === null) return null;
  return (Object.values(counts) as unknown[]).reduce<number>((n, c) => n + (typeof c === "number" ? c : 0), 0);
}

/** The end of the 5 minutes `iso` lies in. */
export const windowEnd = (iso: string): number => (Math.floor(Date.parse(iso) / WINDOW_MS) + 1) * WINDOW_MS;

/** Whole minutes from `now` until `at`, at least 1 while it lies ahead; 0 once it has passed. */
export const minutesUntil = (at: number, now: number): number => Math.max(0, Math.ceil((at - now) / 60_000));

/** Sends one file and waits until its rows are processed; `normal` also makes the baseline. */
export async function runUpload(api: UploadApi, file: File, normal: boolean, run: Run): Promise<Outcome> {
  const sleep = run.sleep ?? sleepFor;
  const failed = (r: ApiResult<unknown>, job?: UploadJob): Outcome =>
    signedOut(r) ? { kind: "signed-out" } : { kind: "failed", text: r.kind === "ok" ? "" : errorText(r), job };

  const format = fileFormat(file.name);
  if (!format) return { kind: "failed", text: "Choose a .csv or .parquet file." };
  if (file.size === 0) return { kind: "failed", text: "The file is empty." };

  run.onStep("sending");
  const link = await api.createFile(format, file.size);
  if (run.signal.aborted) return { kind: "stopped" };
  if (link.kind !== "ok") return failed(link);
  const put = await api.put(link.data.upload_url, file);
  if (run.signal.aborted) return { kind: "stopped" };
  if (put.kind !== "ok") {
    return { kind: "failed", text: put.kind === "refused" ? `The storage refused the file (${put.status}). Try again.` : "The file could not be sent to the storage. Try again; if it keeps failing, tell your administrator." };
  }
  const reg = await api.register(link.data.pointer);
  if (reg.kind !== "ok") return failed(reg);

  run.onStep("checking");
  let job: UploadJob | undefined;
  for (let misses = 0; ; ) {
    await sleep(POLL_MS, run.signal);
    if (run.signal.aborted) return { kind: "stopped" };
    const r = await api.job(reg.data.batch_job_id);
    if (r.kind === "ok") {
      misses = 0;
      job = r.data;
      run.onStep("checking", job);
      if (job.status === "completed" || job.status === "failed") break;
    } else if (!passing(r) || ++misses >= MAX_MISSES) return failed(r, job);
  }
  if (job.status === "failed") {
    return { kind: "failed", text: JOB_ERROR[job.error_code ?? ""] ?? "The file could not be processed. Upload it again.", job };
  }
  if (job.rows_accepted === 0) return { kind: "failed", text: "No row could be used.", job };
  if (!normal) return { kind: "done", job };
  if (!job.archive_prefix) return { kind: "failed", text: "The rows were accepted, but the place they are saved in is not known.", job };
  return learn(api, job, job.archive_prefix, run, sleep, failed);
}

/** Makes the baseline, again if the archive did not hold every accepted row yet. */
async function learn(
  api: UploadApi,
  job: UploadJob,
  pointer: string,
  run: Run,
  sleep: NonNullable<Run["sleep"]>,
  failed: (r: ApiResult<unknown>, job?: UploadJob) => Outcome,
): Promise<Outcome> {
  const want = Math.min(job.rows_accepted, MAX_STATS_ROWS);
  for (let i = 0; i < TRIES; i++) {
    run.onStep("saving", job);
    await sleep(i === 0 ? ARCHIVE_WAIT_MS : AGAIN_MS, run.signal);
    if (run.signal.aborted) return { kind: "stopped" };
    run.onStep("learning", job);
    const made = await api.createBaseline(pointer);
    if (made.kind !== "ok") {
      if (passing(made)) continue;
      return failed(made, job);
    }
    let b = made.data;
    for (let polls = 0; b.stats_status === "pending"; polls++) {
      if (polls >= MAX_BASELINE_POLLS) return { kind: "failed", text: "This is taking longer than usual. Reload the page later to see whether the normal data is ready.", job };
      await sleep(POLL_MS, run.signal);
      if (run.signal.aborted) return { kind: "stopped" };
      const r = await api.baseline(b.id);
      if (r.kind === "ok") b = r.data;
      else if (!passing(r)) return failed(r, job);
    }
    if (b.stats_status === "ready") {
      const n = rowsUsed(b);
      if (n === null || n >= want) return { kind: "done", job };
    } else if (!NOT_ARCHIVED.includes(b.stats_error ?? "")) {
      return { kind: "failed", text: `Normal could not be worked out from this file: ${b.stats_error ?? "unknown reason"}.`, job };
    }
  }
  return { kind: "failed", text: "The rows were accepted, but not all of them have been saved yet. Upload the file again in a few minutes.", job };
}
