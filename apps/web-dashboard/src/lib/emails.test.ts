import { describe, expect, it } from "vitest";
import { canManageEmails, emailErrorText, emailProblem } from "./emails";

describe("alert e-mail addresses (Task 44)", () => {
  it("are for owners and administrators", () => {
    expect(["owner", "admin", undefined].every(canManageEmails)).toBe(true);
    expect(["ml_engineer", "viewer", "billing_admin"].some(canManageEmails)).toBe(false);
  });

  it("must look like one address", () => {
    expect(emailProblem("")).toBe("Enter an e-mail address.");
    for (const bad of ["priya", "priya@", "a@b", "a b@example.com", "a@example.com, b@example.com"]) expect(emailProblem(bad), bad).toBe("Enter a valid e-mail address.");
    expect(emailProblem(" priya@example.com ")).toBeNull();
  });

  it("says why a code was refused", () => {
    expect(emailErrorText(422, "invalid_code")).toBe("The code is incorrect.");
    expect(emailErrorText(422, "code_exhausted")).toBe("Too many incorrect codes were entered. Please request a new code.");
    expect(emailErrorText(422, "code_expired")).toBe("The code has expired. Please request a new code.");
    expect(emailErrorText(422, "no_pending_code")).toBe("Please request a new code.");
    expect(emailErrorText(422, "verification_failed")).toBe("The e-mail could not be sent. Please check the address or try again later.");
    expect(emailErrorText(429)).toBe("A code was sent less than one minute ago. Please wait before requesting another.");
    expect(emailErrorText(403)).toBe("Your role does not permit managing e-mail addresses.");
    expect(emailErrorText(0)).toBe("The service could not be reached. Please try again.");
  });
});
