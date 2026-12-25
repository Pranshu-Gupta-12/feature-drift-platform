import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { addKey, apiBaseUrl, fetchKeys, replaceKey, revokeKey, type ApiKey, type ApiResult, type ModelVersion, type NewKey } from "../api/client";
import { ACCESS, accessText, canManageKeys, canSend, keyErrorText, keyStatusText, pythonExample, sendExample } from "../lib/keys";
import { fullText, shortText } from "../lib/time";
import { Message, useFailed, type Msg } from "./Message";

interface Props {
  token: string;
  role: string | undefined;
  /** The version selected on the other views, for the example. */
  version: ModelVersion | undefined;
  /** True while the Settings view is shown: a hidden view does not load. */
  active: boolean;
  onUnauthorized?: () => void;
}

/**
 * The workspace's API keys (Task 45, ADR-0037). A key itself is in the
 * answer that creates it and nowhere else: it stays in this component's
 * state until Done, and is never stored.
 */
export function ApiKeys({ token, role, version, active, onUnauthorized }: Props) {
  const [keys, setKeys] = useState<ApiKey[] | null>(null);
  const [fresh, setFresh] = useState<NewKey | null>(null);
  const [asking, setAsking] = useState<Asking | null>(null);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg>(null);
  const failed = useFailed(setMsg, (status) => ({ text: keyErrorText(status) }), onUnauthorized);
  const editable = canManageKeys(role);

  const load = useCallback(async () => {
    const r = await fetchKeys(token);
    if (!failed(r) && r.kind === "ok") setKeys(r.data);
  }, [token, failed]);

  useEffect(() => {
    if (active) void load();
  }, [active, load]);

  /** Runs one change, then reads the list again. */
  const run = async <T,>(call: Promise<ApiResult<T>>, done: (data: T) => void) => {
    setBusy(true);
    setMsg(null);
    const r = await call;
    setAsking(null);
    if (!failed(r) && r.kind === "ok") {
      done(r.data);
      await load();
    }
    setBusy(false);
  };

  return (
    <section className="card" aria-labelledby="keys-heading">
      <h3 id="keys-heading">API keys</h3>
      <p>API keys allow your systems to send data to this workspace.</p>
      {!editable && <p className="note">Your role permits viewing API keys only.</p>}
      {editable && !fresh && <CreateKey busy={busy} onCreate={(scopes) => void run(addKey(scopes, token), setFresh)} />}
      {fresh && <ShowKey created={fresh} version={version} onDone={() => setFresh(null)} />}
      <Message msg={msg} />
      {keys === null && !msg && active && <p className="note">Loading…</p>}
      {keys?.length === 0 && <p className="note">No API keys created.</p>}
      {keys && keys.length > 0 && (
        <table className="jobs">
          <caption className="visually-hidden">API keys, newest first</caption>
          <thead>
            <tr>
              <th scope="col">Status</th>
              <th scope="col">Permission</th>
              <th scope="col">Created (IST)</th>
              {editable && <th scope="col">Actions</th>}
            </tr>
          </thead>
          <tbody>
            {keys.map((k) => (
              <KeyRow
                key={k.id}
                apiKey={k}
                editable={editable}
                busy={busy || fresh !== null}
                asking={asking?.id === k.id ? asking.what : null}
                onAsk={(what) => setAsking(what && { id: k.id, what })}
                onReplace={() => void run(replaceKey(k.id, token), setFresh)}
                onRevoke={() => void run(revokeKey(k.id, token), () => setMsg({ kind: "status", text: "Key revoked. It will stop working within 5 minutes." }))}
              />
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}

type Change = "replace" | "revoke";
interface Asking {
  id: string;
  what: Change;
}

function CreateKey({ busy, onCreate }: { busy: boolean; onCreate: (scopes: (typeof ACCESS)[number]["scopes"]) => void }) {
  const [access, setAccess] = useState(ACCESS[0]!);
  const submit = (e: FormEvent) => {
    e.preventDefault();
    onCreate(access.scopes);
  };
  return (
    <form aria-label="Create an API key" onSubmit={submit}>
      <label>
        Permission
        <select value={access.value} disabled={busy} onChange={(e) => setAccess(ACCESS.find((a) => a.value === e.target.value)!)}>
          {ACCESS.map((a) => (
            <option key={a.value} value={a.value}>
              {a.label}
            </option>
          ))}
        </select>
      </label>
      <button type="submit" disabled={busy}>
        Create key
      </button>
    </form>
  );
}

function ShowKey({ created, version, onDone }: { created: NewKey; version: ModelVersion | undefined; onDone: () => void }) {
  const [copied, setCopied] = useState("");
  const field = useRef<HTMLInputElement>(null);
  useEffect(() => field.current?.focus(), []);

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(created.key);
      setCopied("Key copied.");
    } catch {
      // Not offered on an unencrypted address, or refused.
      field.current?.select();
      setCopied("The key is selected. Press Ctrl+C to copy it.");
    }
  };

  return (
    <div className="new-key">
      <label>
        New API key
        <input ref={field} readOnly spellCheck={false} autoComplete="off" value={created.key} onFocus={(e) => e.target.select()} />
      </label>
      <p>Copy this key now. It will not be shown again.</p>
      {created.revokes_previous_at && <p>The previous key works until {fullText(created.revokes_previous_at)}.</p>}
      <span className="confirm">
        <button type="button" onClick={() => void copy()}>
          Copy key
        </button>
        <button type="button" className="secondary" onClick={onDone}>
          Done
        </button>
        <span role="status">{copied}</span>
      </span>
      {canSend(created.scopes) && (
        <>
          <p>Example of sending data with Python. Replace the values with your own.</p>
          <pre data-testid="python-example" tabIndex={0} aria-label="Python example">
            {pythonExample(apiBaseUrl(), version)}
          </pre>
          <p>The same with curl. Replace YOUR_API_KEY and the values with your own.</p>
          <pre data-testid="send-example" tabIndex={0} aria-label="Example request">
            {sendExample(apiBaseUrl(), version)}
          </pre>
        </>
      )}
    </div>
  );
}

const QUESTION: Record<Change, { text: string; button: string }> = {
  replace: { text: "Replace this key? The current key will work for another 24 hours.", button: "Replace" },
  revoke: { text: "Revoke this key? It will stop working within 5 minutes. This cannot be undone.", button: "Revoke" },
};

interface RowProps {
  apiKey: ApiKey;
  editable: boolean;
  busy: boolean;
  asking: Change | null;
  onAsk: (what: Change | null) => void;
  onReplace: () => void;
  onRevoke: () => void;
}

function KeyRow({ apiKey, editable, busy, asking, onAsk, onReplace, onRevoke }: RowProps) {
  const keep = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (asking) keep.current?.focus();
  }, [asking]);
  const created = shortText(apiKey.created_at);
  return (
    <tr className={apiKey.status === "active" ? "state--on" : undefined} data-testid="key-row" onKeyDown={(e) => e.key === "Escape" && asking && onAsk(null)}>
      <td data-label="Status">
        <span className="job-status">{keyStatusText(apiKey)}</span>
      </td>
      <td data-label="Permission">{accessText(apiKey.scopes)}</td>
      <td data-label="Created (IST)" className="num">
        {created}
      </td>
      {editable && (
        <td data-label="Actions">
          {asking ? (
            <span className="confirm">
              <span>{QUESTION[asking].text}</span>
              <button type="button" className={asking === "revoke" ? "danger" : undefined} disabled={busy} onClick={asking === "revoke" ? onRevoke : onReplace}>
                {QUESTION[asking].button}
              </button>
              <button type="button" ref={keep} className="secondary" disabled={busy} onClick={() => onAsk(null)}>
                Keep
              </button>
            </span>
          ) : (
            <>
              {apiKey.status === "active" && (
                <button type="button" className="secondary" disabled={busy} onClick={() => onAsk("replace")} aria-label={`Replace key created ${created}`}>
                  Replace
                </button>
              )}
              {apiKey.status !== "revoked" && (
                <button type="button" className="text-button" disabled={busy} onClick={() => onAsk("revoke")} aria-label={`Revoke key created ${created}`}>
                  Revoke
                </button>
              )}
            </>
          )}
        </td>
      )}
    </tr>
  );
}
