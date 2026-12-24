import { useCallback, useEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import {
  addBaseline,
  addModel,
  addVersion,
  createUploadFile,
  fetchBaseline,
  fetchBaselines,
  fetchUpload,
  registerUpload,
  type ApiResult,
  type BaselineSummary,
  type ModelVersion,
  type UploadJob,
} from "../api/client";
import { putFile } from "../api/upload";
import { canScore, currentBaseline, fileColumns, saveErrorText, TYPE_TEXT, versionDraft, versionProblem, type Column, type FieldType, type Output } from "../lib/models";
import { BASELINE_PAGE, canEdit, createdText } from "../lib/reprocess";
import { minutesUntil, runUpload, STEP_TEXT, windowEnd, type Outcome, type Step, type UploadApi } from "../lib/uploads";
import type { Catalog } from "./useCatalog";

interface Props {
  token: string;
  role: string | undefined;
  modelId: string;
  versionId: string;
  catalog: Catalog;
  /** True while the view is shown. */
  active: boolean;
  onPick: (ids: { modelId: string; versionId: string }) => void;
  /** An upload is running: the chosen version must not change. */
  onUploading: (busy: boolean) => void;
  onUnauthorized?: () => void;
}

/**
 * The Models view (Task 39E, ADR-0033): add a model and a version, upload
 * normal data, then upload new data to compare with it. The server enforces
 * RBAC; the view only hides what it would refuse.
 */
export function ModelsView({ token, role, modelId, versionId, catalog, active, onPick, onUploading, onUnauthorized }: Props) {
  const editable = canEdit(role);
  const model = catalog.models?.find((m) => m.id === modelId);
  const version = model && catalog.versions?.find((v) => v.id === versionId);

  return (
    <div className="models">
      {!editable && <p className="note">Your role can view models but not add them or upload data.</p>}
      {editable && (
        <details className="card" open={catalog.models?.length === 0 || undefined}>
          <summary>Add a model</summary>
          <ModelForm
            token={token}
            onUnauthorized={onUnauthorized}
            onAdded={(m) => {
              catalog.added({ model: m });
              onPick({ modelId: m.id, versionId: "" });
            }}
          />
        </details>
      )}
      {catalog.models && !model && catalog.models.length > 0 && <p className="note">Choose a model above{editable ? ", or add one" : ""}.</p>}
      {editable && model && (
        <details className="card" key={model.id} open={catalog.versions?.length === 0 || undefined}>
          <summary>Add a version of {model.name}</summary>
          <VersionForm
            token={token}
            modelId={model.id}
            onUnauthorized={onUnauthorized}
            onAdded={(v) => {
              catalog.added({ modelId: model.id, version: v });
              onPick({ modelId: model.id, versionId: v.id });
            }}
          />
        </details>
      )}
      {model && catalog.versions && !version && catalog.versions.length > 0 && <p className="note">Choose a version above.</p>}
      {model && version && (
        <VersionData key={version.id} token={token} editable={editable} modelId={model.id} version={version} active={active} onUploading={onUploading} onUnauthorized={onUnauthorized} />
      )}
    </div>
  );
}

/** Shared by the two forms: sends, and shows why it failed. */
function useSave<T>(what: "model" | "version", onAdded: (made: T) => void, onUnauthorized?: () => void) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<{ text: string; details: string[] } | null>(null);
  const save = async (call: Promise<ApiResult<T>>): Promise<boolean> => {
    setBusy(true);
    setError(null);
    const r = await call;
    setBusy(false);
    if (r.kind === "ok") {
      onAdded(r.data);
      return true;
    }
    if (r.kind === "error" && r.status === 401 && onUnauthorized) onUnauthorized();
    else setError({ text: saveErrorText(what, r.kind === "error" ? r.status : 0), details: r.kind === "error" && r.status === 400 ? r.messages : [] });
    return false;
  };
  const alert = error && (
    <div role="alert" className="status error">
      <p>{error.text}</p>
      {error.details.length > 0 && (
        <ul>
          {error.details.map((d) => (
            <li key={d}>{d}</li>
          ))}
        </ul>
      )}
    </div>
  );
  return { busy, save, alert };
}

function ModelForm({ token, onAdded, onUnauthorized }: { token: string; onAdded: (m: { id: string; name: string }) => void; onUnauthorized?: () => void }) {
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const { busy, save, alert } = useSave("model", onAdded, onUnauthorized);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const about = description.trim();
    if (await save(addModel({ name: name.trim(), ...(about ? { description: about } : {}) }, token))) {
      setName("");
      setDescription("");
    }
  };

  return (
    <form onSubmit={(e) => void submit(e)} aria-label="Add a model">
      <label>
        Model name
        <input value={name} disabled={busy} placeholder="Loan approval" onChange={(e) => setName(e.target.value)} />
      </label>
      <label>
        What it does (optional)
        <input value={description} disabled={busy} onChange={(e) => setDescription(e.target.value)} />
      </label>
      <button type="submit" disabled={busy || name.trim() === ""}>
        Add model
      </button>
      {alert}
    </form>
  );
}

type Row<T> = T & { key: number };

function VersionForm({ token, modelId, onAdded, onUnauthorized }: { token: string; modelId: string; onAdded: (v: ModelVersion) => void; onUnauthorized?: () => void }) {
  const nextKey = useRef(2);
  const [label, setLabel] = useState("");
  const [inputs, setInputs] = useState<Row<Column>[]>([{ key: 0, name: "", type: "number" }]);
  const [outputs, setOutputs] = useState<Row<Output>[]>([{ key: 1, name: "", type: "number", scored: true }]);
  const { busy, save, alert } = useSave("version", onAdded, onUnauthorized);
  const problem = versionProblem(label, inputs, outputs);

  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!problem) void save(addVersion(modelId, versionDraft(label, inputs, outputs), token));
  };

  return (
    <form onSubmit={submit} aria-label="Add a version">
      <label>
        Version name
        <input value={label} disabled={busy} placeholder="v1" onChange={(e) => setLabel(e.target.value)} />
      </label>
      <Columns what="Input" help="What your model looks at, such as age or income." rows={inputs} busy={busy} onChange={setInputs} blank={() => ({ key: nextKey.current++, name: "", type: "number" })} />
      <Columns
        what="Output"
        help="What your model answers, such as approved."
        rows={outputs}
        busy={busy}
        onChange={setOutputs}
        blank={() => ({ key: nextKey.current++, name: "", type: "number", scored: true })}
        extra={(o, change) =>
          canScore(o.type) && (
            <label className="inline">
              <input type="checkbox" checked={o.scored} disabled={busy} onChange={(e) => change({ ...o, scored: e.target.checked })} />
              Measure accuracy when I have the correct answers
            </label>
          )
        }
      />
      <p className="note">Inputs and outputs cannot be changed later. A changed model gets a new version.</p>
      <button type="submit" disabled={busy || problem !== null}>
        Add version
      </button>
      {problem && label.trim() !== "" && <p className="note">{problem}</p>}
      {alert}
    </form>
  );
}

interface ColumnsProps<T extends Row<Column>> {
  what: "Input" | "Output";
  help: string;
  rows: T[];
  busy: boolean;
  blank: () => T;
  onChange: (rows: T[]) => void;
  extra?: (row: T, change: (row: T) => void) => ReactNode;
}

function Columns<T extends Row<Column>>({ what, help, rows, busy, blank, onChange, extra }: ColumnsProps<T>) {
  const change = (row: T) => onChange(rows.map((r) => (r.key === row.key ? row : r)));
  return (
    <fieldset className="columns">
      <legend>{what}s</legend>
      <p className="note">{help}</p>
      {rows.map((row, i) => (
        <div className="column" key={row.key}>
          <label>
            {what} {i + 1} name
            <input value={row.name} disabled={busy} spellCheck={false} onChange={(e) => change({ ...row, name: e.target.value })} />
          </label>
          <label>
            {what} {i + 1} type
            <select value={row.type} disabled={busy} onChange={(e) => change({ ...row, type: e.target.value as FieldType })}>
              {Object.entries(TYPE_TEXT).map(([v, text]) => (
                <option key={v} value={v}>
                  {text}
                </option>
              ))}
            </select>
          </label>
          <button type="button" className="secondary" disabled={busy || rows.length === 1} aria-label={`Remove ${what.toLowerCase()} ${i + 1}`} onClick={() => onChange(rows.filter((r) => r.key !== row.key))}>
            Remove
          </button>
          {extra?.(row, change)}
        </div>
      ))}
      <button type="button" className="secondary" disabled={busy} onClick={() => onChange([...rows, blank()])}>
        Add {what.toLowerCase()}
      </button>
    </fieldset>
  );
}

type Kind = "normal" | "new";
type Progress = { kind: Kind; step: Step; job?: UploadJob };
type Result = { kind: Kind; outcome: Extract<Outcome, { kind: "done" | "failed" }>; resultsAt: number };

interface DataProps {
  token: string;
  editable: boolean;
  modelId: string;
  version: ModelVersion;
  active: boolean;
  onUploading: (busy: boolean) => void;
  onUnauthorized?: () => void;
}

/** One version: its columns, its normal data and uploads. */
function VersionData({ token, editable, modelId, version, active, onUploading, onUnauthorized }: DataProps) {
  const [baselines, setBaselines] = useState<BaselineSummary[] | null>(null);
  const [loadError, setLoadError] = useState(false);
  const [progress, setProgress] = useState<Progress | null>(null);
  const [result, setResult] = useState<Result | null>(null);
  const [now, setNow] = useState(() => Date.now());
  const running = useRef<AbortController | null>(null);
  const unauthorized = useRef(onUnauthorized);
  unauthorized.current = onUnauthorized;
  const uploading = useRef(onUploading);
  uploading.current = onUploading;

  const load = useCallback(async () => {
    const r = await fetchBaselines({ id: modelId, version_id: version.id }, { limit: BASELINE_PAGE }, token);
    if (r.kind === "error" && r.status === 401 && unauthorized.current) unauthorized.current();
    else if (r.kind === "ok") setBaselines(r.data.baselines);
    setLoadError(r.kind !== "ok");
  }, [modelId, version.id, token]);

  useEffect(() => {
    if (active) void load();
  }, [active, load]);

  useEffect(
    () => () => {
      running.current?.abort();
      uploading.current(false);
    },
    [],
  );

  const baseline = baselines ? currentBaseline(baselines) : undefined;
  // Rows are compared in 5-minute groups: new data starts in a group of its own.
  const opensAt = baseline ? windowEnd(baseline.created_at) : 0;
  const wait = minutesUntil(opensAt, now);
  const resultsIn = result ? minutesUntil(result.resultsAt, now) : 0;
  const ticking = active && (wait > 0 || resultsIn > 0);
  useEffect(() => {
    if (!ticking) return;
    const t = setInterval(() => setNow(Date.now()), 5_000);
    return () => clearInterval(t);
  }, [ticking]);

  const start = async (kind: Kind, file: File) => {
    const ctl = new AbortController();
    running.current = ctl;
    setResult(null);
    onUploading(true);
    const path = { id: modelId, version_id: version.id };
    const api: UploadApi = {
      createFile: (format, size) => createUploadFile(format, size, token),
      put: putFile,
      register: (pointer) => registerUpload(path, pointer, token),
      job: (id) => fetchUpload(id, token),
      createBaseline: (pointer) => addBaseline(path, pointer, token),
      baseline: (id) => fetchBaseline(path, id, token),
    };
    const outcome = await runUpload(api, file, kind === "normal", { signal: ctl.signal, onStep: (step, job) => setProgress({ kind, step, job }) });
    if (outcome.kind === "stopped") return;
    setProgress(null);
    onUploading(false);
    setNow(Date.now());
    if (outcome.kind === "signed-out") {
      onUnauthorized?.();
      return;
    }
    // The last group closes half a minute after its end.
    const at = outcome.job?.finished_at ? windowEnd(outcome.job.finished_at) + 60_000 : 0;
    setResult({ kind, outcome, resultsAt: at });
    if (kind === "normal") void load();
  };

  const cols = fileColumns(version);
  const deprecated = version.status === "deprecated";
  const busy = progress !== null;
  const uploadProps = { busy, progress, result, resultsIn, onStart: start };

  return (
    <>
      <section className="card" aria-labelledby="file-heading">
        <h3 id="file-heading">What the file must look like</h3>
        <p>A CSV or Parquet file, one row per answer your model gave. A CSV starts with exactly this line:</p>
        <pre tabIndex={0}>{cols.required}</pre>
        {cols.answers && (
          <>
            <p>If you know the correct answers, you may add these columns to measure accuracy:</p>
            <pre tabIndex={0}>{cols.answers}</pre>
          </>
        )}
      </section>

      <section className="card" aria-labelledby="normal-heading">
        <h3 id="normal-heading">1. Normal data</h3>
        <p>Rows from when your model worked well. New data is compared with these.</p>
        <p data-testid="normal-state">
          {loadError
            ? "Whether normal data is ready could not be loaded."
            : !baselines
              ? "Loading…"
              : baseline
                ? `Ready since ${createdText(baseline.created_at)} UTC.`
                : baselines.some((b) => b.stats_status === "pending")
                  ? "Not ready yet: being worked out."
                  : "Not uploaded yet."}
        </p>
        {editable && !deprecated && (
          <>
            <p className="note">Every row this version received today (UTC) counts as normal, so upload this first. To start again with other data, add a new version.</p>
            <FileUpload kind="normal" label="Normal data file" button="Upload normal data" {...uploadProps} disabled={false} />
          </>
        )}
      </section>

      <section className="card" aria-labelledby="new-heading">
        <h3 id="new-heading">2. New data</h3>
        <p>Recent rows to compare with the normal data. The differences appear under Drift.</p>
        {deprecated && <p className="note">This version is deprecated and no longer accepts data.</p>}
        {editable && !deprecated && (
          <>
            {!baseline && <p className="note">Upload normal data first.</p>}
            {wait > 0 && (
              <p className="note">
                Ready in about {wait} {wait === 1 ? "minute" : "minutes"}, so that normal and new rows are not mixed.
              </p>
            )}
            <FileUpload kind="new" label="New data file" button="Upload new data" {...uploadProps} disabled={!baseline || wait > 0} />
          </>
        )}
      </section>
    </>
  );
}

interface FileUploadProps {
  kind: Kind;
  label: string;
  button: string;
  busy: boolean;
  disabled: boolean;
  progress: Progress | null;
  result: Result | null;
  resultsIn: number;
  onStart: (kind: Kind, file: File) => Promise<void>;
}

function FileUpload({ kind, label, button, busy, disabled, progress, result, resultsIn, onStart }: FileUploadProps) {
  const [file, setFile] = useState<File | null>(null);
  const mine = progress?.kind === kind ? progress : null;
  const done = result?.kind === kind ? result.outcome : null;
  const job = mine?.job ?? done?.job;
  return (
    <>
      <form
        aria-label={button}
        onSubmit={(e) => {
          e.preventDefault();
          if (file) void onStart(kind, file);
        }}
      >
        <label>
          {label}
          <input type="file" accept=".csv,.parquet" disabled={busy || disabled} onChange={(e) => setFile(e.target.files?.[0] ?? null)} />
        </label>
        <button type="submit" disabled={busy || disabled || !file}>
          {button}
        </button>
      </form>
      {mine && (
        <div role="status" className="status">
          <p>{STEP_TEXT[mine.step]}</p>
          {kind === "normal" && <p className="note">Keep this page open until this is finished.</p>}
        </div>
      )}
      {done?.kind === "failed" && (
        <p role="alert" className="status error">
          {done.text}
        </p>
      )}
      {done?.kind === "done" && (
        <p role="status" className="status">
          {kind === "normal"
            ? "Normal data is ready."
            : resultsIn > 0
              ? `Uploaded. Open Drift in about ${resultsIn} ${resultsIn === 1 ? "minute" : "minutes"} and press Show charts.`
              : "Uploaded. Open Drift and press Show charts to see the differences."}
        </p>
      )}
      {job && (job.rows_accepted > 0 || job.rows_rejected > 0) && (
        <p className="note num">
          Rows accepted: {job.rows_accepted}. Rows not used: {job.rows_rejected}.
        </p>
      )}
      {done && job && job.errors.length > 0 && (
        <table>
          <caption>The first problems found</caption>
          <thead>
            <tr>
              <th scope="col">Row</th>
              <th scope="col">Column</th>
              <th scope="col">Problem</th>
            </tr>
          </thead>
          <tbody>
            {job.errors.map((e, i) => (
              <tr key={i}>
                <td>{e.row ?? "File"}</td>
                <td>{e.field}</td>
                <td>{e.message}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}
