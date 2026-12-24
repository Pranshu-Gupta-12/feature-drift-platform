import { CREATE_ACCOUNT_PATH, SIGN_IN_PATH } from "../api/session";
import type { SignInReason } from "../lib/signin";
import { DriftArt } from "./DriftArt";
import { Footer } from "./Footer";
import { Arrow } from "./Icons";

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
        </div>
      </header>
      <div className="banner banner--tall">
        <DriftArt />
      </div>
      <main className="content">
        <div className="signin-lead">
          <h1>Know when your model meets data it was not trained on</h1>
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
              <p className="lead">
                New here? Create an account: it gets its own workspace. Invited by a teammate? Create it with the invited e-mail address to join their workspace.
              </p>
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
            </>
          )}
        </div>
        <section className="band" aria-labelledby="what-heading">
          <h2 id="what-heading">What it watches</h2>
          <div className="pillars">
            <div>
              <h3>Drift</h3>
              <p>Every input of your model is compared with your normal data, every five minutes.</p>
            </div>
            <div>
              <h3>Accuracy</h3>
              <p>Once the correct answers arrive, see day by day how good the predictions were.</p>
            </div>
            <div>
              <h3>Alerts</h3>
              <p>When an input passes the limit of your alert rule, an alert opens here and can be sent by e-mail.</p>
            </div>
          </div>
        </section>
      </main>
      <Footer>Your model stays in your own system. Only its inputs and answers come here.</Footer>
    </div>
  );
}
