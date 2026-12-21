export type ViewStatus =
  | { kind: "idle" }
  | { kind: "loading" }
  | { kind: "empty" }
  | { kind: "error"; status: number; messages: string[] }
  | { kind: "network" };

const STATUS_TEXT: Record<number, string> = {
  400: "The query was rejected (400).",
  401: "Not authenticated (401): the token is missing, invalid or expired.",
  403: "Not authorized (403): your role cannot read drift metrics.",
  404: "Model version not found (404).",
  500: "The Query Service failed (500). Try again later.",
};

/** Status messages; server-provided text is rendered as plain text. */
export function StatusBanner({ status }: { status: ViewStatus }) {
  switch (status.kind) {
    case "idle":
      return null;
    case "loading":
      return (
        <p role="status" className="status">
          Loading…
        </p>
      );
    case "empty":
      return (
        <p role="status" className="status">
          No metrics in this window.
        </p>
      );
    case "network":
      return (
        <p role="alert" className="status error">
          The Query Service could not be reached.
        </p>
      );
    case "error":
      return (
        <div role="alert" className="status error">
          <p>{STATUS_TEXT[status.status] ?? `Unexpected response (${status.status}).`}</p>
          {status.messages.length > 0 && (
            <ul>
              {status.messages.map((m, i) => (
                <li key={i}>{m}</li>
              ))}
            </ul>
          )}
        </div>
      );
  }
}
