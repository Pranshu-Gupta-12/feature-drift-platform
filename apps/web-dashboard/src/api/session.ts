// The API Gateway's browser-login endpoints (Task 24, ADR-0014). They are
// not part of the /v1 contract, so the generated client does not cover
// them; these two calls are the dashboard's only hand-written HTTP requests
// (the source guards allow exactly these). The session itself is an
// HttpOnly cookie the dashboard never sees: no token is ever read, stored
// or sent from here.

export const SIGN_IN_PATH = "/auth/login";
/** Task 39E (ADR-0033): the same sign-in, but the provider opens its sign-up form. */
export const CREATE_ACCOUNT_PATH = "/auth/register";

export interface SessionInfo {
  subject: string;
  tenant_id: string;
  role: string;
  expires_at: string;
}

export type SessionResult = { kind: "signed-in"; info: SessionInfo } | { kind: "signed-out" } | { kind: "unavailable" };

function sameOrigin(path: string): string {
  return new URL(path, window.location.origin).toString();
}

/** GET /auth/session: who is signed in (401 when nobody is). */
export async function fetchSession(): Promise<SessionResult> {
  let res: Response;
  try {
    res = await globalThis.fetch(sameOrigin("/auth/session"), { credentials: "same-origin", headers: { Accept: "application/json" } });
  } catch {
    return { kind: "unavailable" };
  }
  if (res.status === 401) {
    return { kind: "signed-out" };
  }
  if (res.status !== 200) {
    return { kind: "unavailable" };
  }
  let body: unknown;
  try {
    body = await res.json();
  } catch {
    return { kind: "unavailable" };
  }
  const b = (typeof body === "object" && body !== null ? body : {}) as Record<string, unknown>;
  const fields = ["subject", "tenant_id", "role", "expires_at"] as const;
  if (!fields.every((f) => typeof b[f] === "string")) {
    return { kind: "unavailable" };
  }
  return { kind: "signed-in", info: { subject: b.subject as string, tenant_id: b.tenant_id as string, role: b.role as string, expires_at: b.expires_at as string } };
}

/**
 * POST /auth/logout (same-origin; the gateway checks Origin). Returns where
 * to go next: the provider's end-session URL when it is an http(s) URL, else
 * the dashboard's root. A javascript: or other URL is never followed.
 */
export async function signOut(): Promise<string> {
  try {
    const res = await globalThis.fetch(sameOrigin("/auth/logout"), { method: "POST", credentials: "same-origin", headers: { Accept: "application/json" } });
    const body = (await res.json()) as { logout_url?: unknown };
    if (typeof body.logout_url === "string") {
      const u = new URL(body.logout_url, window.location.origin);
      if (u.protocol === "https:" || u.protocol === "http:") {
        return u.toString();
      }
    }
  } catch {
    // fall through: go to the root, which shows "Sign in"
  }
  return "/";
}
