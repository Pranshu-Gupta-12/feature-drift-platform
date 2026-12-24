// The dashboard's only route to the API: the OpenAPI-GENERATED client
// (src/api/generated, @hey-api/openapi-ts) and its generated operations
// (ADR-0004): getDriftTimeSeries (Query Service), since Task 32
// (ADR-0022) the four reprocess-job operations (Model Registry) and
// listBaselines (Baseline Service), and since Task 33 (ADR-0023)
// listAlerts and updateAlert (Alert Rule Service), and since Task 39D
// (ADR-0032) the three drift export operations (Query Service). The only other requests are the API
// Gateway's browser-login endpoints in ./session.ts (Task 24).
import { createClient } from "./generated/client";
import {
  cancelReprocessJob,
  downloadDriftExport,
  exportDriftResults,
  getDriftExport,
  getDriftTimeSeries,
  getReprocessJob,
  listAlerts,
  listBaselines,
  listReprocessJobs,
  triggerReprocess,
  updateAlert,
} from "./generated/sdk.gen";
import type {
  Alert,
  AlertList,
  BaselineList,
  BaselineSummary,
  DriftExportRequest,
  DriftTimeSeries,
  ExportJob as GeneratedExportJob,
  GetDriftTimeSeriesData,
  ListAlertsData,
  ReprocessJob,
  ReprocessJobList,
  ValidationError,
} from "./generated/types.gen";

export type { Alert, AlertList, BaselineList, BaselineSummary, DriftExportRequest, DriftTimeSeries, ReprocessJob, ReprocessJobList };
/** An export job as the client accepts it: always with its id and status. */
export type ExportJob = GeneratedExportJob & Required<Pick<GeneratedExportJob, "job_id" | "status">>;
export type AlertQuery = NonNullable<ListAlertsData["query"]>;
export type DriftQuery = NonNullable<GetDriftTimeSeriesData["query"]>;
export type MetricType = NonNullable<DriftQuery["metric_type"]>[number];
export type Resolution = NonNullable<DriftQuery["resolution"]>;

/** The outcome of one API call. */
export type ApiResult<T> = { kind: "ok"; data: T } | { kind: "error"; status: number; messages: string[] } | { kind: "network" };

export type DriftResult = { kind: "ok"; series: DriftTimeSeries[] } | { kind: "error"; status: number; messages: string[] } | { kind: "network" };

/**
 * The API base: "/v1" on the page's own origin. In development the Vite
 * dev server proxies /v1 to the Query Service; in production the API
 * Gateway serves /v1 (EDD §11). The contract's placeholder server URL is
 * never used.
 */
export function apiBaseUrl(): string {
  return new URL("/v1", window.location.origin).toString();
}

/**
 * One generated client per call. With a token (development only), the
 * auth hook answers ONLY for the bearer scheme, so exactly one credential
 * (Authorization: Bearer) is sent. With no token (production), no
 * Authorization header is sent at all: the browser sends the API Gateway's
 * session cookie with the same-origin request, and the gateway allows
 * exactly one kind of credential. API keys are a machine credential and are
 * never used by the dashboard.
 */
function apiClient(token: string) {
  return createClient({
    baseUrl: apiBaseUrl(),
    // Resolved per request so tests (and the browser) use the current fetch.
    fetch: (input: RequestInfo | URL, init?: RequestInit) => globalThis.fetch(input, init),
    auth: (auth) => (auth.type === "http" && auth.scheme === "bearer" && token !== "" ? token : undefined),
  });
}

type Raw = { data?: unknown; error?: unknown; response?: Response };

/** Maps a generated call's result: `ok` only for the expected status and a body `isData` accepts. */
async function settle<T>(call: Promise<Raw>, okStatus: number, isData: (d: unknown) => d is T): Promise<ApiResult<T>> {
  let res: Raw;
  try {
    res = await call;
  } catch {
    return { kind: "network" };
  }
  const status = res.response?.status ?? 0;
  if (status === 0) {
    return { kind: "network" };
  }
  if (status === okStatus && isData(res.data)) {
    return { kind: "ok", data: res.data };
  }
  return { kind: "error", status, messages: errorMessages(res.error) };
}

const isObject = (d: unknown): d is Record<string, unknown> => typeof d === "object" && d !== null;
const isSeriesList = (d: unknown): d is DriftTimeSeries[] => Array.isArray(d);
const isJob = (d: unknown): d is ReprocessJob => isObject(d) && typeof d.id === "string" && typeof d.status === "string";
const isJobList = (d: unknown): d is ReprocessJobList => isObject(d) && Array.isArray(d.jobs);
const isBaselineList = (d: unknown): d is BaselineList => isObject(d) && Array.isArray(d.baselines);
const isAlertList = (d: unknown): d is AlertList => isObject(d) && Array.isArray(d.alerts);
const isAlert = (d: unknown): d is Alert => isObject(d) && typeof d.id === "string" && typeof d.status === "string";

/** GET …/drift through the generated getDriftTimeSeries. */
export async function fetchDrift(path: { id: string; version_id: string }, query: DriftQuery, token: string): Promise<DriftResult> {
  const r = await settle(getDriftTimeSeries({ client: apiClient(token), path, query }), 200, isSeriesList);
  return r.kind === "ok" ? { kind: "ok", series: r.data } : r;
}

export type VersionPath = { id: string; version_id: string };

/** POST …/reprocess (Task 28): 202 with the new job. */
export function startReprocess(path: VersionPath, body: { baseline_id: string; from: string; to: string }, token: string): Promise<ApiResult<ReprocessJob>> {
  return settle(triggerReprocess({ client: apiClient(token), path, body }), 202, isJob);
}

/** GET …/reprocess-jobs: one page, newest first. */
export function fetchJobs(path: VersionPath, query: { limit: number; cursor?: string }, token: string): Promise<ApiResult<ReprocessJobList>> {
  return settle(listReprocessJobs({ client: apiClient(token), path, query }), 200, isJobList);
}

/** GET /reprocess-jobs/{id}. */
export function fetchJob(id: string, token: string): Promise<ApiResult<ReprocessJob>> {
  return settle(getReprocessJob({ client: apiClient(token), path: { id } }), 200, isJob);
}

/** POST /reprocess-jobs/{id}/cancel: 202 with the job. */
export function cancelJob(id: string, token: string): Promise<ApiResult<ReprocessJob>> {
  return settle(cancelReprocessJob({ client: apiClient(token), path: { id } }), 202, isJob);
}

/** GET …/baselines (Task 32): one page, newest first, without statistics. */
export function fetchBaselines(path: VersionPath, query: { limit: number }, token: string): Promise<ApiResult<BaselineList>> {
  return settle(listBaselines({ client: apiClient(token), path, query }), 200, isBaselineList);
}

/** GET /alerts (Task 33): one page of the tenant's alerts, newest first. */
export function fetchAlerts(query: AlertQuery, token: string): Promise<ApiResult<AlertList>> {
  return settle(listAlerts({ client: apiClient(token), query }), 200, isAlertList);
}

/** PATCH /alerts/{id} (Task 33): acknowledge or resolve. */
export function changeAlert(id: string, status: "acknowledged" | "resolved", token: string): Promise<ApiResult<Alert>> {
  return settle(updateAlert({ client: apiClient(token), path: { id }, body: { status } }), 200, isAlert);
}

const isExport = (d: unknown): d is ExportJob => isObject(d) && typeof d.job_id === "string" && typeof d.status === "string";
/** By its tag, not `instanceof`: under Node 22 the tests' fetch and page have different Blob classes. */
const isFile = (d: unknown): d is Blob => Object.prototype.toString.call(d) === "[object Blob]";

/** POST …/drift under /export (Task 39C): 202 with the new job. */
export function createExport(body: DriftExportRequest, token: string): Promise<ApiResult<ExportJob>> {
  return settle(exportDriftResults({ client: apiClient(token), body }), 202, isExport);
}

/** One export job. */
export function fetchExport(id: string, token: string): Promise<ApiResult<ExportJob>> {
  return settle(getDriftExport({ client: apiClient(token), path: { job_id: id } }), 200, isExport);
}

/** A completed export's CSV file. */
export function fetchExportFile(id: string, token: string): Promise<ApiResult<Blob>> {
  return settle(downloadDriftExport({ client: apiClient(token), path: { job_id: id }, parseAs: "blob" }) as Promise<Raw>, 200, isFile);
}

function errorMessages(body: unknown): string[] {
  if (isObject(body)) {
    const v = body as Partial<ValidationError> & { error?: unknown };
    if (Array.isArray(v.errors)) {
      return v.errors.map((e) => `${String(e.field ?? "")}: ${String(e.message ?? "")}`);
    }
    if (typeof v.error === "string") {
      return [v.error];
    }
  }
  return [];
}
