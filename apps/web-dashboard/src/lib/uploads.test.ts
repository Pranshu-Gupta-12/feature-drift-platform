import { describe, expect, it, vi } from "vitest";
import type { ApiResult, Baseline, UploadJob } from "../api/client";
import { ARCHIVE_WAIT_MS, fileFormat, minutesUntil, rowsUsed, runUpload, windowEnd, type Step, type UploadApi } from "./uploads";

const PREFIX = "s3://raw/tenant_id=t/date=2026-12-24/";
const ok = <T>(data: T): ApiResult<T> => ({ kind: "ok", data });
const err = (status: number, ...messages: string[]) => ({ kind: "error" as const, status, messages });
const job = (over: Partial<UploadJob> = {}): UploadJob => ({
  batch_job_id: "j1", model_id: "m", model_version_id: "v", status: "completed", rows_accepted: 10, rows_rejected: 0, errors: [], error_code: null,
  created_at: "2026-12-24T10:00:00Z", started_at: "2026-12-24T10:00:01Z", finished_at: "2026-12-24T10:00:05Z", archive_prefix: PREFIX, ...over,
});
const ready = (n: number, id = "b"): Baseline => ({ id, stats_status: "ready", computed_stats: { format_version: 1, features: { age: { feature_type: "numeric", bin_edges: [0, 1, 2], counts: [n - 1, 1] } } } });
const file = (name = "data.csv", body = "features.age\n1\n") => new File([body], name);

function setup(over: Partial<UploadApi> = {}) {
  const steps: Step[] = [];
  const waits: number[] = [];
  const ctl = new AbortController();
  const api = {
    createFile: vi.fn(async () => ok({ pointer: "s3://up/x.csv", upload_url: "https://store.test/x", expires_at: "" })),
    put: vi.fn(async () => ({ kind: "ok" as const })),
    register: vi.fn(async () => ok({ batch_job_id: "j1" })),
    job: vi.fn(async () => ok(job())),
    createBaseline: vi.fn(async () => ok<Baseline>({ id: "b", stats_status: "pending" })),
    baseline: vi.fn(async () => ok(ready(10))),
    ...over,
  };
  const go = (normal: boolean, f = file()) =>
    runUpload(api as UploadApi, f, normal, {
      signal: ctl.signal,
      onStep: (s) => {
        if (steps[steps.length - 1] !== s) steps.push(s);
      },
      sleep: async (ms) => void waits.push(ms),
    });
  return { api, go, steps, waits, ctl };
}

describe("uploads: one file", () => {
  it("new data: link of the exact size, the file, the pointer, the job; no baseline", async () => {
    const pending = [ok(job({ status: "pending", rows_accepted: 0 })), err(503), ok(job())];
    const { api, go, steps } = setup({ job: vi.fn(async () => pending.shift()!) });
    const f = file();
    expect(await go(false, f)).toEqual({ kind: "done", job: job() });
    expect(api.createFile).toHaveBeenCalledWith("csv", f.size);
    expect(api.put).toHaveBeenCalledWith("https://store.test/x", f);
    expect(api.register).toHaveBeenCalledWith("s3://up/x.csv");
    expect(api.createBaseline).not.toHaveBeenCalled();
    expect(steps).toEqual(["sending", "checking"]);
  });

  it("normal data: waits for the archive, then makes a baseline from the job's own place", async () => {
    const { api, go, steps, waits } = setup();
    expect((await go(true)).kind).toBe("done");
    expect(steps).toEqual(["sending", "checking", "saving", "learning"]);
    expect(waits).toContain(ARCHIVE_WAIT_MS);
    expect(vi.mocked(api.createBaseline).mock.calls).toEqual([[PREFIX]]);
  });

  it("normal data: makes the baseline again while rows are missing from the archive", async () => {
    const answers: Baseline[] = [
      { id: "b1", stats_status: "failed", stats_error: "no archive files under reference_pointer" },
      { id: "b2", stats_status: "failed", stats_error: "no archived rows of this model version under reference_pointer" },
      ready(9, "b3"),
      ready(12, "b4"), // more is fine: a block may be sent twice
    ];
    const { api, go } = setup({ createBaseline: vi.fn(async () => ok(answers.shift()!)) });
    expect((await go(true)).kind).toBe("done");
    expect(api.createBaseline).toHaveBeenCalledTimes(4);
  });

  it("normal data: never calls an incomplete baseline ready; gives up after six tries", async () => {
    const { api, go } = setup({ createBaseline: vi.fn(async () => ok(ready(9))) });
    const r = await go(true);
    expect(r).toMatchObject({ kind: "failed", text: expect.stringContaining("Not all rows have been saved") });
    expect(api.createBaseline).toHaveBeenCalledTimes(6);
  });

  it("normal data: above a million rows the statistics hold only a million", async () => {
    const { go } = setup({ job: vi.fn(async () => ok(job({ rows_accepted: 1_500_000 }))), baseline: vi.fn(async () => ok(ready(1_000_000))) });
    expect((await go(true)).kind).toBe("done");
  });

  it("another reason is shown, not retried", async () => {
    const { api, go } = setup({ createBaseline: vi.fn(async () => ok<Baseline>({ id: "b", stats_status: "failed", stats_error: "age: no values" })) });
    expect(await go(true)).toMatchObject({ kind: "failed", text: "The baseline could not be prepared: age: no values." });
    expect(api.createBaseline).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["another file type", {}, file("data.xlsx"), "Select a .csv or .parquet file."],
    ["an empty file", {}, file("data.csv", ""), "The file is empty."],
    ["uploads switched off", { createFile: async () => err(503) }, file(), "File uploads are currently unavailable"],
    ["a role that may not", { createFile: async () => err(403) }, file(), "Your role does not permit uploading files."],
    ["too large", { createFile: async () => err(400, "size_bytes: size_bytes must be from 1 to 5") }, file(), "size_bytes must be from 1 to 5"],
    ["storage not reachable", { put: async () => ({ kind: "network" as const }) }, file(), "could not be uploaded"],
    ["storage refuses", { put: async () => ({ kind: "refused" as const, status: 403 }) }, file(), "The file was not accepted by the storage (403)"],
    ["wrong columns", { job: async () => ok(job({ status: "failed" as const, error_code: "invalid_columns", rows_accepted: 0 })) }, file(), "The columns do not match this version."],
    ["no usable row", { job: async () => ok(job({ rows_accepted: 0, rows_rejected: 3 })) }, file(), "No rows were accepted."],
    ["the service gone for good", { job: async () => ({ kind: "network" as const }) }, file(), "could not be reached"],
  ])("says what went wrong: %s", async (_name, over, f, text) => {
    const { api, go } = setup(over as Partial<UploadApi>);
    expect(await go(true, f)).toMatchObject({ kind: "failed", text: expect.stringContaining(text) });
    expect(api.createBaseline).not.toHaveBeenCalled();
  });

  it("a 401 ends the session; leaving the page stops the work", async () => {
    expect(await setup({ register: async () => err(401) }).go(true)).toEqual({ kind: "signed-out" });
    const s = setup();
    vi.mocked(s.api.job).mockImplementation(async () => {
      s.ctl.abort();
      return ok(job());
    });
    expect(await s.go(true)).toEqual({ kind: "stopped" });
    expect(s.api.createBaseline).not.toHaveBeenCalled();
  });

  it("formats, row counts and the 5-minute groups", () => {
    expect([fileFormat("a.CSV"), fileFormat("a.parquet"), fileFormat("csv")]).toEqual(["csv", "parquet", null]);
    expect(rowsUsed(ready(10))).toBe(10);
    expect(rowsUsed({ id: "b", stats_status: "ready", computed_stats: { features: { c: { counts: { x: 2, y: 3 } } } } })).toBe(5);
    expect(rowsUsed({ id: "b", stats_status: "ready", computed_stats: { features: {} } })).toBeNull();
    const at = Date.parse("2026-12-24T10:05:00Z");
    expect(windowEnd("2026-12-24T10:03:10Z")).toBe(at);
    expect(windowEnd("2026-12-24T10:00:00Z")).toBe(at);
    expect([minutesUntil(at, at - 61_000), minutesUntil(at, at - 1), minutesUntil(at, at), minutesUntil(at, at + 1)]).toEqual([2, 1, 0, 0]);
  });
});
