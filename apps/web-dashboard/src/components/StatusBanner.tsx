export type ViewStatus =
  | { kind: "idle" }
  | { kind: "loading" }
  | { kind: "empty" }
  | { kind: "error"; status: number; messages: string[] }
  | { kind: "network" };

const STATUS_TEXT: Record<number, string> = {
  400: "The request was not accepted.",
  401: "Your session has expired. Please sign in again.",
  403: "Your role does not permit viewing these results.",
  404: "The model version was not found.",
  500: "The service is currently unavailable. Please try again later.",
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
          No results for this period.
        </p>
      );
    case "network":
      return (
        <p role="alert" className="status error">
          The service could not be reached. Please try again.
        </p>
      );
    case "error":
      return (
        <div role="alert" className="status error">
          <p>{STATUS_TEXT[status.status] ?? `An unexpected error occurred (${status.status}).`}</p>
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
