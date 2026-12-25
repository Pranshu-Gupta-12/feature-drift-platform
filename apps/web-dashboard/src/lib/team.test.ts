import { describe, expect, it } from "vitest";
import { canManageTeam, ROLES, roleText, teamErrorText } from "./team";

// Task 45 (ADR-0037): the Team part of the Settings view.

describe("team", () => {
  it("only an owner manages the team", () => {
    expect(["owner", "admin", "ml_engineer", "viewer", "billing_admin"].map(canManageTeam)).toEqual([true, false, false, false, false]);
  });

  it("names the five roles; an unknown one stays as it is", () => {
    expect(ROLES.map(roleText)).toEqual(["Owner", "Administrator", "ML engineer", "Viewer", "Billing administrator"]);
    expect(roleText("other")).toBe("other");
  });

  it("explains a refusal", () => {
    expect(teamErrorText(409, "the last owner cannot be removed or demoted")).toBe("The workspace must have at least one owner.");
    expect(teamErrorText(409, "a user with this e-mail already exists in this tenant")).toBe("This person is already in the team.");
    expect(teamErrorText(400)).toBe("The e-mail address or role was not accepted.");
    expect(teamErrorText(403)).toBe("Your role does not permit managing the team.");
    expect(teamErrorText(404)).toBe("This person is no longer in the team.");
    expect(teamErrorText(503)).toBe("The service could not be reached. Please try again.");
  });
});
