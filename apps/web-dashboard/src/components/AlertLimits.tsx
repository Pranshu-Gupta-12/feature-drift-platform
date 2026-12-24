import { useEffect, useRef, useState, type FormEvent } from "react";
import { addAlertRule, changeAlertRule, fetchAlertRules, removeAlertRule, type AlertRule, type AlertRuleChange, type ModelVersion } from "../api/client";
import {
  CONDITION_TEXT,
  conditions,
  conditionText,
  isDaily,
  isTaken,
  limitErrorText,
  limitProblem,
  reminders,
  reminderText,
  startReminder,
  startValue,
  subjectsOf,
  type Comparison,
  type Subject,
} from "../lib/limits";
import { metricName } from "../lib/query";
import { canEdit } from "../lib/reprocess";
import { Message, useFailed, type Msg } from "./Message";

interface Props {
  token: string;
  role: string | undefined;
  modelId: string;
  /** The version chosen above, once its columns are known. */
  version: ModelVersion | undefined;
  /** True while the Alerts view is shown: a hidden view does not load. */
  active: boolean;
  onUnauthorized?: () => void;
}

/**
 * The limits of one model version (Task 44, ADR-0036): the values at which
 * its alerts are raised. The server enforces RBAC; the view only hides what
 * it would refuse.
 */
export function AlertLimits(props: Props) {
  return (
    <section className="card" aria-labelledby="limits-heading">
      <h3 id="limits-heading">Limits</h3>
      <p>Set the value at which an alert is raised.</p>
      {props.version ? <VersionLimits key={props.version.id} {...props} version={props.version} /> : <p className="note">Select a model and a version above.</p>}
    </section>
  );
}

function VersionLimits({ token, role, modelId, version, active, onUnauthorized }: Props & { version: ModelVersion }) {
  const editable = canEdit(role);
  const [rules, setRules] = useState<AlertRule[] | null>(null);
  const [open, setOpen] = useState<{ id: string; what: "edit" | "delete" } | null>(null);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg>(null);
  const failed = useFailed(setMsg, (status, messages) => ({ text: limitErrorText(status), details: status === 400 ? messages : [] }), onUnauthorized);
  const path = { id: modelId, version_id: version.id };

  useEffect(() => {
    if (!active) return;
    let live = true;
    void fetchAlertRules({ id: modelId, version_id: version.id }, token).then((r) => {
      if (live && !failed(r) && r.kind === "ok") setRules(r.data);
    });
    return () => {
      live = false;
    };
  }, [active, modelId, version.id, token, failed]);

  const add = async (draft: Parameters<typeof addAlertRule>[1]): Promise<boolean> => {
    setBusy(true);
    setMsg(null);
    const r = await addAlertRule(path, draft, token);
    setBusy(false);
    if (failed(r) || r.kind !== "ok") return false;
    setRules((cur) => [...(cur ?? []), r.data]);
    setMsg({ kind: "status", text: "Limit added." });
    return true;
  };

  const change = async (rule: AlertRule, body: AlertRuleChange, done: string) => {
    setBusy(true);
    setMsg(null);
    const r = await changeAlertRule({ ...path, rule_id: rule.id }, body, token);
    setBusy(false);
    if (failed(r) || r.kind !== "ok") return;
    setRules((cur) => (cur ?? []).map((x) => (x.id === rule.id ? r.data : x)));
    setOpen(null);
    setMsg({ kind: "status", text: done });
  };

  const remove = async (rule: AlertRule) => {
    setBusy(true);
    setMsg(null);
    const r = await removeAlertRule({ ...path, rule_id: rule.id }, token);
    setBusy(false);
    setOpen(null);
    if (failed(r)) return;
    setRules((cur) => (cur ?? []).filter((x) => x.id !== rule.id));
    setMsg({ kind: "status", text: "Limit deleted." });
  };

  return (
    <>
      {!editable && <p className="note">Your role permits viewing limits only.</p>}
      {editable && rules && <AddLimit subjects={subjectsOf(version)} rules={rules} busy={busy} onAdd={add} />}
      <Message msg={msg} />
      {rules === null && !msg && active && <p className="note">Loading…</p>}
      {rules?.length === 0 && <p className="note">No limits set.</p>}
      {rules && rules.length > 0 && (
        <table className="jobs">
          <caption className="visually-hidden">Limits of version {version.version_label}</caption>
          <thead>
            <tr>
              <th scope="col">Status</th>
              <th scope="col">Input or answer</th>
              <th scope="col">Limit</th>
              <th scope="col">Reminder</th>
              {editable && <th scope="col">Actions</th>}
            </tr>
          </thead>
          <tbody>
            {rules.map((r) => (
              <LimitRow
                key={r.id}
                rule={r}
                editable={editable}
                open={open?.id === r.id ? open.what : null}
                busy={busy}
                onOpen={(what) => setOpen(what && { id: r.id, what })}
                onSave={(body) => void change(r, body, "Limit saved.")}
                onSwitch={() => void change(r, { enabled: !r.enabled }, r.enabled ? "Limit turned off." : "Limit turned on.")}
                onDelete={() => void remove(r)}
              />
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}

const keyOf = (s: Subject) => `${s.group}:${s.name}`;

function AddLimit({ subjects, rules, busy, onAdd }: { subjects: Subject[]; rules: AlertRule[]; busy: boolean; onAdd: (d: Parameters<typeof addAlertRule>[1]) => Promise<boolean> }) {
  const [form, setForm] = useState<{ subject: Subject; measure: Subject["measures"][number]; side: Comparison; value: string; reminder: string } | null>(null);

  const choose = (subject: Subject | undefined, measure = subject?.measures[0]) =>
    setForm(subject && measure ? { subject, measure, side: conditions(measure)[0]!, value: startValue(measure), reminder: startReminder(measure) } : null);

  const draft = form && { feature_name: form.subject.name, metric_type: form.measure, threshold: Number(form.value), comparison: form.side, suppression_window: form.reminder };
  const taken = draft !== null && isTaken(rules, draft);
  const problem = form && (taken ? "This limit already exists. Edit it in the list." : limitProblem(form.measure, form.value));

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (draft && !problem && (await onAdd(draft))) setForm(null);
  };

  const group = (name: Subject["group"], label: string) => {
    const of = subjects.filter((s) => s.group === name);
    return of.length > 0 ? (
      <optgroup label={label}>
        {of.map((s) => (
          <option key={keyOf(s)} value={keyOf(s)}>
            {s.name}
          </option>
        ))}
      </optgroup>
    ) : null;
  };

  return (
    <form aria-label="Add a limit" onSubmit={(e) => void submit(e)}>
      <div className="field-row">
        <label>
          Input or answer
          <select value={form ? keyOf(form.subject) : ""} disabled={busy} onChange={(e) => choose(subjects.find((s) => keyOf(s) === e.target.value))}>
            <option value="">Select</option>
            {group("input", "Inputs")}
            {group("answer", "Accuracy of answers")}
          </select>
        </label>
        {form && (
          <label>
            Measure
            <select value={form.measure} disabled={busy} onChange={(e) => choose(form.subject, e.target.value as typeof form.measure)}>
              {form.subject.measures.map((m) => (
                <option key={m} value={m}>
                  {metricName(m)}
                </option>
              ))}
            </select>
          </label>
        )}
      </div>
      {form && (
        <div className="field-row">
          {conditions(form.measure).length > 1 && (
            <label>
              Side
              <select value={form.side} disabled={busy} onChange={(e) => setForm({ ...form, side: e.target.value as Comparison })}>
                {conditions(form.measure).map((c) => (
                  <option key={c} value={c}>
                    {c === "gt" ? "Predictions too high" : "Predictions too low"}
                  </option>
                ))}
              </select>
            </label>
          )}
          <LimitFields rule={{ metric_type: form.measure, comparison: form.side }} value={form.value} reminder={form.reminder} busy={busy} onChange={(c) => setForm({ ...form, ...c })} />
        </div>
      )}
      {form && isDaily(form.measure) && <p className="note">Checked once a day. Correct answers are required.</p>}
      {problem && <p className="note">{problem}</p>}
      <button type="submit" disabled={busy || !form || problem !== null}>
        Add limit
      </button>
    </form>
  );
}

interface FieldsProps {
  rule: Pick<AlertRule, "metric_type" | "comparison"> & Partial<Pick<AlertRule, "suppression_window">>;
  value: string;
  reminder: string;
  busy: boolean;
  onChange: (c: { value?: string; reminder?: string }) => void;
}

/** The two things that can be changed later: the number and the reminder. */
function LimitFields({ rule, value, reminder, busy, onChange }: FieldsProps) {
  return (
    <>
      <label>
        Alert when {CONDITION_TEXT[rule.comparison]}
        <input inputMode="decimal" value={value} disabled={busy} onChange={(e) => onChange({ value: e.target.value })} />
      </label>
      <label>
        Reminder
        <select value={reminder} disabled={busy} onChange={(e) => onChange({ reminder: e.target.value })}>
          {reminders(rule.metric_type, rule.suppression_window).map((r) => (
            <option key={r.value} value={r.value}>
              {r.label}
            </option>
          ))}
        </select>
      </label>
    </>
  );
}

interface RowProps {
  rule: AlertRule;
  editable: boolean;
  open: "edit" | "delete" | null;
  busy: boolean;
  onOpen: (what: "edit" | "delete" | null) => void;
  onSave: (body: AlertRuleChange) => void;
  onSwitch: () => void;
  onDelete: () => void;
}

function LimitRow({ rule, editable, open, busy, onOpen, onSave, onSwitch, onDelete }: RowProps) {
  const name = `limit for ${rule.feature_name}, ${metricName(rule.metric_type)}`;
  const keep = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (open === "delete") keep.current?.focus();
  }, [open]);
  return (
    <tr className={rule.enabled ? "state--on" : undefined} data-testid="limit-row" onKeyDown={(e) => e.key === "Escape" && open && onOpen(null)}>
      <td data-label="Status">
        <span className="job-status">{rule.enabled ? "On" : "Off"}</span>
      </td>
      <td data-label="Input or answer">
        {rule.feature_name}
        <span className="job-reason">{metricName(rule.metric_type)}</span>
      </td>
      {open === "edit" ? (
        <td data-label="Limit" colSpan={3}>
          <EditLimit rule={rule} busy={busy} onSave={onSave} onCancel={() => onOpen(null)} />
        </td>
      ) : (
        <>
          <td data-label="Limit" className="num">
            {conditionText(rule)}
          </td>
          <td data-label="Reminder">{reminderText(rule.suppression_window)}</td>
          {editable && (
            <td data-label="Actions">
              {open === "delete" ? (
                <span className="confirm">
                  <span>Delete this limit?</span>
                  <button type="button" className="danger" disabled={busy} onClick={onDelete}>
                    Delete
                  </button>
                  <button type="button" ref={keep} className="secondary" disabled={busy} onClick={() => onOpen(null)}>
                    Keep
                  </button>
                </span>
              ) : (
                <>
                  <button type="button" className="secondary" disabled={busy} onClick={() => onOpen("edit")} aria-label={`Edit ${name}`}>
                    Edit
                  </button>
                  <button type="button" className="secondary" disabled={busy} onClick={onSwitch} aria-label={`Turn ${rule.enabled ? "off" : "on"} ${name}`}>
                    Turn {rule.enabled ? "off" : "on"}
                  </button>
                  <button type="button" className="text-button" disabled={busy} onClick={() => onOpen("delete")} aria-label={`Delete ${name}`}>
                    Delete
                  </button>
                </>
              )}
            </td>
          )}
        </>
      )}
    </tr>
  );
}

function EditLimit({ rule, busy, onSave, onCancel }: { rule: AlertRule; busy: boolean; onSave: (body: AlertRuleChange) => void; onCancel: () => void }) {
  const [form, setForm] = useState({ value: String(rule.threshold), reminder: rule.suppression_window ?? "" });
  const problem = limitProblem(rule.metric_type, form.value);
  const body: AlertRuleChange = {
    ...(Number(form.value) !== rule.threshold ? { threshold: Number(form.value) } : {}),
    ...(form.reminder !== (rule.suppression_window ?? "") ? { suppression_window: form.reminder || null } : {}),
  };
  return (
    <form
      className="row-form"
      aria-label={`Edit limit for ${rule.feature_name}`}
      onSubmit={(e) => {
        e.preventDefault();
        if (!problem) onSave(body);
      }}
    >
      <div className="field-row">
        <LimitFields rule={rule} value={form.value} reminder={form.reminder} busy={busy} onChange={(c) => setForm({ ...form, ...c })} />
      </div>
      {problem && <p className="note">{problem}</p>}
      <span className="confirm">
        <button type="submit" disabled={busy || problem !== null || Object.keys(body).length === 0}>
          Save
        </button>
        <button type="button" className="secondary" disabled={busy} onClick={onCancel}>
          Cancel
        </button>
      </span>
    </form>
  );
}
