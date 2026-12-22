/**
 * Why the API Gateway sent the browser back to the sign-in screen (Task 34,
 * ADR-0024): after a sign-in with an e-mail address that is not verified
 * yet, or for an account with no active workspace, /auth/callback redirects
 * to "/?signin=verify-email" or "/?signin=no-access" without a session.
 * Anything else is no reason.
 */
export type SignInReason = "verify-email" | "no-access";

export function signInReason(search: string): SignInReason | null {
  const v = new URLSearchParams(search).get("signin");
  return v === "verify-email" || v === "no-access" ? v : null;
}
