// The dashboard's only route to the API: the OpenAPI-GENERATED client
// (src/api/generated, @hey-api/openapi-ts) and its generated operations
// (ADR-0004): getDriftTimeSeries (Query Service), since Task 32
// (ADR-0022) the four reprocess-job operations (Model Registry) and
// listBaselines (Baseline Service), and since Task 33 (ADR-0023)
// listAlerts and updateAlert (Alert Rule Service), and since Task 39D
// (ADR-0032) the three drift export operations (Query Service), and since
// Task 39E (ADR-0033) those of the Models view: models and versions (Model
// Registry), file uploads (Ingestion Service) and baselines, and since Task 43
// (ADR-0035) the six repair and two training-setting operations (Model
// Registry), and since Task 44 (ADR-0036) the alert-rule operations (Alert
// Rule Service) and the notification-channel ones (Notification Service),
// and since Task 45 (ADR-0037) the API-key and user operations (Tenant & RBAC
// Service). The only other requests are the API Gateway's browser-login endpoints in ./session.ts
// (Task 24) and the file itself in ./upload.ts.
import { createClient } from "./generated/client";
import {
  approveRepair,
  cancelReprocessJob,
  createAlertRule,
  createApiKey,
  createBaseline,
  createBatchUploadFile,
  createModel,
  createModelVersion,
  createNotificationChannel,
  createRepair,
  deleteAlertRule,
  deleteApiKey,
  deleteUser,
  disableNotificationChannel,
  downloadDriftExport,
  downloadRepairModel,
  exportDriftResults,
  getBaseline,
  getBatchUpload,
  getDriftExport,
  getDriftTimeSeries,
  getRepair,
  getReprocessJob,
  getTrainingSetting,
  inviteUser,
  listAlertRules,
  listAlerts,
  listApiKeys,
  listBaselines,
  listModels,
  listModelVersions,
  listNotificationChannels,
  listRepairs,
  listReprocessJobs,
  listUsers,
  registerBatchUpload,
  rejectRepair,
  rotateApiKey,
  triggerReprocess,
  updateAlert,
  updateAlertRule,
  updateTrainingSetting,
  updateUserRole,
  verifyNotificationChannel,
} from "./generated/sdk.gen";
import type {
  Alert,
  AlertList,
  AlertRule,
  AlertRuleCreateRequest,
  AlertRuleUpdateRequest,
  ApiKey,
  ApiKeyCreated,
  ApiKeyCreateRequest,
  ApiKeyList,
  Baseline as GeneratedBaseline,
  BaselineList,
  BaselineSummary,
  BatchUploadFile,
  BatchUploadJob,
  DriftExportRequest,
  DriftTimeSeries,
  ExportJob as GeneratedExportJob,
  GetDriftTimeSeriesData,
  ListAlertsData,
  Model as GeneratedModel,
  ModelVersion as GeneratedModelVersion,
  ModelVersionCreateRequest,
  NotificationChannel,
  NotificationChannelList,
  ReprocessJob,
  Repair as GeneratedRepair,
  RepairCandidate,
  RepairList,
  RepairRequest,
  RepairResult,
  ReprocessJobList,
  TrainingSetting,
  User,
  UserList,
  ValidationError,
} from "./generated/types.gen";

export type { RepairCandidate, RepairRequest, RepairResult };
export type Repair = GeneratedRepair;
export type { Alert, AlertList, AlertRule, ApiKey, BaselineList, BaselineSummary, DriftExportRequest, DriftTimeSeries, ReprocessJob, ReprocessJobList };
/** An export job as the client accepts it: always with its id and status. */
export type ExportJob = GeneratedExportJob & Required<Pick<GeneratedExportJob, "job_id" | "status">>;
/** Models, versions and baselines as the client accepts them: always with these fields. */
export type Model = GeneratedModel & Required<Pick<GeneratedModel, "id" | "name">>;
export type ModelVersion = GeneratedModelVersion & Required<Pick<GeneratedModelVersion, "id" | "version_label" | "feature_schema">>;
export type Baseline = GeneratedBaseline & Required<Pick<GeneratedBaseline, "id" | "stats_status">>;
export type VersionDraft = ModelVersionCreateRequest;
export type UploadFile = BatchUploadFile;
export type UploadJob = BatchUploadJob;
export type UploadFormat = "csv" | "parquet";
export type AlertRuleDraft = AlertRuleCreateRequest;
export type AlertRuleChange = AlertRuleUpdateRequest;
export type Channel = NotificationChannel;
export type KeyScope = ApiKeyCreateRequest["scopes"][number];
export type NewKey = ApiKeyCreated & Required<Pick<ApiKeyCreated, "id" | "key" | "scopes">>;
export type Person = Required<User>;
export type Role = Person["role"];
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

const isModel = (d: unknown): d is Model => isObject(d) && typeof d.id === "string" && typeof d.name === "string";
const isModels = (d: unknown): d is Model[] => Array.isArray(d) && d.every(isModel);
const isVersion = (d: unknown): d is ModelVersion => isObject(d) && typeof d.id === "string" && typeof d.version_label === "string" && isObject(d.feature_schema);
const isVersions = (d: unknown): d is ModelVersion[] => Array.isArray(d) && d.every(isVersion);
const isBaseline = (d: unknown): d is Baseline => isObject(d) && typeof d.id === "string" && typeof d.stats_status === "string";
const isUploadFile = (d: unknown): d is UploadFile => isObject(d) && typeof d.pointer === "string" && typeof d.upload_url === "string";
const isUploadJob = (d: unknown): d is UploadJob => isObject(d) && typeof d.status === "string" && typeof d.rows_accepted === "number" && Array.isArray(d.errors);
const isRegistered = (d: unknown): d is { batch_job_id: string } => isObject(d) && typeof d.batch_job_id === "string";

/** The workspace's models (Task 39E). */
export function fetchModels(token: string): Promise<ApiResult<Model[]>> {
  return settle(listModels({ client: apiClient(token) }), 200, isModels);
}

/** A model's versions. */
export function fetchVersions(modelId: string, token: string): Promise<ApiResult<ModelVersion[]>> {
  return settle(listModelVersions({ client: apiClient(token), path: { id: modelId } }), 200, isVersions);
}

export function addModel(body: { name: string; description?: string }, token: string): Promise<ApiResult<Model>> {
  return settle(createModel({ client: apiClient(token), body }), 201, isModel);
}

export function addVersion(modelId: string, body: VersionDraft, token: string): Promise<ApiResult<ModelVersion>> {
  return settle(createModelVersion({ client: apiClient(token), path: { id: modelId }, body }), 201, isVersion);
}

/** A temporary link to send one file of exactly this size to. */
export function createUploadFile(format: UploadFormat, size: number, token: string): Promise<ApiResult<UploadFile>> {
  return settle(createBatchUploadFile({ client: apiClient(token), body: { format, size_bytes: size } }), 201, isUploadFile);
}

/** Hands an uploaded file over for processing: 202 with its job. */
export function registerUpload(path: VersionPath, pointer: string, token: string): Promise<ApiResult<{ batch_job_id: string }>> {
  return settle(registerBatchUpload({ client: apiClient(token), body: { model_id: path.id, model_version_id: path.version_id, pointer } }), 202, isRegistered);
}

export function fetchUpload(id: string, token: string): Promise<ApiResult<UploadJob>> {
  return settle(getBatchUpload({ client: apiClient(token), path: { batch_job_id: id } }), 200, isUploadJob);
}

/** A static baseline from archived rows. */
export function addBaseline(path: VersionPath, pointer: string, token: string): Promise<ApiResult<Baseline>> {
  return settle(createBaseline({ client: apiClient(token), path, body: { type: "static", reference_pointer: pointer } }), 201, isBaseline);
}

export function fetchBaseline(path: VersionPath, id: string, token: string): Promise<ApiResult<Baseline>> {
  return settle(getBaseline({ client: apiClient(token), path: { ...path, baseline_id: id } }), 200, isBaseline);
}

const isRepair = (d: unknown): d is Repair => isObject(d) && typeof d.id === "string" && typeof d.status === "string";
const isRepairList = (d: unknown): d is RepairList => isObject(d) && Array.isArray(d.repairs) && d.repairs.every(isRepair);
const isTraining = (d: unknown): d is TrainingSetting => isObject(d) && typeof d.enabled === "boolean";

/** Whether training on the workspace's stored data is allowed (Task 43). */
export function fetchTraining(token: string): Promise<ApiResult<TrainingSetting>> {
  return settle(getTrainingSetting({ client: apiClient(token) }), 200, isTraining);
}

export function allowTraining(enabled: boolean, token: string): Promise<ApiResult<TrainingSetting>> {
  return settle(updateTrainingSetting({ client: apiClient(token), body: { enabled } }), 200, isTraining);
}

/** 202 with the new repair. */
export function startRepair(path: VersionPath, body: RepairRequest, token: string): Promise<ApiResult<Repair>> {
  return settle(createRepair({ client: apiClient(token), path, body }), 202, isRepair);
}

/** One page of a version's repairs, newest first, without their results. */
export function fetchRepairs(path: VersionPath, query: { cursor?: string }, token: string): Promise<ApiResult<RepairList>> {
  return settle(listRepairs({ client: apiClient(token), path, query }), 200, isRepairList);
}

export function fetchRepair(id: string, token: string): Promise<ApiResult<Repair>> {
  return settle(getRepair({ client: apiClient(token), path: { id } }), 200, isRepair);
}

export function approve(id: string, body: { candidate: "quick_fix" | "new_model"; version_label: string }, token: string): Promise<ApiResult<Repair>> {
  return settle(approveRepair({ client: apiClient(token), path: { id }, body }), 200, isRepair);
}

export function reject(id: string, token: string): Promise<ApiResult<Repair>> {
  return settle(rejectRepair({ client: apiClient(token), path: { id } }), 200, isRepair);
}

/** An approved new model's file. */
export function fetchRepairFile(id: string, token: string): Promise<ApiResult<Blob>> {
  return settle(downloadRepairModel({ client: apiClient(token), path: { id }, parseAs: "blob" }) as Promise<Raw>, 200, isFile);
}

/** A baseline worked out every night from the version's own last days. */
export function addRollingBaseline(path: VersionPath, days: number, token: string): Promise<ApiResult<Baseline>> {
  return settle(createBaseline({ client: apiClient(token), path, body: { type: "rolling", rolling_window_config: { days } } }), 201, isBaseline);
}

const isRule = (d: unknown): d is AlertRule => isObject(d) && typeof d.id === "string" && typeof d.metric_type === "string" && typeof d.threshold === "number";
const isRules = (d: unknown): d is AlertRule[] => Array.isArray(d) && d.every(isRule);
const isChannel = (d: unknown): d is Channel => isObject(d) && typeof d.id === "string" && typeof d.verified === "boolean" && isObject(d.config);
const isChannelList = (d: unknown): d is NotificationChannelList => isObject(d) && Array.isArray(d.channels) && d.channels.every(isChannel);
/** For an answer without a body, or whose body says nothing new. */
const anything = (d: unknown): d is unknown => true;

type RulePath = VersionPath & { rule_id: string };
const RULE_PAGE = 200;

/** All limits of a version (Task 44). */
export async function fetchAlertRules(path: VersionPath, token: string): Promise<ApiResult<AlertRule[]>> {
  const all: AlertRule[] = [];
  for (let page = 1; ; page++) {
    const r = await settle(listAlertRules({ client: apiClient(token), path, query: { page, page_size: RULE_PAGE } }), 200, isRules);
    if (r.kind !== "ok") return r;
    all.push(...r.data);
    if (r.data.length < RULE_PAGE) return { kind: "ok", data: all };
  }
}

export function addAlertRule(path: VersionPath, body: AlertRuleDraft, token: string): Promise<ApiResult<AlertRule>> {
  return settle(createAlertRule({ client: apiClient(token), path, body }), 201, isRule);
}

export function changeAlertRule(path: RulePath, body: AlertRuleChange, token: string): Promise<ApiResult<AlertRule>> {
  return settle(updateAlertRule({ client: apiClient(token), path, body }), 200, isRule);
}

/** 409 when the limit has already raised an alert. */
export function removeAlertRule(path: RulePath, token: string): Promise<ApiResult<unknown>> {
  return settle(deleteAlertRule({ client: apiClient(token), path }), 204, anything);
}

/** All notification channels in use, newest first. */
/** Every page of a list, 100 at a time. */
async function allPages<P extends { next_cursor?: string }, T>(page: (query: { limit: number; cursor?: string }) => Promise<ApiResult<P>>, items: (p: P) => T[]): Promise<ApiResult<T[]>> {
  const all: T[] = [];
  for (let cursor: string | undefined; ; ) {
    const r = await page({ limit: 100, ...(cursor ? { cursor } : {}) });
    if (r.kind !== "ok") return r;
    all.push(...items(r.data));
    cursor = r.data.next_cursor;
    if (!cursor) return { kind: "ok", data: all };
  }
}

export function fetchChannels(token: string): Promise<ApiResult<Channel[]>> {
  return allPages(
    (query) => settle(listNotificationChannels({ client: apiClient(token), query }), 200, isChannelList),
    (p) => p.channels,
  );
}

export function addEmail(recipient: string, token: string): Promise<ApiResult<Channel>> {
  return settle(createNotificationChannel({ client: apiClient(token), body: { type: "email", config: { recipient } } }), 201, isChannel);
}

/** Sends a confirmation code to the address. */
export function sendEmailCode(id: string, token: string): Promise<ApiResult<unknown>> {
  return settle(verifyNotificationChannel({ client: apiClient(token), path: { id } }), 202, anything);
}

export function confirmEmail(id: string, code: string, token: string): Promise<ApiResult<Channel>> {
  return settle(verifyNotificationChannel({ client: apiClient(token), path: { id }, body: { code } }), 200, isChannel);
}

export function removeChannel(id: string, token: string): Promise<ApiResult<unknown>> {
  return settle(disableNotificationChannel({ client: apiClient(token), path: { id } }), 204, anything);
}

const isApiKey = (d: unknown): d is ApiKey => isObject(d) && typeof d.id === "string" && typeof d.status === "string" && typeof d.created_at === "string" && Array.isArray(d.scopes);
const isApiKeyList = (d: unknown): d is ApiKeyList => isObject(d) && Array.isArray(d.api_keys) && d.api_keys.every(isApiKey);
const isNewKey = (d: unknown): d is NewKey => isObject(d) && typeof d.id === "string" && typeof d.key === "string" && Array.isArray(d.scopes);

export function fetchKeys(token: string): Promise<ApiResult<ApiKey[]>> {
  return allPages(
    (query) => settle(listApiKeys({ client: apiClient(token), query }), 200, isApiKeyList),
    (p) => p.api_keys,
  );
}

/** The answer holds the key itself: the only time it can be read. */
export function addKey(scopes: KeyScope[], token: string): Promise<ApiResult<NewKey>> {
  return settle(createApiKey({ client: apiClient(token), body: { scopes } }), 201, isNewKey);
}

export function replaceKey(id: string, token: string): Promise<ApiResult<NewKey>> {
  return settle(rotateApiKey({ client: apiClient(token), path: { id } }), 201, isNewKey);
}

export function revokeKey(id: string, token: string): Promise<ApiResult<unknown>> {
  return settle(deleteApiKey({ client: apiClient(token), path: { id } }), 204, anything);
}

const isPerson = (d: unknown): d is Person => isObject(d) && typeof d.id === "string" && typeof d.email === "string" && typeof d.role === "string" && typeof d.status === "string";
const isTeam = (d: unknown): d is UserList & { users: Person[] } => isObject(d) && Array.isArray(d.users) && d.users.every(isPerson);

export function fetchTeam(token: string): Promise<ApiResult<Person[]>> {
  return allPages(
    (query) => settle(listUsers({ client: apiClient(token), query }), 200, isTeam),
    (p) => p.users,
  );
}

export function invite(email: string, role: Role, token: string): Promise<ApiResult<Person>> {
  return settle(inviteUser({ client: apiClient(token), body: { email, role } }), 201, isPerson);
}

export function changeRole(id: string, role: Role, token: string): Promise<ApiResult<Person>> {
  return settle(updateUserRole({ client: apiClient(token), path: { id }, body: { role } }), 200, isPerson);
}

export function removePerson(id: string, token: string): Promise<ApiResult<unknown>> {
  return settle(deleteUser({ client: apiClient(token), path: { id } }), 204, anything);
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
