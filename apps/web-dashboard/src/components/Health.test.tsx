import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../App";

// Task 42 (ADR-0040): the operator's Health view, through the real App;
// fetch is stubbed.

const HEALTH = "GET /auth/operator/health";
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

const programs = [
  { name: "Drift calculation", running: true, waiting: 1204 },
  { name: "Alert delivery", running: true, waiting: 0 },
];
const points = [
  { at: "2026-12-25T12:24:00Z", received: 110, delay_seconds: 132 },
  { at: "2026-12-25T12:29:00Z", received: 118, delay_seconds: 96 },
];
const health = (over: object = {}) => ({ checked_at: "2026-12-25T12:34:00Z", warnings: [], programs, points, late_after_seconds: 600, ...over });

function stub(answer: () => Response | Promise<Response>, session: object = { operator: true }) {
  const seen: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const req = input instanceof Request ? input : new Request(new URL(String(input), window.location.origin), init);
      const key = `${req.method} ${new URL(req.url).pathname}`;
      seen.push(key);
      if (key === "GET /auth/session") return json({ subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role: "owner", expires_at: "2026-12-30T00:00:00Z", ...session });
      if (key === "GET /v1/models") return json([]);
      if (key === HEALTH) return answer();
      return json({ error: "not found" }, 404);
    }),
  );
  return { asked: () => seen.filter((k) => k === HEALTH).length };
}

async function open() {
  render(<App />);
  fireEvent.click(await screen.findByRole("tab", { name: "Health" }));
}

const view = () => within(screen.getByRole("tabpanel", { name: "Health" }));

afterEach(() => vi.useRealTimers());

describe("Health", () => {
  it.each([[{}], [{ operator: false }], [{ operator: "yes" }]])("is not in the menu of anybody but the operator: %j", async (session) => {
    const { asked } = stub(() => json(health()), session);
    render(<App />);
    expect(await screen.findByRole("tab", { name: "Settings" })).toBeTruthy();
    expect(screen.queryByRole("tab", { name: "Health" })).toBeNull();
    expect(asked()).toBe(0);
  });

  it("asks only when it is opened, and has no model selection", async () => {
    const { asked } = stub(() => json(health()));
    render(<App />);
    await screen.findByRole("tab", { name: "Health" });
    expect(asked()).toBe(0);
    fireEvent.click(screen.getByRole("tab", { name: "Health" }));
    expect(await view().findByText("Everything is working.")).toBeTruthy();
    expect(asked()).toBe(1);
    expect(screen.getByRole("heading", { level: 2, name: "Health" })).toBeTruthy();
    expect(screen.queryByLabelText("Model")).toBeNull();
  });

  it("shows the state, two graphs and one table when all is well", async () => {
    stub(() => json(health()));
    await open();
    expect((await view().findByText("Everything is working.")).closest('[role="status"]')).toBeTruthy();
    expect(view().getByText("Checked at 6:04 pm.")).toBeTruthy();

    const graphs = view().getAllByTestId("series").map((g) => g.textContent);
    expect(graphs).toHaveLength(2);
    expect(graphs[0]).toMatch(/^Predictions received.*every 5 minutes.*118 Latest/);
    expect(graphs[1]).toMatch(/^Drift delay.*in minutes.*1\.6 Latest/);
    expect(view().getByRole("img", { name: "Predictions received, every 5 minutes" })).toBeTruthy();
    expect(view().getAllByText("Limit")).toHaveLength(1);
    expect(view().queryByText("Lowest")).toBeNull();

    const rows = within(view().getByRole("table")).getAllByRole("row").map((r) => [...r.children].map((c) => c.textContent));
    expect(rows).toEqual([
      ["Program", "Status", "Work waiting"],
      ["Drift calculation", "Running", "1,204"],
      ["Alert delivery", "Running", "0"],
    ]);
  });

  it("puts every warning on top, with the time it began", async () => {
    stub(() =>
      json(
        health({
          warnings: [
            { text: "Alert delivery is not running.", since: "2026-12-25T12:14:00Z" },
            { text: "Drift results are more than 10 minutes late for <b>Bank</b>.", since: "2026-12-25T12:20:00Z" },
          ],
          programs: [programs[0], { name: "Alert delivery", running: false, waiting: 3 }],
        }),
      ),
    );
    await open();
    const alert = await view().findByRole("alert");
    expect(within(alert).getAllByRole("listitem").map((x) => x.textContent)).toEqual([
      "Alert delivery is not running. Since 25 Dec, 5:44 pm.",
      "Drift results are more than 10 minutes late for <b>Bank</b>. Since 25 Dec, 5:50 pm.",
    ]);
    expect(view().queryByText("Everything is working.")).toBeNull();
    expect(view().getByRole("row", { name: "Alert delivery Stopped 3" })).toBeTruthy();
  });

  it.each([
    ["a program stopped a moment ago", { programs: [{ name: "Alert delivery", running: false, waiting: 0 }] }],
    ["the queue does not answer", { programs: [] }],
  ])("never says that all is well too early: %s", async (_, over) => {
    stub(() => json(health(over)));
    await open();
    expect(await view().findByText("Something has changed. Checking again.")).toBeTruthy();
    expect(view().queryByText("Everything is working.")).toBeNull();
  });

  it("says when the graphs begin", async () => {
    stub(() => json(health({ points: [] })));
    await open();
    expect(await view().findByText("The graphs begin 5 minutes after the start.")).toBeTruthy();
    expect(view().queryAllByTestId("series")).toHaveLength(0);
  });

  it.each([
    ["no answer", () => Promise.reject(new TypeError("offline"))],
    ["503", () => json({ error: "health unavailable" }, 503)],
    ["another shape", () => json({ programs: "x" })],
    ["a point without a number", () => json(health({ points: [{ at: "2026-12-25T12:24:00Z", received: null, delay_seconds: 1 }] }))],
  ])("says that the check does not answer: %s", async (_, answer) => {
    stub(answer);
    await open();
    expect((await view().findByRole("alert")).textContent).toBe("The health check does not answer. Trying again.");
    expect(view().queryByText("Everything is working.")).toBeNull();
  });

  it("goes back to the sign-in screen when the session has ended", async () => {
    stub(() => json({ error: "not signed in" }, 401));
    await open();
    await waitFor(() => expect(screen.queryByRole("tab", { name: "Health" })).toBeNull());
    expect(screen.getAllByRole("link", { name: /Sign in/ }).length).toBeGreaterThan(0);
  });

  it("checks again every 30 seconds while it is shown, and stops when it is not", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let down = false;
    const { asked } = stub(() => (down ? json({}, 503) : json(health())));
    await open();
    await view().findByText("Everything is working.");
    down = true;
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(asked()).toBe(2);
    expect((await view().findByRole("alert")).textContent).toContain("does not answer");
    expect(view().getAllByTestId("series")).toHaveLength(2); // the last numbers stay, with their time
    down = false;
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(await view().findByText("Everything is working.")).toBeTruthy();
    fireEvent.click(screen.getByRole("tab", { name: "Drift" }));
    const before = asked();
    await act(() => vi.advanceTimersByTimeAsync(120_000));
    expect(asked()).toBe(before);
  });
});
