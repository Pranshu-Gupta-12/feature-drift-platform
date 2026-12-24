// Pure helpers of the E-mail addresses part of the Alerts view (Task 44,
// ADR-0036). The codes are the Notification Service's (channels.go).

/** Only an owner or administrator; undefined in development (the server decides). */
export const canManageEmails = (role: string | undefined): boolean => role === undefined || role === "owner" || role === "admin";

/** Why the address cannot be added, or null. The server checks it again. */
export function emailProblem(text: string): string | null {
  if (text.trim() === "") return "Enter an e-mail address.";
  return /^[^\s@,;<>]+@[^\s@,;<>]+\.[^\s@,;<>]+$/.test(text.trim()) ? null : "Enter a valid e-mail address.";
}

const REFUSED: Partial<Record<string, string>> = {
  invalid_code: "The code is incorrect.",
  code_exhausted: "Too many incorrect codes were entered. Please request a new code.",
  code_expired: "The code has expired. Please request a new code.",
  no_pending_code: "Please request a new code.",
};

export function emailErrorText(status: number, code = ""): string {
  switch (status) {
    case 400:
      return "The address or code was not accepted.";
    case 403:
      return "Your role does not permit managing e-mail addresses.";
    case 404:
    case 409:
      return "This address has already been removed.";
    case 422:
      return REFUSED[code] ?? "The e-mail could not be sent. Please check the address or try again later.";
    case 429:
      return "A code was sent less than one minute ago. Please wait before requesting another.";
    default:
      return "The service could not be reached. Please try again.";
  }
}
