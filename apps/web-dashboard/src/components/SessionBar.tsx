import { SIGN_IN_PATH, type SessionInfo } from "../api/session";
import { roleText } from "../lib/team";
import { ThemeButton } from "./ThemeButton";

interface Props {
  info: SessionInfo | null;
  busy: boolean;
  onSignOut: () => void;
}

/**
 * Who is signed in (from the API Gateway's /auth/session), with Sign out;
 * or a Sign in link to the gateway's /auth/login. Every value is rendered
 * as text.
 */
export function SessionBar({ info, busy, onSignOut }: Props) {
  if (info === null) {
    return (
      <p className="session" data-testid="session-bar">
        <span>You are not signed in.</span>
        <a href={SIGN_IN_PATH}>Sign in</a>
      </p>
    );
  }
  return (
    <div className="session" data-testid="session-bar">
      <p className="session-who">
        <span className="session-name" title={info.subject}>
          Signed in as <strong>{info.subject}</strong>
        </span>{" "}
        <span className="session-where">{roleText(info.role)}</span>
      </p>
      <ThemeButton />
      <button type="button" className="secondary" onClick={onSignOut} disabled={busy}>
        Sign out
      </button>
    </div>
  );
}
