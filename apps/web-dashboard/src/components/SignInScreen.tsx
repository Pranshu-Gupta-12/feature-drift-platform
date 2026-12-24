import { CREATE_ACCOUNT_PATH, SIGN_IN_PATH } from "../api/session";
import type { SignInReason } from "../lib/signin";
import { Footer } from "./Footer";
import { Arrow } from "./Icons";
import { ThemeButton } from "./ThemeButton";

/**
 * The signed-out page (production): the API Gateway's browser sign-in
 * starts at /auth/login, which sends the user to the organisation's
 * identity provider and back; "Create account" (Task 39E) goes to the same
 * provider's sign-up form.
 */
export function SignInScreen({ state, reason = null }: { state: "checking" | "signed-out" | "unavailable"; reason?: SignInReason | null }) {
  return (
    <div className="app signin">
      <header className="masthead">
        <div className="masthead-row">
          <p className="wordmark">Feature Drift</p>
          <ThemeButton />
        </div>
      </header>
      <main className="content">
        <div className="signin-lead">
          <h1>Get notified when your model&apos;s data changes</h1>
          {state === "checking" && (
            <p role="status" className="status">
              Checking your session…
            </p>
          )}
          {state === "unavailable" && (
            <p role="alert" className="status error">
              Sign-in is currently unavailable. Please try again later.
            </p>
          )}
          {state === "signed-out" && reason === "verify-email" && (
            <p role="alert" className="status warn" data-testid="signin-reason">
              Please verify your e-mail address using the link we sent you, then sign in again.
            </p>
          )}
          {state === "signed-out" && reason === "no-access" && (
            <p role="alert" className="status error" data-testid="signin-reason">
              This account has no active workspace. Please request an invitation from a workspace owner.
            </p>
          )}
          {state === "signed-out" && (
            <>
              <div className="form-actions" data-testid="session-bar">
                <span className="visually-hidden">You are not signed in.</span>
                <a className="button-link" href={SIGN_IN_PATH}>
                  Sign in
                  <Arrow />
                </a>
                <a className="button-link button-link--secondary" href={CREATE_ACCOUNT_PATH}>
                  Create account
                  <Arrow />
                </a>
              </div>
              <p className="note">To join an existing workspace, register with the e-mail address that received the invitation.</p>
            </>
          )}
        </div>
        <section className="band" aria-labelledby="what-heading">
          <h2 id="what-heading">Features</h2>
          <div className="pillars">
            <div>
              <h3>Drift</h3>
              <p>Identify which model inputs have changed.</p>
            </div>
            <div>
              <h3>Accuracy</h3>
              <p>Monitor prediction accuracy over time.</p>
            </div>
            <div>
              <h3>Alerts</h3>
              <p>Receive an e-mail when a limit is exceeded.</p>
            </div>
            <div>
              <h3>Repair</h3>
              <p>Train a replacement model.</p>
            </div>
          </div>
        </section>
      </main>
      <Footer>Your model remains in your own system.</Footer>
    </div>
  );
}
