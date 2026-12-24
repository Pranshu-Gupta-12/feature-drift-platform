import { useEffect, useRef, useState, type FormEvent } from "react";
import { addEmail, confirmEmail, fetchChannels, removeChannel, sendEmailCode, type Channel } from "../api/client";
import { canManageEmails, emailErrorText, emailProblem } from "../lib/emails";
import { shortText } from "../lib/time";
import { Message, useFailed, type Msg } from "./Message";

interface Props {
  token: string;
  role: string | undefined;
  /** True while the Alerts view is shown: a hidden view does not load. */
  active: boolean;
  onUnauthorized?: () => void;
}

/**
 * The addresses that receive the workspace's alerts (Task 44, ADR-0036). An
 * address is used only after the code sent to it has been entered; the
 * server returns it partly hidden.
 */
export function AlertEmails(props: Props) {
  return (
    <section className="card" aria-labelledby="emails-heading">
      <h3 id="emails-heading">E-mail addresses</h3>
      <p>Alerts are sent to these addresses.</p>
      {canManageEmails(props.role) ? <Addresses {...props} /> : <p className="note">Only an owner or administrator can manage e-mail addresses.</p>}
    </section>
  );
}

const nameOf = (c: Channel) => c.config.recipient_masked ?? "address";

function Addresses({ token, active, onUnauthorized }: Props) {
  const [channels, setChannels] = useState<Channel[] | null>(null);
  const [address, setAddress] = useState("");
  const [confirming, setConfirming] = useState<string | null>(null);
  const [removing, setRemoving] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg>(null);
  const failed = useFailed(setMsg, (status, messages) => ({ text: emailErrorText(status, messages[0]) }), onUnauthorized);

  useEffect(() => {
    if (!active) return;
    let live = true;
    void fetchChannels(token).then((r) => {
      if (live && !failed(r) && r.kind === "ok") setChannels(r.data.filter((c) => c.type === "email"));
    });
    return () => {
      live = false;
    };
  }, [active, token, failed]);

  const problem = emailProblem(address);
  const pending = channels?.find((c) => c.id === confirming);

  /** Runs one action at a time; its message replaces the last one. */
  const run = async (action: () => Promise<void>) => {
    setBusy(true);
    setMsg(null);
    await action();
    setBusy(false);
  };

  const sendCode = async (c: Channel) => {
    const r = await sendEmailCode(c.id, token);
    if (!failed(r)) setMsg({ kind: "status", text: `A confirmation code was sent to ${nameOf(c)}. It is valid for 15 minutes.` });
  };

  const add = (e: FormEvent) => {
    e.preventDefault();
    if (problem) return;
    void run(async () => {
      const r = await addEmail(address.trim(), token);
      if (failed(r) || r.kind !== "ok") return;
      setChannels((cur) => [r.data, ...(cur ?? [])]);
      setAddress("");
      setConfirming(r.data.id);
      await sendCode(r.data);
    });
  };

  const confirm = (c: Channel, code: string) =>
    run(async () => {
      const r = await confirmEmail(c.id, code, token);
      if (failed(r) || r.kind !== "ok") return;
      setChannels((cur) => (cur ?? []).map((x) => (x.id === c.id ? r.data : x)));
      setConfirming(null);
      setMsg({ kind: "status", text: "Address confirmed." });
    });

  const remove = (c: Channel) =>
    run(async () => {
      const r = await removeChannel(c.id, token);
      setRemoving(null);
      if (failed(r)) return;
      setChannels((cur) => (cur ?? []).filter((x) => x.id !== c.id));
      if (confirming === c.id) setConfirming(null);
      setMsg({ kind: "status", text: "Address removed." });
    });

  return (
    <>
      <form aria-label="Add an e-mail address" onSubmit={add} noValidate>
        <label>
          E-mail address
          <input type="email" autoComplete="off" value={address} disabled={busy} onChange={(e) => setAddress(e.target.value)} />
        </label>
        {address !== "" && problem && <p className="note">{problem}</p>}
        <button type="submit" disabled={busy || problem !== null}>
          Add address
        </button>
      </form>
      <Message msg={msg} />
      {pending && <CodeForm key={pending.id} address={nameOf(pending)} busy={busy} onConfirm={(code) => void confirm(pending, code)} onSend={() => void run(() => sendCode(pending))} />}
      {channels === null && !msg && active && <p className="note">Loading…</p>}
      {channels?.length === 0 && <p className="note">No e-mail addresses added.</p>}
      {channels && channels.length > 0 && (
        <table className="jobs">
          <caption className="visually-hidden">E-mail addresses, newest first</caption>
          <thead>
            <tr>
              <th scope="col">Status</th>
              <th scope="col">Address</th>
              <th scope="col">Added (IST)</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {channels.map((c) => (
              <EmailRow
                key={c.id}
                channel={c}
                busy={busy}
                removing={removing === c.id}
                onEnterCode={() => setConfirming(c.id)}
                onAskRemove={(ask) => setRemoving(ask ? c.id : null)}
                onRemove={() => void remove(c)}
              />
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}

function CodeForm({ address, busy, onConfirm, onSend }: { address: string; busy: boolean; onConfirm: (code: string) => void; onSend: () => void }) {
  const [code, setCode] = useState("");
  const field = useRef<HTMLInputElement>(null);
  useEffect(() => field.current?.focus(), []);
  return (
    <form
      aria-label={`Confirm ${address}`}
      onSubmit={(e) => {
        e.preventDefault();
        onConfirm(code.trim());
      }}
    >
      <label>
        Confirmation code
        <input ref={field} autoComplete="one-time-code" spellCheck={false} value={code} readOnly={busy} onChange={(e) => setCode(e.target.value)} />
      </label>
      <span className="confirm">
        <button type="submit" disabled={busy || code.trim() === ""}>
          Confirm address
        </button>
        <button type="button" className="secondary" disabled={busy} onClick={onSend}>
          Send a new code
        </button>
      </span>
    </form>
  );
}

interface RowProps {
  channel: Channel;
  busy: boolean;
  removing: boolean;
  onEnterCode: () => void;
  onAskRemove: (ask: boolean) => void;
  onRemove: () => void;
}

function EmailRow({ channel, busy, removing, onEnterCode, onAskRemove, onRemove }: RowProps) {
  const keep = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (removing) keep.current?.focus();
  }, [removing]);
  return (
    <tr className={channel.verified ? "state--on" : undefined} data-testid="email-row" onKeyDown={(e) => e.key === "Escape" && removing && onAskRemove(false)}>
      <td data-label="Status">
        <span className="job-status">{channel.verified ? "Confirmed" : "Not confirmed"}</span>
      </td>
      <td data-label="Address">{nameOf(channel)}</td>
      <td data-label="Added (IST)" className="num">
        {shortText(channel.created_at)}
      </td>
      <td data-label="Actions">
        {removing ? (
          <span className="confirm">
            <span>Remove this address? It will receive no further alerts.</span>
            <button type="button" className="danger" disabled={busy} onClick={onRemove}>
              Remove
            </button>
            <button type="button" ref={keep} className="secondary" disabled={busy} onClick={() => onAskRemove(false)}>
              Keep
            </button>
          </span>
        ) : (
          <>
            {!channel.verified && (
              <button type="button" className="secondary" disabled={busy} onClick={onEnterCode} aria-label={`Enter code for ${nameOf(channel)}`}>
                Enter code
              </button>
            )}
            <button type="button" className="text-button" disabled={busy} onClick={() => onAskRemove(true)} aria-label={`Remove ${nameOf(channel)}`}>
              Remove
            </button>
          </>
        )}
      </td>
    </tr>
  );
}
