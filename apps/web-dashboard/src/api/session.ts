// The API Gateway's browser-login endpoints (Task 24, ADR-0014). They are
// not part of the /v1 contract, so the generated client does not cover
// them; these calls, with the operator's Health page (Task 42), are the
// dashboard's only hand-written HTTP requests to the platform (the source
// guards allow exactly these). The session itself is an
// HttpOnly cookie the dashboard never sees: no token is ever read, stored
// or sent from here.

import { parseHealth, type Health } from "../lib/health";

export const SIGN_IN_PATH = "/auth/login";
/** Task 39E (ADR-0033): the same sign-in, but the provider opens its sign-up form. */
export const CREATE_ACCOUNT_PATH = "/auth/register";

export interface SessionInfo {
  subject: string;
  tenant_id: string;
  role: string;
  expires_at: string;
  /** May open the Health page (Task 42); the gateway decides again on every request. */
  operator: boolean;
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
  return { kind: "signed-in", info: { subject: b.subject as string, tenant_id: b.tenant_id as string, role: b.role as string, expires_at: b.expires_at as string, operator: b.operator === true } };
}

export type HealthResult = { kind: "ok"; health: Health } | { kind: "signed-out" } | { kind: "unavailable" };

/** GET /auth/operator/health: how the platform itself is doing, for its operator only. */
export async function fetchHealth(): Promise<HealthResult> {
  try {
    const res = await globalThis.fetch(sameOrigin("/auth/operator/health"), { credentials: "same-origin", headers: { Accept: "application/json" } });
    if (res.status === 401) return { kind: "signed-out" };
    const health = res.status === 200 ? parseHealth(await res.json()) : null;
    return health ? { kind: "ok", health } : { kind: "unavailable" };
  } catch {
    return { kind: "unavailable" };
  }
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
