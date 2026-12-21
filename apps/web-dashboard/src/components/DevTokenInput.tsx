interface Props {
  token: string;
  onChange: (token: string) => void;
}

/**
 * DEVELOPMENT ONLY. Rendered only when import.meta.env.DEV is true, so it
 * is removed from production builds. The token lives in React state only:
 * it is never written to localStorage, sessionStorage, cookies, the URL or
 * the console, and it is gone after a reload. The production login is the
 * API Gateway's browser login (Task 24, ADR-0014).
 */
export function DevTokenInput({ token, onChange }: Props) {
  return (
    <section className="dev-token" data-testid="dev-token-input">
      <label>
        <strong>DEVELOPMENT ONLY — not the production login.</strong> OIDC bearer token
        <input
          type="password"
          autoComplete="off"
          spellCheck={false}
          value={token}
          onChange={(e) => onChange(e.target.value)}
        />
      </label>
    </section>
  );
}
