import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "../App";
import { formatValue } from "./SeriesChart";

// The app shell: sign-in, the collapsible sidebar with icons, a page title
// per view.

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const ALICE = { subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role: "ml_engineer", expires_at: "2026-12-30T00:00:00Z" };

describe("app shell (signed in)", () => {
  beforeEach(() => {
    vi.stubGlobal("fetch", vi.fn(async () => json(ALICE)));
  });

  it("the sidebar switches views with the arrow keys (vertical tabs) and the page title follows", async () => {
    render(<App />);
    await screen.findByTestId("session-bar");
    expect(screen.getByRole("heading", { level: 2, name: "Drift" })).toBeTruthy();
    expect(screen.getByRole("tablist").getAttribute("aria-orientation")).toBe("vertical");
    fireEvent.keyDown(screen.getByRole("tab", { name: "Drift" }), { key: "ArrowDown" });
    expect(screen.getByRole("heading", { level: 2, name: "Accuracy" })).toBeTruthy();
    fireEvent.keyDown(screen.getByRole("tab", { name: "Accuracy" }), { key: "ArrowDown" });
    expect(screen.getByRole("heading", { level: 2, name: "Reprocess jobs" })).toBeTruthy();
    fireEvent.keyDown(screen.getByRole("tab", { name: "Reprocess jobs" }), { key: "ArrowDown" });
    expect(screen.getByRole("heading", { level: 2, name: "Alerts" })).toBeTruthy();
    fireEvent.keyDown(screen.getByRole("tab", { name: "Alerts" }), { key: "ArrowUp" });
    expect(screen.getByRole("tab", { name: "Reprocess jobs" }).getAttribute("aria-selected")).toBe("true");
  });

  it("the sidebar toggle collapses to icons and back, and says what it will do", async () => {
    const { container } = render(<App />);
    await screen.findByTestId("session-bar");
    const toggle = screen.getByRole("button", { name: "Hide the sidebar" });
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(toggle.getAttribute("aria-controls")).toBe("sidebar");
    fireEvent.click(toggle);
    expect(container.querySelector(".app")!.className).toContain("app--collapsed");
    expect(screen.getByRole("button", { name: "Show the sidebar" }).getAttribute("aria-expanded")).toBe("false");
    // collapsed, every view keeps its accessible name
    expect(screen.getAllByRole("tab").map((t) => t.textContent)).toEqual(["Models", "Drift", "Accuracy", "Reprocess jobs", "Alerts"]);
    fireEvent.click(screen.getByRole("button", { name: "Show the sidebar" }));
    expect(container.querySelector(".app")!.className).not.toContain("app--collapsed");
  });

  it("each view has an icon hidden from screen readers", async () => {
    render(<App />);
    await screen.findByTestId("session-bar");
    for (const tab of screen.getAllByRole("tab")) {
      expect(tab.querySelector("svg.icon")!.getAttribute("aria-hidden")).toBe("true");
    }
  });

  it("chart values keep four significant digits", () => {
    expect(formatValue(0.417312)).toBe("0.4173");
    expect(formatValue(18.234)).toBe("18.23");
    expect(formatValue(123456)).toBe("1.23e+5");
    expect(formatValue(0)).toBe("0");
  });
});

describe("sign-in screen", () => {
  it("signed out: a Sign in heading, Sign in and Create account links (Task 39E), decorative art hidden from screen readers, no app", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => json({ error: "not signed in" }, 401)));
    const { container } = render(<App navigate={vi.fn()} />);
    const link = await screen.findByRole("link", { name: "Sign in" });
    expect(link.getAttribute("href")).toBe("/auth/login");
    expect(screen.getByRole("link", { name: "Create account" }).getAttribute("href")).toBe("/auth/register");
    expect(screen.getByRole("heading", { level: 1, name: "Sign in" })).toBeTruthy();
    expect(container.querySelector(".signin-art")!.getAttribute("aria-hidden")).toBe("true");
    expect(screen.queryByRole("tablist")).toBeNull();
    expect(screen.queryByTestId("signin-reason")).toBeNull();
  });

  it("Task 34: after the gateway's verify-email or no-access redirect, says why, still offers Sign in", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => json({ error: "not signed in" }, 401)));
    for (const [search, text] of [
      ["?signin=verify-email", /verify your e-mail address/],
      ["?signin=no-access", /no workspace it can use/],
    ] as const) {
      window.history.replaceState(null, "", "/" + search);
      const { unmount } = render(<App navigate={vi.fn()} />);
      const msg = await screen.findByTestId("signin-reason");
      expect(msg.getAttribute("role")).toBe("alert");
      expect(msg.textContent).toMatch(text);
      expect(screen.getByRole("link", { name: "Sign in" }).getAttribute("href")).toBe("/auth/login");
      unmount();
    }
    window.history.replaceState(null, "", "/");
  });
});
