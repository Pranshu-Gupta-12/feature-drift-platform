import { useState } from "react";
import { changeAlert, fetchAlerts, type Alert, type AlertQuery, type ApiResult } from "../api/client";
import {
  ALERT_PAGE,
  SEVERITY_CHOICES,
  STATUS_CHOICES,
  STATUS_TEXT,
  canAcknowledge,
  canResolve,
  listErrorText,
  newestFirst,
  timeText,
  updateErrorText,
  valueText,
  type AlertPages,
} from "../lib/alerts";
import { metricName } from "../lib/query";
import { canEdit, isUuid } from "../lib/reprocess";
import { Arrow } from "./Icons";
import { MultiSelect } from "./MultiSelect";

interface Props {
  token: string;
  /** The signed-in role (production); undefined in development (the server decides). */
  role: string | undefined;
  /** The shared version ID; used only when "this version only" is ticked. */
  versionId: string;
  /** The names of the models, once loaded. */
  models: readonly { id: string; name: string }[] | null;
  /** Opens the Repair view for an alert's version (Task 43). */
  onRepair: (ids: { modelId: string; versionId: string }) => void;
  onUnauthorized?: () => void;
}

type Msg = { kind: "alert" | "status"; text: string } | null;

/**
 * The Alerts view (Task 33, ADR-0023): the tenant's alerts newest first,
 * each with its rule's context, with Acknowledge and Resolve. Every value
 * from the server is rendered as text. The server enforces RBAC; the view
 * only hides what it would refuse.
 */
export function AlertsView({ token, role, versionId, models, onRepair, onUnauthorized }: Props) {
  const editable = canEdit(role);
  const [statuses, setStatuses] = useState<Alert["status"][]>([]);
  const [severities, setSeverities] = useState<Alert["severity"][]>([]);
  const [thisVersion, setThisVersion] = useState(false);
  const [lists, setLists] = useState<AlertPages[] | null>(null);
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

  const alerts = lists && newestFirst(lists);

  /** One page of each list; null (and the reason on screen) when one failed. */
  const fetchPages = async (wanted: Pick<AlertPages, "query" | "cursor">[]): Promise<AlertPages[] | null> => {
    const answers = await Promise.all(wanted.map((w) => fetchAlerts(w.cursor ? { ...w.query, cursor: w.cursor } : w.query, token)));
    const pages: AlertPages[] = [];
    for (const [i, r] of answers.entries()) {
      if (unauthorized(r)) return null;
      if (r.kind !== "ok") {
        setMsg({ kind: "alert", text: listErrorText(r.kind === "error" ? r.status : 0) });
        return null;
      }
      pages.push({ query: wanted[i]!.query, alerts: r.data.alerts, cursor: r.data.next_cursor });
    }
    return pages;
  };

  /** keepMessage: a reload after a 409 keeps its message on screen. */
  const load = async (keepMessage = false) => {
    setLoading(true);
    if (!keepMessage) setMsg(null);
    const q: AlertQuery = { limit: ALERT_PAGE };
    if (severities.length === 1) q.severity = severities[0];
    if (thisVersion && isUuid(versionId)) q.model_version_id = versionId;
    setLists(await fetchPages(statuses.length > 0 ? statuses.map((status) => ({ query: { ...q, status } })) : [{ query: q }]));
    setLoading(false);
  };

  const loadMore = async () => {
    const more = await fetchPages((lists ?? []).filter((l) => l.cursor));
    if (!more) return;
    setLists((cur) =>
      (cur ?? []).map((l) => {
        const next = more.find((m) => m.query === l.query);
        return next ? { ...next, alerts: [...l.alerts, ...next.alerts.filter((a) => !l.alerts.some((c) => c.id === a.id))] } : l;
      }),
    );
  };

  const change = async (a: Alert, to: "acknowledged" | "resolved") => {
    setBusy(a.id);
    setMsg(null);
    const r = await changeAlert(a.id, to, token);
    setBusy(null);
    if (unauthorized(r)) return;
    if (r.kind === "ok") {
      setLists((cur) => (cur ?? []).map((l) => ({ ...l, alerts: l.alerts.map((x) => (x.id === r.data.id ? r.data : x)) })));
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
        <MultiSelect label="Status" all="All statuses" choices={STATUS_CHOICES} value={statuses} onChange={setStatuses} />
        <MultiSelect label="Severity" all="All severities" choices={SEVERITY_CHOICES} value={severities} onChange={setSeverities} />
        <label className="inline">
          <input type="checkbox" checked={thisVersion} disabled={!isUuid(versionId)} onChange={(e) => setThisVersion(e.target.checked)} />
          Selected version only
        </label>
        <button type="submit" disabled={loading}>
          {loading ? "Loading…" : "Load alerts"}
          <Arrow />
        </button>
      </form>
      {!editable && <p className="note">Your role permits viewing alerts only.</p>}
      {msg && (
        <p role={msg.kind} className={msg.kind === "alert" ? "status error" : "status"}>
          {msg.text}
        </p>
      )}
      {alerts !== null && alerts.length === 0 && <p className="note">No alerts found.</p>}
      {alerts !== null && alerts.length > 0 && <AlertsSummary alerts={alerts} />}
      {alerts !== null && alerts.length > 0 && (
        <table className="jobs alerts-table">
          <caption className="visually-hidden">Alerts, newest first</caption>
          <thead>
            <tr>
              <th scope="col">Status</th>
              <th scope="col">Input</th>
              <th scope="col">Last value</th>
              <th scope="col">Triggered (IST)</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {alerts.map((a) => (
              <tr key={a.id} className={`alert alert--${a.status} alert--${a.severity}`} data-testid="alert-row">
                <td data-label="Status">
                  <span className="job-status">{STATUS_TEXT[a.status]}</span>
                  <span className="job-reason">{SEVERITY_CHOICES.find((c) => c.value === a.severity)?.label ?? a.severity}</span>
                </td>
                <td data-label="Input">
                  {a.feature_name}, {metricName(a.metric_type)}
                  <span className="job-reason">{models?.find((m) => m.id === a.model_id)?.name ?? `Model ${a.model_id.slice(0, 8)}`}</span>
                </td>
                <td data-label="Last value" className="num">
                  {valueText(a)}
                  <span className="job-reason">
                    {a.breach_count} {a.breach_count === 1 ? "breach" : "breaches"}
                  </span>
                </td>
                <td data-label="Triggered (IST)" className="num">
                  {timeText(a.triggered_at)}
                  {a.resolved_at && <span className="job-reason">Resolved {timeText(a.resolved_at)}</span>}
                </td>
                <td data-label="Actions">
                  {editable && canAcknowledge(a) && (
                    <button type="button" className="secondary" disabled={busy === a.id} onClick={() => void change(a, "acknowledged")} aria-label={`Acknowledge alert on ${a.feature_name}, ${metricName(a.metric_type)}`}>
                      Acknowledge
                    </button>
                  )}
                  {editable && canResolve(a) && (
                    <button type="button" className="secondary" disabled={busy === a.id} onClick={() => void change(a, "resolved")} aria-label={`Resolve alert on ${a.feature_name}, ${metricName(a.metric_type)}`}>
                      Resolve
                    </button>
                  )}
                  {editable && a.status !== "resolved" && (
                    <button type="button" className="text-button" onClick={() => onRepair({ modelId: a.model_id, versionId: a.model_version_id })} aria-label={`Repair the model of the alert on ${a.feature_name}, ${metricName(a.metric_type)}`}>
                      Repair
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {lists?.some((l) => l.cursor) && (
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
      ))}
    </p>
  );
}
