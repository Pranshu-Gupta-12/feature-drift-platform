import { describe, expect, it } from "vitest";
import { signInReason } from "./signin";

describe("signInReason (Task 34)", () => {
  it("reads the gateway's two reasons", () => {
    expect(signInReason("?signin=verify-email")).toBe("verify-email");
    expect(signInReason("?x=1&signin=no-access")).toBe("no-access");
  });
  it("ignores anything else", () => {
    for (const s of ["", "?", "?signin=", "?signin=VERIFY-EMAIL", "?signin=<script>", "?reason=verify-email"]) {
      expect(signInReason(s)).toBeNull();
    }
  });
});
