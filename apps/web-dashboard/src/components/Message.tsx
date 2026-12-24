import { useCallback, useRef } from "react";
import type { ApiResult } from "../api/client";

export type Msg = { kind: "alert" | "status"; text: string; details?: string[] } | null;

/** What the last action did, or why it failed; details are the server's own words. */
export function Message({ msg }: { msg: Msg }) {
  if (!msg) return null;
  return (
    <div role={msg.kind} className={msg.kind === "alert" ? "status error" : "status"}>
      <p>{msg.text}</p>
      {msg.details && msg.details.length > 0 && (
        <ul>
          {msg.details.map((d) => (
            <li key={d}>{d}</li>
          ))}
        </ul>
      )}
    </div>
  );
}

/**
 * Shows why a call failed (or ends the session on a 401); true when it did.
 * `explain` puts a status (0: no answer) and the server's messages in words.
 */
export function useFailed(show: (m: Msg) => void, explain: (status: number, messages: string[]) => Omit<NonNullable<Msg>, "kind">, onUnauthorized?: () => void) {
  const now = useRef({ show, explain, onUnauthorized });
  now.current = { show, explain, onUnauthorized };
  return useCallback((r: ApiResult<unknown>): boolean => {
    if (r.kind === "ok") return false;
    if (r.kind === "error" && r.status === 401 && now.current.onUnauthorized) now.current.onUnauthorized();
    else now.current.show({ kind: "alert", ...(r.kind === "error" ? now.current.explain(r.status, r.messages) : now.current.explain(0, [])) });
    return true;
  }, []);
}
