import { useCallback, useEffect, useId, useRef, useState, type FormEvent } from "react";
import {
  addRollingBaseline,
  allowTraining,
  approve,
  fetchRepair,
  fetchRepairFile,
  fetchRepairs,
  fetchTraining,
  fetchVersions,
  reject,
  startRepair,
  type ApiResult,
  type ModelVersion,
  type Repair,
  type RepairCandidate,
  type RepairResult,
} from "../api/client";
import {
  betterOnes,
  CANDIDATE,
  canAllowTraining,
  comparison,
  COSTS,
  costNumbers,
  foundText,
  headline,
  howToUse,
  initialRepairForm,
  isOpenRepair,
  leftOutText,
  measureHelp,
  modelFileName,
  nextLabel,
  REPAIR_POLL_MS,
  REPAIR_STATE,
  repairErrorText,
  repairProblem,
  targetsOf,
  type RepairForm,
} from "../lib/repair";
import { canEdit, createdText, MAX_DAYS } from "../lib/reprocess";
import { saveFile } from "../lib/saveFile";
import { Arrow } from "./Icons";
import type { Catalog } from "./useCatalog";

interface Props {
  token: string;
  role: string | undefined;
  modelId: string;
  versionId: string;
  catalog: Catalog;
  /** True while the view is shown: a hidden view neither loads nor polls. */
  active: boolean;
  onUnauthorized?: () => void;
  /** Tests only. */
  pollMs?: number;
}

type Msg = { kind: "alert" | "status"; text: string; details?: string[] } | null;

/**
 * The Repair view (Task 43, ADR-0035): train a new model on a version's
 * stored rows, see it tested against the current one on the same newest rows,
 * and approve or reject it. The server enforces RBAC; the view only hides what
 * it would refuse.
 */
export function RepairView(props: Props) {
  const { token, role, modelId, versionId, catalog, active, onUnauthorized } = props;
  const [allowed, setAllowed] = useState<boolean | null>(null);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg>(null);
  const version = catalog.versions?.find((v) => v.id === versionId);

  const failed = useFailed(setMsg, onUnauthorized);

  useEffect(() => {
    if (!active) return;
    let live = true;
    void fetchTraining(token).then((r) => {
      if (live && !failed(r) && r.kind === "ok") setAllowed(r.data.enabled);
    });
    return () => {
      live = false;
    };
  }, [active, token, failed]);

  const change = async (enabled: boolean) => {
    setBusy(true);
    setMsg(null);
    const r = await allowTraining(enabled, token);
    setBusy(false);
    if (!failed(r) && r.kind === "ok") setAllowed(r.data.enabled);
  };

  return (
    <div className="repair">
      <section className="card" aria-labelledby="training-heading">
        <h3 id="training-heading">Training on your stored data</h3>
        <p>
          A repair trains on the inputs and correct answers this workspace has sent. They stay here, but the new model&apos;s file can contain words that often occur in them.
        </p>
        <p data-testid="training-state">{allowed === null ? (msg ? "Whether it is allowed could not be loaded." : active ? "Loading…" : "") : allowed ? "Allowed in this workspace." : "Not allowed in this workspace."}</p>
        {allowed !== null && canAllowTraining(role) && (
          <p>
            <button type="button" className={allowed ? "secondary" : undefined} disabled={busy} onClick={() => void change(!allowed)}>
              {allowed ? "Stop allowing training" : "Allow training"}
            </button>
          </p>
        )}
        {allowed && canAllowTraining(role) && <p className="note">Stopping also ends repairs that are waiting or running.</p>}
        {allowed === false && !canAllowTraining(role) && <p className="note">Ask an owner or admin of this workspace to allow it.</p>}
        <Message msg={msg} />
      </section>
      {version ? (
        <VersionRepairs key={version.id} {...props} version={version} allowed={allowed === true} />
      ) : (
        <p className="note">Choose a model and a version above.</p>
      )}
    </div>
  );
}

/** Shows why a call failed (or ends the session on a 401); true when it did. */
function useFailed(show: (m: Msg) => void, onUnauthorized?: () => void) {
  const out = useRef(onUnauthorized);
  out.current = onUnauthorized;
  const to = useRef(show);
  to.current = show;
  return useCallback((r: ApiResult<unknown>): boolean => {
    if (r.kind === "ok") return false;
    if (r.kind === "error" && r.status === 401 && out.current) out.current();
    else to.current({ kind: "alert", text: repairErrorText(r.kind === "error" ? r.status : 0), details: r.kind === "error" && r.status !== 403 && r.status < 500 ? r.messages : [] });
    return true;
  }, []);
}

function Message({ msg }: { msg: Msg }) {
  if (!msg) return null;
  return (
    <div role={msg.kind} className={msg.kind === "alert" ? "status error" : "status"}>
      <p>{msg.text}</p>
      {msg.details && msg.details.length > 0 && (
        <ul>
          {msg.details.map((d) => (
            <li key={d}>{d}</li>
          ))}
        </ul>
      )}
    </div>
  );
}

function VersionRepairs({ token, role, modelId, version, allowed, catalog, active, onUnauthorized, pollMs = REPAIR_POLL_MS }: Props & { version: ModelVersion; allowed: boolean }) {
  const editable = canEdit(role);
  const targets = targetsOf(version);
  const [repairs, setRepairs] = useState<Repair[] | null>(null);
  const [cursor, setCursor] = useState<string | undefined>(undefined);
  const [shown, setShown] = useState<Repair | null>(null);
  const [msg, setMsg] = useState<Msg>(null);
  const [visible, setVisible] = useState(() => document.visibilityState !== "hidden");
  const failed = useFailed(setMsg, onUnauthorized);
  const path = { id: modelId, version_id: version.id };

  const load = useCallback(async () => {
    const r = await fetchRepairs({ id: modelId, version_id: version.id }, {}, token);
    if (failed(r) || r.kind !== "ok") return;
    const fresh = new Set(r.data.repairs.map((x) => x.id));
    setRepairs((cur) => [...r.data.repairs, ...(cur ?? []).filter((x) => !fresh.has(x.id))]);
    // Only the first load knows where the next page starts.
    setCursor((cur) => cur ?? r.data.next_cursor);
  }, [modelId, version.id, token, failed]);

  useEffect(() => {
    if (active) void load();
  }, [active, load]);

  useEffect(() => {
    const onVis = () => setVisible(document.visibilityState !== "hidden");
    document.addEventListener("visibilitychange", onVis);
    return () => document.removeEventListener("visibilitychange", onVis);
  }, []);

  // While a repair waits or runs, ask again; the next question only after the last answer.
  const open = repairs?.some(isOpenRepair) ?? false;
  useEffect(() => {
    if (!open || !active || !visible) return;
    let stop = false;
    let timer: ReturnType<typeof setTimeout>;
    const tick = async () => {
      await load();
      if (!stop) timer = setTimeout(() => void tick(), pollMs);
    };
    timer = setTimeout(() => void tick(), pollMs);
    return () => {
      stop = true;
      clearTimeout(timer);
    };
  }, [open, active, visible, pollMs, load]);

  const more = async () => {
    if (!cursor) return;
    const r = await fetchRepairs(path, { cursor }, token);
    if (failed(r) || r.kind !== "ok") return;
    setRepairs((cur) => [...(cur ?? []), ...r.data.repairs.filter((x) => !cur?.some((c) => c.id === x.id))]);
    setCursor(r.data.next_cursor);
  };

  const show = async (id: string) => {
    setMsg(null);
    const r = await fetchRepair(id, token);
    if (!failed(r) && r.kind === "ok") setShown(r.data);
  };

  const decided = (r: Repair) => {
    setShown(r);
    setRepairs((cur) => (cur ?? []).map((x) => (x.id === r.id ? { ...r, result: undefined } : x)));
  };

  return (
    <>
      {targets.length === 0 ? (
        <p className="note">This version does not say which of its outputs has correct answers, so it cannot be repaired. Add a version with &quot;Measure accuracy&quot; ticked, and send the correct answers.</p>
      ) : (
        editable && allowed && <StartRepair token={token} path={path} targets={targets} waiting={open} onUnauthorized={onUnauthorized} onStarted={(r) => setRepairs((cur) => [r, ...(cur ?? [])])} />
      )}
      {!editable && <p className="note">Your role can view repairs but not start, approve or download them.</p>}

      <section aria-labelledby="repairs-heading" className="reprocess-jobs">
        <h2 id="repairs-heading">Repairs</h2>
        <Message msg={msg} />
        {repairs?.length === 0 && <p className="note">No repairs of this version yet.</p>}
        {repairs && repairs.length > 0 && (
          <table className="jobs">
            <caption>Repairs of this version, newest first</caption>
            <thead>
              <tr>
                <th scope="col">Status</th>
                <th scope="col">Days</th>
                <th scope="col">Result</th>
                <th scope="col">Created (UTC)</th>
                <th scope="col">Actions</th>
              </tr>
            </thead>
            <tbody>
              {repairs.map((r) => (
                <tr key={r.id} className={`job job--${r.status}`} data-testid="repair-row">
                  <td data-label="Status">
                    <span className="job-status">{REPAIR_STATE[r.status]}</span>
                    <span className="job-reason">{r.target}</span>
                  </td>
                  <td data-label="Days" className="num">
                    {r.from} – {r.to}
                  </td>
                  <td data-label="Result">{foundText(r)}</td>
                  <td data-label="Created (UTC)" className="num">
                    {createdText(r.created_at)}
                  </td>
                  <td data-label="Actions">
                    {r.status === "completed" && (
                      <button type="button" className="secondary" aria-expanded={shown?.id === r.id} onClick={() => (shown?.id === r.id ? setShown(null) : void show(r.id))} aria-label={`${shown?.id === r.id ? "Hide" : "Show"} result of the repair from ${createdText(r.created_at)}`}>
                        {shown?.id === r.id ? "Hide" : "Show result"}
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        {cursor && (
          <button type="button" className="text-button" onClick={() => void more()}>
            Load more
          </button>
        )}
      </section>
      {shown?.result && (
        <Result key={shown.id} token={token} editable={editable} repair={shown} result={shown.result} version={version} modelId={modelId} catalog={catalog} onDecided={decided} onUnauthorized={onUnauthorized} />
      )}
    </>
  );
}

interface StartProps {
  token: string;
  path: { id: string; version_id: string };
  targets: ReturnType<typeof targetsOf>;
  waiting: boolean;
  onUnauthorized?: () => void;
  onStarted: (r: Repair) => void;
}

function StartRepair({ token, path, targets, waiting, onUnauthorized, onStarted }: StartProps) {
  const [form, setForm] = useState<RepairForm>(() => ({ ...initialRepairForm(new Date()), target: targets.length === 1 ? targets[0]!.label : "" }));
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg>(null);
  const failed = useFailed(setMsg, onUnauthorized);
  const target = targets.find((t) => t.label === form.target);
  const problem = repairProblem(form, target, new Date());

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (problem || !target) return;
    setBusy(true);
    setMsg(null);
    const costs = form.costs && costNumbers(target.task, form.costs);
    const r = await startRepair(path, { from: form.from, to: form.to, target: target.label, ...(costs ? { costs } : {}) }, token);
    setBusy(false);
    if (failed(r) || r.kind !== "ok") return;
    onStarted(r.data);
  };

  return (
    <section aria-labelledby="repair-heading" className="reprocess-start">
      <h2 id="repair-heading">Try to repair</h2>
      <form onSubmit={(e) => void submit(e)} aria-label="Try to repair">
        <p className="note">The older rows are used for learning. The newest fifth is kept apart, and both models are tested on it.</p>
        {targets.length > 1 && (
          <label>
            Answer to repair
            <select value={form.target} disabled={busy} onChange={(e) => setForm({ ...form, target: e.target.value, costs: null })}>
              <option value="">Choose an answer</option>
              {targets.map((t) => (
                <option key={t.label} value={t.label}>
                  {t.label}
                </option>
              ))}
            </select>
          </label>
        )}
        <div className="days">
          <label>
            First day (UTC)
            <input type="date" value={form.from} disabled={busy} onChange={(e) => setForm({ ...form, from: e.target.value })} />
          </label>
          <label>
            Last day (UTC)
            <input type="date" value={form.to} disabled={busy} onChange={(e) => setForm({ ...form, to: e.target.value })} />
          </label>
        </div>
        <p className="note">Needs 1,000 rows with a known correct answer, from at least 5 days. At most {MAX_DAYS} days.</p>
        <label className="inline">
          <input type="checkbox" checked={form.costs !== null} disabled={busy || !target} onChange={(e) => setForm({ ...form, costs: e.target.checked ? {} : null })} />
          I know what a mistake costs
        </label>
        {form.costs && target && (
          <div className="days">
            {COSTS[target.task].map((c) => (
              <label key={c.name}>
                {c.label}
                <input inputMode="decimal" value={form.costs?.[c.name] ?? ""} disabled={busy} onChange={(e) => setForm({ ...form, costs: { ...form.costs, [c.name]: e.target.value } })} />
              </label>
            ))}
          </div>
        )}
        <button type="submit" disabled={busy || problem !== null}>
          {busy ? "Starting…" : "Try to repair"}
          <Arrow />
        </button>
        {problem && <p className="note">{problem}</p>}
      </form>
      {waiting && (
        <p role="status" className="status">
          A repair is on its way. It usually takes a few minutes; you can leave this page.
        </p>
      )}
      <Message msg={msg} />
    </section>
  );
}

interface ResultProps {
  token: string;
  editable: boolean;
  repair: Repair;
  result: RepairResult;
  version: ModelVersion;
  modelId: string;
  catalog: Catalog;
  onDecided: (r: Repair) => void;
  onUnauthorized?: () => void;
}

function Result({ token, editable, repair, result, version, modelId, catalog, onDecided, onUnauthorized }: ResultProps) {
  const heading = useId();
  const top = useRef<HTMLHeadingElement>(null);
  useEffect(() => top.current?.focus(), []);
  const left = leftOutText(result);
  return (
    <section className="repair-result" aria-labelledby={heading} data-testid="repair-result">
      <h2 id={heading} ref={top} tabIndex={-1}>
        {headline(result)}
      </h2>
      <p>
        Tested on the newest {result.rows.test.toLocaleString("en-US")} rows, from {result.days.test_from.slice(0, 10)} on. The new model learned from the{" "}
        {(result.rows.learn + result.rows.tune).toLocaleString("en-US")} rows before them. {measureHelp(result)}
      </p>
      <div className="table-scroll" tabIndex={0} role="region" aria-label="Comparison">
        <table>
          <caption>The same rows, answered four ways</caption>
          <thead>
            <tr>
              <th scope="col">Measure</th>
              {result.candidates.map((c) => (
                <th scope="col" key={c.name}>
                  {CANDIDATE[c.name]}
                  {c.better && <span className="better">better</span>}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {comparison(result).map((m) => (
              <tr key={m.name} className={m.decides ? "decides" : undefined}>
                <th scope="row">{m.name}</th>
                {m.values.map((v, i) => (
                  <td key={result.candidates[i]!.name}>{v}</td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <details>
        <summary>What the new model uses</summary>
        <p>{result.inputs.map((x) => x.name).join(", ")}</p>
        {left && <p>Not used: {left}</p>}
        {result.answers && (
          <p className="num">
            Correct answers were known for {result.answers.known.toLocaleString("en-US")} of {result.answers.predictions.toLocaleString("en-US")} rows in these days.
          </p>
        )}
      </details>
      {repair.decision ? (
        <Decided token={token} editable={editable} repair={repair} result={result} catalog={catalog} onUnauthorized={onUnauthorized} />
      ) : (
        editable && <Decide token={token} repair={repair} result={result} version={version} modelId={modelId} catalog={catalog} onDecided={onDecided} onUnauthorized={onUnauthorized} />
      )}
    </section>
  );
}

function Decide({ token, repair, result, version, modelId, catalog, onDecided, onUnauthorized }: Omit<ResultProps, "editable">) {
  const choices = betterOnes(result);
  const [pick, setPick] = useState<RepairCandidate["name"]>(result.best ?? "new_model");
  const [label, setLabel] = useState(() => nextLabel(version.version_label, (catalog.versions ?? []).map((v) => v.version_label)));
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg>(null);
  const failed = useFailed(setMsg, onUnauthorized);

  const yes = async (e: FormEvent) => {
    e.preventDefault();
    if (pick !== "quick_fix" && pick !== "new_model") return;
    setBusy(true);
    setMsg(null);
    const r = await approve(repair.id, { candidate: pick, version_label: label.trim() }, token);
    if (failed(r) || r.kind !== "ok") {
      setBusy(false);
      return;
    }
    const made = r.data.created_version_id;
    if (made) {
      // The new version's normal data is its own last 7 days (ADR-0035). A failure is not
      // the approval's: normal data can still be added under Models.
      const [versions] = await Promise.all([fetchVersions(modelId, token), addRollingBaseline({ id: modelId, version_id: made }, 7, token)]);
      const v = versions.kind === "ok" ? versions.data.find((x) => x.id === made) : undefined;
      if (v) catalog.added({ modelId, version: v });
    }
    onDecided(r.data);
  };

  const no = async () => {
    setBusy(true);
    setMsg(null);
    const r = await reject(repair.id, token);
    setBusy(false);
    if (!failed(r) && r.kind === "ok") onDecided(r.data);
  };

  return (
    <>
      <form onSubmit={(e) => void yes(e)} aria-label="Decide">
        {choices.length > 0 && (
          <>
            {choices.length > 1 && (
              <label>
                What to approve
                <select value={pick} disabled={busy} onChange={(e) => setPick(e.target.value as RepairCandidate["name"])}>
                  {choices.map((c) => (
                    <option key={c.name} value={c.name}>
                      {CANDIDATE[c.name]}
                    </option>
                  ))}
                </select>
              </label>
            )}
            <label>
              Name of the new version
              <input value={label} disabled={busy} onChange={(e) => setLabel(e.target.value)} />
            </label>
            <p className="note">Approving adds this version here. Your own system keeps using the old model until you change it there.</p>
          </>
        )}
        <div className="form-actions">
          {choices.length > 0 && (
            <button type="submit" disabled={busy || label.trim() === ""}>
              Approve {CANDIDATE[pick].toLowerCase()}
            </button>
          )}
          <button type="button" className="secondary" disabled={busy} onClick={() => void no()}>
            {choices.length > 0 ? "Reject" : "Close this repair"}
          </button>
        </div>
      </form>
      <Message msg={msg} />
    </>
  );
}

function Decided({ token, editable, repair, result, catalog, onUnauthorized }: Pick<ResultProps, "token" | "editable" | "repair" | "result" | "catalog" | "onUnauthorized">) {
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg>(null);
  const failed = useFailed(setMsg, onUnauthorized);
  if (repair.decision === "rejected") {
    return (
      <p role="status" className="status">
        {result.best ? "Rejected. The new model's file is deleted." : "Closed. Nothing was changed."}
      </p>
    );
  }
  const chosen = repair.chosen ?? "new_model";
  const label = catalog.versions?.find((v) => v.id === repair.created_version_id)?.version_label ?? "the new version";
  const download = async () => {
    setBusy(true);
    setMsg(null);
    const r = await fetchRepairFile(repair.id, token);
    setBusy(false);
    if (!failed(r) && r.kind === "ok") saveFile(r.data, modelFileName(label));
  };
  return (
    <div className="repair-next">
      <p role="status" className="status">
        {CANDIDATE[chosen]} approved. Version {label} was added.
      </p>
      <h3>What to do now</h3>
      <ol>
        <li>{howToUse(result, chosen)}</li>
        <li>Send its data here as version {label}. Its normal data is worked out every night from its own last 7 days.</li>
      </ol>
      {chosen === "new_model" && editable && (
        <>
          <button type="button" disabled={busy} onClick={() => void download()}>
            Download new model
          </button>
          <p className="note">An ONNX file, which Python, Java, C# and other languages can run{repair.file_expires_at ? `. It is deleted on ${repair.file_expires_at.slice(0, 10)}` : ""}.</p>
        </>
      )}
      <Message msg={msg} />
    </div>
  );
}
