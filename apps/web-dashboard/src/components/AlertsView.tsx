import { useState } from "react";
import { changeAlert, fetchAlerts, type Alert, type AlertQuery, type ApiResult } from "../api/client";
import {
  ALERT_PAGE,
  SEVERITY_FILTERS,
  STATUS_FILTERS,
  STATUS_TEXT,
  canAcknowledge,
  canResolve,
  listErrorText,
  timeText,
  updateErrorText,
  valueText,
} from "../lib/alerts";
import { canEdit, isUuid } from "../lib/reprocess";

interface Props {
  token: string;
  /** The signed-in role (production); undefined in development (the server decides). */
  role: string | undefined;
  /** The shared version ID; used only when "this version only" is ticked. */
  versionId: string;
  onUnauthorized?: () => void;
}

type Msg = { kind: "alert" | "status"; text: string } | null;

/**
 * The Alerts view (Task 33, ADR-0023): the tenant's alerts newest first,
 * each with its rule's context, with Acknowledge and Resolve. Every value
 * from the server is rendered as text. The server enforces RBAC; the view
 * only hides what it would refuse.
 */
export function AlertsView({ token, role, versionId, onUnauthorized }: Props) {
  const editable = canEdit(role);
  const [status, setStatus] = useState<string>("");
  const [severity, setSeverity] = useState<string>("");
  const [thisVersion, setThisVersion] = useState(false);
  const [alerts, setAlerts] = useState<Alert[] | null>(null);
  const [cursor, setCursor] = useState<string | undefined>(undefined);
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState<string | null>(null);
  const [msg, setMsg] = useState<Msg>(null);

  const unauthorized = (r: ApiResult<unknown>): boolean => {
    if (r.kind === "error" && r.status === 401 && onUnauthorized) {
      onUnauthorized();
      return true;
    }
    return false;
  };

  const query = (): AlertQuery => {
    const q: AlertQuery = { limit: ALERT_PAGE };
    if (status) q.status = status as AlertQuery["status"];
    if (severity) q.severity = severity as AlertQuery["severity"];
    if (thisVersion && isUuid(versionId)) q.model_version_id = versionId;
    return q;
  };

  /** keepMessage: a reload after a 409 keeps its message on screen. */
  const load = async (keepMessage = false) => {
    setLoading(true);
    if (!keepMessage) setMsg(null);
    const r = await fetchAlerts(query(), token);
    setLoading(false);
    if (unauthorized(r)) return;
    if (r.kind !== "ok") {
      setAlerts(null);
      setMsg({ kind: "alert", text: listErrorText(r.kind === "error" ? r.status : 0) });
      return;
    }
    setAlerts(r.data.alerts);
    setCursor(r.data.next_cursor);
  };

  const loadMore = async () => {
    if (!cursor) return;
    const r = await fetchAlerts({ ...query(), cursor }, token);
    if (unauthorized(r)) return;
    if (r.kind !== "ok") {
      setMsg({ kind: "alert", text: listErrorText(r.kind === "error" ? r.status : 0) });
      return;
    }
    setAlerts((cur) => [...(cur ?? []), ...r.data.alerts.filter((a) => !(cur ?? []).some((c) => c.id === a.id))]);
    setCursor(r.data.next_cursor);
  };

  const change = async (a: Alert, to: "acknowledged" | "resolved") => {
    setBusy(a.id);
    setMsg(null);
    const r = await changeAlert(a.id, to, token);
    setBusy(null);
    if (unauthorized(r)) return;
    if (r.kind === "ok") {
      setAlerts((cur) => (cur ?? []).map((x) => (x.id === r.data.id ? r.data : x)));
      setMsg({ kind: "status", text: to === "acknowledged" ? "Alert acknowledged." : "Alert resolved." });
      return;
    }
    setMsg({ kind: "alert", text: updateErrorText(r.kind === "error" ? r.status : 0) });
    if (r.kind === "error" && r.status === 409) void load(true);
  };

  return (
    <div className="alerts">
      <form
        className="alert-filters"
        aria-label="Alert filters"
        onSubmit={(e) => {
          e.preventDefault();
          void load();
        }}
      >
        <div className="days">
          <label>
            Status
            <select value={status} onChange={(e) => setStatus(e.target.value)}>
              {STATUS_FILTERS.map((s) => (
                <option key={s} value={s}>
                  {s === "" ? "All" : STATUS_TEXT[s]}
                </option>
              ))}
            </select>
          </label>
          <label>
            Severity
            <select value={severity} onChange={(e) => setSeverity(e.target.value)}>
              {SEVERITY_FILTERS.map((s) => (
                <option key={s} value={s}>
                  {s === "" ? "All" : s}
                </option>
              ))}
            </select>
          </label>
        </div>
        <label className="inline">
          <input type="checkbox" checked={thisVersion} disabled={!isUuid(versionId)} onChange={(e) => setThisVersion(e.target.checked)} />
          Only the model version above
        </label>
        <p>
          <button type="submit" disabled={loading}>
            {loading ? "Loading…" : "Load alerts"}
          </button>
        </p>
      </form>
      {!editable && <p className="note">Your role can view alerts but not acknowledge or resolve them.</p>}
      {msg && (
        <p role={msg.kind} className={msg.kind === "alert" ? "status error" : "status"}>
          {msg.text}
        </p>
      )}
      {alerts === null && !msg && <p className="note">Choose filters, then Load alerts.</p>}
      {alerts !== null && alerts.length === 0 && <p className="note">No alerts match these filters.</p>}
      {alerts !== null && alerts.length > 0 && <AlertsSummary alerts={alerts} />}
      {alerts !== null && alerts.length > 0 && (
        <table className="jobs alerts-table">
          <caption>Alerts, newest first</caption>
          <thead>
            <tr>
              <th scope="col">Status</th>
              <th scope="col">Feature · metric</th>
              <th scope="col">Last value</th>
              <th scope="col">Triggered (UTC)</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {alerts.map((a) => (
              <tr key={a.id} className={`alert alert--${a.status} alert--${a.severity}`} data-testid="alert-row">
                <td data-label="Status">
                  <span className="job-status">{STATUS_TEXT[a.status]}</span>
                  <span className="job-reason">{a.severity}</span>
                </td>
                <td data-label="Feature · metric">
                  {a.feature_name} · {a.metric_type}
                  <span className="job-reason num">version {a.model_version_id.slice(0, 8)}…</span>
                </td>
                <td data-label="Last value" className="num">
                  {valueText(a)}
                  <span className="job-reason">
                    {a.breach_count} {a.breach_count === 1 ? "breach" : "breaches"}
                  </span>
                </td>
                <td data-label="Triggered (UTC)" className="num">
                  {timeText(a.triggered_at)}
                  {a.resolved_at && <span className="job-reason">resolved {timeText(a.resolved_at)}</span>}
                </td>
                <td data-label="Actions">
                  {editable && canAcknowledge(a) && (
                    <button type="button" className="secondary" disabled={busy === a.id} onClick={() => void change(a, "acknowledged")} aria-label={`Acknowledge alert on ${a.feature_name} ${a.metric_type}`}>
                      Acknowledge
                    </button>
                  )}
                  {editable && canResolve(a) && (
                    <button type="button" className="secondary" disabled={busy === a.id} onClick={() => void change(a, "resolved")} aria-label={`Resolve alert on ${a.feature_name} ${a.metric_type}`}>
                      Resolve
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {alerts !== null && cursor && (
        <button type="button" className="text-button" onClick={() => void loadMore()}>
          Load more
        </button>
      )}
    </div>
  );
}

/** "2 new, 1 acknowledged, 1 resolved" over the alerts on screen. */
function AlertsSummary({ alerts }: { alerts: Alert[] }) {
  const order: Alert["status"][] = ["new", "escalated", "acknowledged", "resolved"];
  const counts = order.map((s) => [s, alerts.filter((a) => a.status === s).length] as const).filter(([, n]) => n > 0);
  return (
    <p className="alerts-summary">
      {counts.map(([s, n], i) => (
        <span key={s}>
          {i > 0 && ", "}
          <b>{n}</b> {STATUS_TEXT[s].toLowerCase()}
        </span>
      ))}{" "}
      on screen
    </p>
  );
}
