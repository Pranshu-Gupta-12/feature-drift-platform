// Pure helpers of the Team part of the Settings view (Task 45, ADR-0037).
import type { Role } from "../api/client";

const ROLE_TEXT: Record<Role, string> = { owner: "Owner", admin: "Administrator", ml_engineer: "ML engineer", viewer: "Viewer", billing_admin: "Billing administrator" };

export const ROLES = Object.keys(ROLE_TEXT) as Role[];
export const roleText = (role: string): string => (ROLE_TEXT as Partial<Record<string, string>>)[role] ?? role;

/** Only an owner; undefined in development (the server decides). */
export const canManageTeam = (role: string | undefined): boolean => role === undefined || role === "owner";

export function teamErrorText(status: number, message = ""): string {
  switch (status) {
    case 400:
      return "The e-mail address or role was not accepted.";
    case 403:
      return "Your role does not permit managing the team.";
    case 404:
      return "This person is no longer in the team.";
    case 409:
      return message.includes("last owner") ? "The workspace must have at least one owner." : "This person is already in the team.";
    default:
      return "The service could not be reached. Please try again.";
  }
}
