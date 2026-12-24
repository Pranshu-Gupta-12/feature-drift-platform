import { CREATE_ACCOUNT_PATH, SIGN_IN_PATH } from "../api/session";
import type { SignInReason } from "../lib/signin";

/**
 * The signed-out page (production): the API Gateway's browser sign-in
 * starts at /auth/login, which sends the user to the organisation's
 * identity provider and back; "Create account" (Task 39E) goes to the same
 * provider's sign-up form. The left side shows what the product watches
 * for: a feature's drift trace leaving its baseline and crossing the alert
 * threshold.
 */
export function SignInScreen({ state, reason = null }: { state: "checking" | "signed-out" | "unavailable"; reason?: SignInReason | null }) {
  return (
    <div className="signin">
      <div className="signin-art" aria-hidden="true">
        <DriftTrace />
        <p>Know when a model's inputs stop looking like what it was trained on.</p>
      </div>
      <main className="signin-panel">
        <p className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Feature drift</span>
        </p>
        <h1>Sign in</h1>
        {state === "checking" && (
          <p role="status" className="status">
            Checking your session…
          </p>
        )}
        {state === "unavailable" && (
          <p role="alert" className="status error">
            Sign-in is unavailable. Try again later.
          </p>
        )}
        {state === "signed-out" && reason === "verify-email" && (
          <p role="alert" className="status warn" data-testid="signin-reason">
            Check your inbox: open the link we sent to verify your e-mail address, then sign in again.
          </p>
        )}
        {state === "signed-out" && reason === "no-access" && (
          <p role="alert" className="status error" data-testid="signin-reason">
            This account has no workspace it can use. Ask a workspace owner to invite you, then sign in again.
          </p>
        )}
        {state === "signed-out" && (
          <>
            <p>New here? Create an account: it gets its own workspace. Invited by a teammate? Create it with the invited e-mail address to join their workspace.</p>
            <div className="session" data-testid="session-bar">
              <span className="visually-hidden">You are not signed in.</span>
              <a className="button-link" href={SIGN_IN_PATH}>
                Sign in
              </a>
              <a className="button-link button-link--secondary" href={CREATE_ACCOUNT_PATH}>
                Create account
              </a>
            </div>
          </>
        )}
      </main>
    </div>
  );
}

const W = 640;
const H = 280;
const BASE = 200;
const THRESHOLD = 96;

/** A deterministic trace: steady near the baseline, then drifting past the threshold. */
const TRACE = Array.from({ length: 81 }, (_, i) => {
  const x = (i / 80) * W;
  const drift = i > 44 ? ((i - 44) / 36) ** 1.8 * 150 : 0;
  const wobble = Math.sin(i * 0.9) * 7 + Math.sin(i * 2.3) * 4;
  return { x, y: Math.max(24, BASE - drift + wobble) };
});
const TRACE_PATH = TRACE.map((p, i) => `${i === 0 ? "M" : "L"}${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ");
const ABOVE = TRACE.filter((p) => p.y < THRESHOLD);
const BREACH_PATH =
  ABOVE.length > 1
    ? `M${ABOVE[0]!.x.toFixed(1)},${THRESHOLD} ` + ABOVE.map((p) => `L${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ") + ` L${ABOVE[ABOVE.length - 1]!.x.toFixed(1)},${THRESHOLD} Z`
    : "";

function DriftTrace() {
  return (
    <svg viewBox={`0 0 ${W} ${H}`} preserveAspectRatio="none">
      {[40, 120, 200, 260].map((y) => (
        <line key={y} className="art-grid" x1={0} x2={W} y1={y} y2={y} />
      ))}
      <line className="art-baseline" x1={0} x2={W} y1={BASE} y2={BASE} />
      <line className="art-threshold" x1={0} x2={W} y1={THRESHOLD} y2={THRESHOLD} />
      <text className="art-label" x={4} y={BASE - 6}>
        baseline
      </text>
      <text className="art-label" x={4} y={THRESHOLD - 6}>
        alert threshold
      </text>
      {BREACH_PATH && <path className="art-breach" d={BREACH_PATH} />}
      <path className="art-trace" d={TRACE_PATH} />
    </svg>
  );
}
