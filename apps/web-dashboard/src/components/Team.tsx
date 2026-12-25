import { useEffect, useRef, useState, type FormEvent } from "react";
import { changeRole, fetchTeam, invite, removePerson, type ApiResult, type Person, type Role } from "../api/client";
import { emailProblem } from "../lib/emails";
import { canManageTeam, ROLES, roleText, teamErrorText } from "../lib/team";
import { Message, useFailed, type Msg } from "./Message";

interface Props {
  token: string;
  role: string | undefined;
  /** True while the Settings view is shown: a hidden view does not load. */
  active: boolean;
  onUnauthorized?: () => void;
}

/**
 * The people of the workspace (Task 45, ADR-0037). An invited person joins
 * by signing in with the invited address (ADR-0024); no e-mail is sent.
 */
export function Team(props: Props) {
  return (
    <section className="card" aria-labelledby="team-heading">
      <h3 id="team-heading">Team</h3>
      <p>Invite team members and manage their roles.</p>
      {canManageTeam(props.role) ? <People {...props} /> : <p className="note">Only an owner can manage the team.</p>}
    </section>
  );
}

type Change = "role" | "remove";

function People({ token, active, onUnauthorized }: Props) {
  const [people, setPeople] = useState<Person[] | null>(null);
  const [open, setOpen] = useState<{ id: string; what: Change } | null>(null);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg>(null);
  const failed = useFailed(setMsg, (status, messages) => ({ text: teamErrorText(status, messages[0]) }), onUnauthorized);

  useEffect(() => {
    if (!active) return;
    let live = true;
    void fetchTeam(token).then((r) => {
      if (live && !failed(r) && r.kind === "ok") setPeople(r.data);
    });
    return () => {
      live = false;
    };
  }, [active, token, failed]);

  /** Runs one change at a time; true when it was made. */
  const run = async <T,>(call: Promise<ApiResult<T>>, text: string, update: (list: Person[], data: T) => Person[]): Promise<boolean> => {
    setBusy(true);
    setMsg(null);
    const r = await call;
    setBusy(false);
    setOpen(null);
    if (failed(r) || r.kind !== "ok") return false;
    setPeople((cur) => update(cur ?? [], r.data));
    setMsg({ kind: "status", text });
    return true;
  };

  return (
    <>
      <Invite busy={busy} onInvite={(email, role) => run(invite(email, role, token), `${email} has been invited.`, (list, p) => [p, ...list])} />
      <Message msg={msg} />
      {people === null && !msg && active && <p className="note">Loading…</p>}
      {people && people.length > 0 && (
        <table className="jobs">
          <caption className="visually-hidden">Team members, newest first</caption>
          <thead>
            <tr>
              <th scope="col">Status</th>
              <th scope="col">E-mail address</th>
              <th scope="col">Role</th>
              <th scope="col">Actions</th>
            </tr>
          </thead>
          <tbody>
            {people.map((p) => (
              <PersonRow
                key={p.id}
                person={p}
                busy={busy}
                open={open?.id === p.id ? open.what : null}
                onOpen={(what) => setOpen(what && { id: p.id, what })}
                onRole={(role) => void run(changeRole(p.id, role, token), "Role changed. It takes effect within 5 minutes.", (list, now) => list.map((x) => (x.id === p.id ? now : x)))}
                onRemove={() => void run(removePerson(p.id, token), `${p.email} has been removed.`, (list) => list.filter((x) => x.id !== p.id))}
              />
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}

function RoleSelect({ value, busy, onChange }: { value: Role; busy: boolean; onChange: (r: Role) => void }) {
  return (
    <label>
      Role
      <select value={value} disabled={busy} onChange={(e) => onChange(e.target.value as Role)}>
        {ROLES.map((r) => (
          <option key={r} value={r}>
            {roleText(r)}
          </option>
        ))}
      </select>
    </label>
  );
}

function Invite({ busy, onInvite }: { busy: boolean; onInvite: (email: string, role: Role) => Promise<boolean> }) {
  const [email, setEmail] = useState("");
  const [role, setRole] = useState<Role>("viewer");
  const problem = emailProblem(email);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!problem && (await onInvite(email.trim(), role))) setEmail("");
  };
  return (
    <form aria-label="Invite a person" onSubmit={(e) => void submit(e)} noValidate>
      <div className="field-row">
        <label>
          E-mail address
          <input type="email" autoComplete="off" value={email} disabled={busy} onChange={(e) => setEmail(e.target.value)} />
        </label>
        <RoleSelect value={role} busy={busy} onChange={setRole} />
      </div>
      {email !== "" && problem && <p className="note">{problem}</p>}
      <p className="note">No invitation e-mail is sent. Ask the person to create an account with this e-mail address.</p>
      <p className="note">Each person can use one workspace at a time. A person who already has a workspace will move to this one at the next sign-in.</p>
      <button type="submit" disabled={busy || problem !== null}>
        Invite
      </button>
    </form>
  );
}

interface RowProps {
  person: Person;
  busy: boolean;
  open: Change | null;
  onOpen: (what: Change | null) => void;
  onRole: (role: Role) => void;
  onRemove: () => void;
}

function PersonRow({ person, busy, open, onOpen, onRole, onRemove }: RowProps) {
  const keep = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (open === "remove") keep.current?.focus();
  }, [open]);
  return (
    <tr className={person.status === "active" ? "state--on" : undefined} data-testid="person-row" onKeyDown={(e) => e.key === "Escape" && open && onOpen(null)}>
      <td data-label="Status">
        <span className="job-status">{person.status === "active" ? "Joined" : "Invited"}</span>
      </td>
      <td data-label="E-mail address">{person.email}</td>
      <td data-label="Role">{open === "role" ? <RoleForm current={person.role} busy={busy} onSave={onRole} onCancel={() => onOpen(null)} /> : roleText(person.role)}</td>
      <td data-label="Actions">
        {open === "remove" && (
          <span className="confirm">
            <span>Remove this person? Access ends within 5 minutes.</span>
            <button type="button" className="danger" disabled={busy} onClick={onRemove}>
              Remove
            </button>
            <button type="button" ref={keep} className="secondary" disabled={busy} onClick={() => onOpen(null)}>
              Keep
            </button>
          </span>
        )}
        {open === null && (
          <>
            <button type="button" className="secondary" disabled={busy} onClick={() => onOpen("role")} aria-label={`Change role of ${person.email}`}>
              Change role
            </button>
            <button type="button" className="text-button" disabled={busy} onClick={() => onOpen("remove")} aria-label={`Remove ${person.email}`}>
              Remove
            </button>
          </>
        )}
      </td>
    </tr>
  );
}

function RoleForm({ current, busy, onSave, onCancel }: { current: Role; busy: boolean; onSave: (r: Role) => void; onCancel: () => void }) {
  const [role, setRole] = useState(current);
  return (
    <form
      className="row-form"
      aria-label="Change role"
      onSubmit={(e) => {
        e.preventDefault();
        if (role !== current) onSave(role);
      }}
    >
      <RoleSelect value={role} busy={busy} onChange={setRole} />
      <span className="confirm">
        <button type="submit" disabled={busy || role === current}>
          Save
        </button>
        <button type="button" className="secondary" disabled={busy} onClick={onCancel}>
          Cancel
        </button>
      </span>
    </form>
  );
}
