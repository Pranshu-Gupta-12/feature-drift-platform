import { useCallback, useEffect, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import { cancelJob, fetchBaselines, fetchJob, fetchJobs, startReprocess, type ApiResult, type BaselineSummary, type ReprocessJob } from "../api/client";
import {
  BASELINE_PAGE,
  MAX_DAYS,
  PAGE_SIZE,
  POLL_MS,
  STATE_TEXT,
  baselineLabel,
  canReprocessWith,
  canCancel,
  canEdit,
  canViewResults,
  changeAnnouncement,
  dayCount,
  failureText,
  isActive,
  isExpired,
  isUuid,
  jobState,
  range,
  startErrorText,
  startProblem,
  utcDay,
} from "../lib/reprocess";
import { dateText, shortText } from "../lib/time";
import { Arrow } from "./Icons";

interface Props {
  token: string;
  /** The signed-in role (production); undefined in development (the server decides). */
  role: string | undefined;
  modelId: string;
  versionId: string;
  /** True while the Reprocess tab is shown; polling runs only then. */
  active: boolean;
  onViewResults: (job: ReprocessJob) => void;
  onUnauthorized?: () => void;
  /** Tests only. */
  pollMs?: number;
  now?: () => Date;
}

type Loaded = { modelId: string; versionId: string };
type Msg = { kind: "alert" | "status"; text: string; details?: string[] } | null;

/**
 * The Reprocess jobs view (Task 32, ADR-0022; design
 * FDDP_Next/REPROCESS_JOBS_SCREEN_HANDOFF.md): start a job for the chosen
 * version, watch its progress, cancel it, open its results in the drift
 * view. Every value from the server is rendered as text. The server
 * enforces RBAC; the view only hides what it would refuse.
 */
export function ReprocessView({ token, role, modelId, versionId, active, onViewResults, onUnauthorized, pollMs = POLL_MS, now = () => new Date() }: Props) {
  const editable = canEdit(role);
  const [loaded, setLoaded] = useState<Loaded | null>(null);
  const [jobs, setJobs] = useState<ReprocessJob[]>([]);
  const [cursor, setCursor] = useState<string | undefined>(undefined);
  const [loading, setLoading] = useState(false);
  const [listMsg, setListMsg] = useState<Msg>(null);
  const [baselines, setBaselines] = useState<BaselineSummary[]>([]);
  const [baselineMsg, setBaselineMsg] = useState<string | null>(null);
  const [baselineId, setBaselineId] = useState("");
  const [from, setFrom] = useState(() => utcDay(now(), -1));
  const [to, setTo] = useState(() => utcDay(now(), -1));
  const [starting, setStarting] = useState(false);
  const [startMsg, setStartMsg] = useState<Msg>(null);
  const [newJobId, setNewJobId] = useState<string | null>(null);
  const [confirming, setConfirming] = useState<string | null>(null);
  const [cancelling, setCancelling] = useState<string | null>(null);
  const [live, setLive] = useState("");
  const [visible, setVisible] = useState(() => document.visibilityState !== "hidden");
  const jobsRef = useRef(jobs);
  jobsRef.current = jobs;

  const unauthorized = useCallback(
    (r: ApiResult<unknown>): boolean => {
      if (r.kind === "error" && r.status === 401 && onUnauthorized) {
        onUnauthorized();
        return true;
      }
      return false;
    },
    [onUnauthorized],
  );

  const idsValid = isUuid(modelId) && isUuid(versionId);
  const path = loaded ? { id: loaded.modelId, version_id: loaded.versionId } : null;

  const load = async () => {
    if (!idsValid) return;
    const target = { modelId, versionId };
    const p = { id: modelId, version_id: versionId };
    setLoading(true);
    setListMsg(null);
    setStartMsg(null);
    setConfirming(null);
    const [jr, br] = await Promise.all([fetchJobs(p, { limit: PAGE_SIZE }, token), editable ? fetchBaselines(p, { limit: BASELINE_PAGE }, token) : Promise.resolve(null)]);
    setLoading(false);
    if (unauthorized(jr) || (br && unauthorized(br))) return;
    if (jr.kind !== "ok") {
      setLoaded(null);
      setJobs([]);
      setListMsg({ kind: "alert", text: listErrorText(jr) });
      return;
    }
    setLoaded(target);
    setJobs(jr.data.jobs);
    setCursor(jr.data.next_cursor);
    if (br) {
      if (br.kind === "ok") {
        setBaselines(br.data.baselines);
        setBaselineMsg(br.data.baselines.length === 0 ? "This version has no baselines." : null);
        const ready = br.data.baselines.find(canReprocessWith);
        setBaselineId((cur) => (br.data.baselines.some((b) => b.id === cur && canReprocessWith(b)) ? cur : (ready?.id ?? "")));
      } else {
        setBaselines([]);
        setBaselineId("");
        setBaselineMsg("The baselines could not be loaded.");
      }
    }
  };

  const loadMore = async () => {
    if (!path || !cursor) return;
    const r = await fetchJobs(path, { limit: PAGE_SIZE, cursor }, token);
    if (unauthorized(r)) return;
    if (r.kind !== "ok") {
      setListMsg({ kind: "alert", text: listErrorText(r) });
      return;
    }
    setJobs((cur) => [...cur, ...r.data.jobs.filter((j) => !cur.some((c) => c.id === j.id))]);
    setCursor(r.data.next_cursor);
  };

  /** Re-reads the first page and merges it; announces state changes. */
  const refresh = useCallback(async () => {
    if (!path) return;
    const r = await fetchJobs(path, { limit: PAGE_SIZE }, token);
    if (unauthorized(r) || r.kind !== "ok") return;
    const before = new Map(jobsRef.current.map((j) => [j.id, j]));
    const said = r.data.jobs.map((j) => changeAnnouncement(before.get(j.id), j)).filter((s): s is string => s !== null);
    if (said.length > 0) setLive(said.join(". "));
    setJobs((cur) => {
      const fresh = new Map(r.data.jobs.map((j) => [j.id, j]));
      const rest = cur.filter((j) => !fresh.has(j.id));
      return [...r.data.jobs, ...rest];
    });
  }, [loaded?.modelId, loaded?.versionId, token, unauthorized]);

  // Polling: every pollMs while a job is pending or running, the tab is
  // shown and the page is visible; never overlapping (the next poll is
  // scheduled only after the previous one finished).
  const anyActive = jobs.some(isActive);
  useEffect(() => {
    if (!active || !visible || !anyActive || !loaded) return;
    let stop = false;
    let timer: ReturnType<typeof setTimeout>;
    const tick = async () => {
      await refresh();
      if (!stop) timer = setTimeout(tick, pollMs);
    };
    timer = setTimeout(tick, pollMs);
    return () => {
      stop = true;
      clearTimeout(timer);
    };
  }, [active, visible, anyActive, loaded, pollMs, refresh]);

  useEffect(() => {
    const onVis = () => setVisible(document.visibilityState !== "hidden");
    document.addEventListener("visibilitychange", onVis);
    return () => document.removeEventListener("visibilitychange", onVis);
  }, []);

  // A new job's row is highlighted and its status cell takes focus.
  useEffect(() => {
    if (newJobId) document.getElementById(`job-status-${newJobId}`)?.focus();
  }, [newJobId]);

  const problem = startProblem({ baselineId, from, to }, now());
  const n = dayCount(from, to);

  const start = async (e: FormEvent) => {
    e.preventDefault();
    if (!path || problem) return;
    setStarting(true);
    setStartMsg(null);
    const r = await startReprocess(path, { baseline_id: baselineId, from, to }, token);
    setStarting(false);
    if (unauthorized(r)) return;
    if (r.kind === "ok") {
      setJobs((cur) => [r.data, ...cur.filter((j) => j.id !== r.data.id)]);
      setNewJobId(r.data.id);
      setLive(`Job ${range(r.data)} started`);
      return;
    }
    if (r.kind === "network") {
      setStartMsg({ kind: "alert", text: startErrorText(0) });
      return;
    }
    setStartMsg({ kind: "alert", text: startErrorText(r.status), details: r.status === 400 ? r.messages : undefined });
  };

  const doCancel = async (job: ReprocessJob) => {
    setCancelling(job.id);
    const r = await cancelJob(job.id, token);
    setCancelling(null);
    setConfirming(null);
    if (unauthorized(r)) return;
    if (r.kind === "ok") {
      setJobs((cur) => cur.map((j) => (j.id === r.data.id ? r.data : j)));
      return;
    }
    if (r.kind === "error" && r.status === 409) {
      setListMsg({ kind: "status", text: "The job has already finished." });
      const g = await fetchJob(job.id, token);
      if (g.kind === "ok") setJobs((cur) => cur.map((j) => (j.id === g.data.id ? g.data : j)));
      return;
    }
    setListMsg({ kind: "alert", text: r.kind === "error" && r.status === 403 ? startErrorText(403) : startErrorText(0) });
  };

  const keepRunning = (id: string) => {
    setConfirming(null);
    setTimeout(() => document.getElementById(`cancel-${id}`)?.focus(), 0);
  };

  return (
    <div className="reprocess">
      <p className="load-row">
        <button type="button" onClick={() => void load()} disabled={!idsValid || loading}>
          {loading ? "Loading…" : "Load jobs"}
          <Arrow />
        </button>
      </p>
      {!editable && <p className="note">Your role permits viewing jobs only.</p>}

      {editable && loaded && (
        <section aria-labelledby="start-heading" className="reprocess-start">
          <h2 id="start-heading">New job</h2>
          <form onSubmit={(e) => void start(e)} aria-label="Start a reprocess job">
            <label>
              Baseline
              <select value={baselineId} onChange={(e) => setBaselineId(e.target.value)} disabled={starting}>
                <option value="">Select a baseline</option>
                {baselines.map((b) => (
                  <option key={b.id} value={b.id} disabled={!canReprocessWith(b)}>
                    {baselineLabel(b)}
                  </option>
                ))}
              </select>
            </label>
            {baselineMsg && <p className="note">{baselineMsg}</p>}
            <div className="days">
              <label>
                Start date
                <input type="date" value={from} onChange={(e) => setFrom(e.target.value)} disabled={starting} />
              </label>
              <label>
                End date
                <input type="date" value={to} onChange={(e) => setTo(e.target.value)} disabled={starting} aria-describedby="day-count" />
              </label>
            </div>
            <p id="day-count" className={n !== null && n > MAX_DAYS ? "note note--error" : "note"}>
              {n !== null && n > 0 ? `${n} ${n === 1 ? "day" : "days"} selected (maximum ${MAX_DAYS}).` : `Maximum ${MAX_DAYS} days.`}
              {problem && n !== null && n <= MAX_DAYS ? ` ${problem}` : ""}
            </p>
            <button type="submit" disabled={starting || problem !== null}>
              {starting ? "Starting…" : "Start job"}
            </button>
          </form>
          {startMsg && <Message msg={startMsg} />}
        </section>
      )}

      <section aria-labelledby="jobs-heading" className="reprocess-jobs">
        <h2 id="jobs-heading">
          Jobs
          {loaded && (
            <button type="button" className="text-button" onClick={() => void refresh()}>
              Refresh
            </button>
          )}
        </h2>
        {listMsg && <Message msg={listMsg} />}
        <p className="visually-hidden" aria-live="polite" data-testid="jobs-live">
          {live}
        </p>
        {!loaded && !listMsg && !idsValid && <p className="note">Select a model and a version above.</p>}
        {loaded && jobs.length === 0 && <p className="note">No jobs for this version.</p>}
        {loaded && jobs.length > 0 && (
          <table className="jobs">
            <caption className="visually-hidden">Reprocess jobs for this version, newest first</caption>
            <thead>
              <tr>
                <th scope="col">Status</th>
                <th scope="col">Days</th>
                <th scope="col">Progress</th>
                <th scope="col">Created (IST)</th>
                <th scope="col">Actions</th>
              </tr>
            </thead>
            <tbody>
              {jobs.map((j) => (
                <JobRow
                  key={j.id}
                  job={j}
                  now={now()}
                  isNew={j.id === newJobId}
                  editable={editable}
                  confirming={confirming === j.id}
                  cancelling={cancelling === j.id}
                  onAskCancel={() => setConfirming(j.id)}
                  onKeep={() => keepRunning(j.id)}
                  onConfirm={() => void doCancel(j)}
                  onView={() => onViewResults(j)}
                />
              ))}
            </tbody>
          </table>
        )}
        {loaded && cursor && (
          <button type="button" className="text-button" onClick={() => void loadMore()}>
            Load more
          </button>
        )}
      </section>
    </div>
  );
}

function listErrorText(r: ApiResult<unknown>): string {
  if (r.kind === "error") {
    if (r.status === 403) return "Your role does not permit viewing jobs.";
    if (r.status === 404) return "The model version was not found.";
    if (r.status === 400) return "The request was not accepted.";
  }
  return "The service could not be reached. Please try again.";
}

function Message({ msg }: { msg: NonNullable<Msg> }) {
  return (
    <div role={msg.kind} className={msg.kind === "alert" ? "status error" : "status"}>
      <p>{msg.text}</p>
      {msg.details && msg.details.length > 0 && (
        <ul>
          {msg.details.map((d, i) => (
            <li key={i}>{d}</li>
          ))}
        </ul>
      )}
    </div>
  );
}

interface RowProps {
  job: ReprocessJob;
  now: Date;
  isNew: boolean;
  editable: boolean;
  confirming: boolean;
  cancelling: boolean;
  onAskCancel: () => void;
  onKeep: () => void;
  onConfirm: () => void;
  onView: () => void;
}

function JobRow({ job, now, isNew, editable, confirming, cancelling, onAskCancel, onKeep, onConfirm, onView }: RowProps) {
  const state = jobState(job);
  const expired = isExpired(job, now);
  const progress = `${job.days_done} of ${job.days_total} days completed`;
  const name = `job ${range(job)}`;
  const keepRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (confirming) keepRef.current?.focus();
  }, [confirming]);
  const escape = (e: KeyboardEvent) => {
    if (e.key === "Escape") onKeep();
  };
  return (
    <tr className={`job job--${state}${isNew ? " job--new" : ""}`} data-testid="job-row">
      <td data-label="Status">
        <span id={`job-status-${job.id}`} tabIndex={-1} className="job-status">
          {STATE_TEXT[state]}
        </span>
        {state === "failed" && <span className="job-reason">{failureText(job)}</span>}
        {state === "cancelled" && <span className="job-reason">{progress}</span>}
        {expired && job.expires_at && <span className="job-reason">Results deleted on {dateText(job.expires_at)}</span>}
      </td>
      <td data-label="Days" className="num">
        {range(job)}
      </td>
      <td data-label="Progress">
        <progress value={job.days_done} max={Math.max(job.days_total, 1)} aria-label={progress} />
        <span className="num">
          {" "}
          {job.days_done}/{job.days_total}
        </span>
      </td>
      <td data-label="Created (IST)" className="num">
        {shortText(job.created_at)}
      </td>
      <td data-label="Actions" onKeyDown={escape}>
        {confirming ? (
          <span className="confirm">
            <span>Cancel this job? Completed days remain available.</span>
            <button type="button" className="danger" onClick={onConfirm} disabled={cancelling}>
              Cancel job
            </button>
            <button type="button" ref={keepRef} className="secondary" onClick={onKeep} disabled={cancelling}>
              Keep running
            </button>
          </span>
        ) : (
          <>
            {editable && canCancel(job) && (
              <button type="button" id={`cancel-${job.id}`} className="secondary" onClick={onAskCancel} aria-label={`Cancel ${name}`}>
                Cancel
              </button>
            )}
            {canViewResults(job, now) && (
              <button type="button" className="secondary" onClick={onView} aria-label={`View results of ${name}`}>
                View results
              </button>
            )}
          </>
        )}
      </td>
    </tr>
  );
}
