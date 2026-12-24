import { readFileSync } from "node:fs";
import { join } from "node:path";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "../App";
import type { BaselineSummary, ReprocessJob } from "../api/client";
import { ReprocessView } from "./ReprocessView";

// Task 32 (ADR-0022): the Reprocess jobs view, through the real App and the
// generated client; fetch is stubbed per method and path.

const MODEL = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";
const B_READY = "b0000000-0000-4000-8000-0000000000b1";
const B_PENDING = "b0000000-0000-4000-8000-0000000000b2";
const JSON_TYPE = { "Content-Type": "application/json" };
const VPATH = `/v1/models/${MODEL}/versions/${VERSION}`;

let n = 0;
function job(over: Partial<ReprocessJob> = {}): ReprocessJob {
  n += 1;
  return {
    id: `c0000000-0000-4000-8000-${String(n).padStart(12, "0")}`,
    model_version_id: VERSION,
    baseline_id: B_READY,
    from: "2026-11-01",
    to: "2026-11-30",
    status: "pending",
    days_total: 30,
    days_done: 0,
    created_at: "2026-12-19T09:14:00Z",
    ...over,
  };
}

const B_ROLLING = "99999999-9999-4999-8999-999999999999";
const baselines: BaselineSummary[] = [
  { id: B_ROLLING, model_version_id: VERSION, type: "rolling", stats_status: "ready", created_at: "2026-12-20T08:00:00Z", rolling_window_config: { days: 30 } },
  { id: B_PENDING, model_version_id: VERSION, type: "static", stats_status: "pending", created_at: "2026-12-19T08:00:00Z" },
  { id: B_READY, model_version_id: VERSION, type: "static", stats_status: "ready", created_at: "2026-12-18T08:00:00Z" },
];

type Handler = (req: Request) => Response | Promise<Response>;
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: JSON_TYPE });

/** fetch stub: "METHOD /path" → handler; every request is recorded. */
function stub(routes: Record<string, Handler>) {
  const seen: Request[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const req = input instanceof Request ? input : new Request(String(input), init);
      if (new URL(req.url).pathname === "/auth/session" && !routes["GET /auth/session"]) {
        return json({ subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role: "ml_engineer", expires_at: "2026-12-30T00:00:00Z" });
      }
      // Task 39E: the picker's names are asked for on every page; not what these tests are about.
      if (new URL(req.url).pathname === "/v1/models") return new Response("[]", { status: 200, headers: { "Content-Type": "application/json" } });
      seen.push(req);
      const key = `${req.method} ${new URL(req.url).pathname}`;
      const h = routes[key];
      return h ? h(req.clone()) : new Response("not found", { status: 404 });
    }),
  );
  return seen;
}

async function openReprocess() {
  fireEvent.change(await screen.findByLabelText("Model ID"), { target: { value: MODEL } });
  fireEvent.change(screen.getByLabelText("Model version ID"), { target: { value: VERSION } });
  fireEvent.click(screen.getByRole("tab", { name: "Reprocess jobs" }));
}

async function loadJobs() {
  fireEvent.click(screen.getByRole("button", { name: "Load jobs" }));
  await screen.findByRole("heading", { name: /Jobs/ });
  await waitFor(() => expect(screen.queryByRole("button", { name: "Loading…" })).toBeNull());
}

describe("Reprocess jobs view (signed in)", () => {
  beforeEach(() => {
    n = 0;
  });

  it("tabs: Drift first, arrow keys switch, the IDs are shared", async () => {
    stub({});
    render(<App />);
    await screen.findByTestId("session-bar");
    const drift = screen.getByRole("tab", { name: "Drift" });
    expect(drift.getAttribute("aria-selected")).toBe("true");
    fireEvent.change(screen.getByLabelText("Model ID"), { target: { value: MODEL } });
    fireEvent.keyDown(drift, { key: "ArrowRight" });
    expect(screen.getByRole("tabpanel").id).toBe("panel-accuracy");
    fireEvent.keyDown(screen.getByRole("tab", { name: "Accuracy" }), { key: "ArrowRight" });
    expect(screen.getByRole("tabpanel").id).toBe("panel-repair");
    fireEvent.keyDown(screen.getByRole("tab", { name: "Repair" }), { key: "ArrowRight" });
    expect(screen.getByRole("tab", { name: "Reprocess jobs" }).getAttribute("aria-selected")).toBe("true");
    expect(screen.getByRole("tabpanel").id).toBe("panel-reprocess");
    expect((screen.getByLabelText("Model ID") as HTMLInputElement).value).toBe(MODEL);
    expect(screen.getByText("Enter a model and version, then Load jobs.")).toBeTruthy();
  });

  it("Load jobs is disabled until both IDs are UUIDs; nothing is fetched before it", async () => {
    const seen = stub({});
    render(<App />);
    await screen.findByTestId("session-bar");
    fireEvent.click(screen.getByRole("tab", { name: "Reprocess jobs" }));
    const load = screen.getByRole("button", { name: "Load jobs" }) as HTMLButtonElement;
    expect(load.disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Model ID"), { target: { value: MODEL } });
    fireEvent.change(screen.getByLabelText("Model version ID"), { target: { value: "not-a-uuid" } });
    expect(load.disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Model version ID"), { target: { value: VERSION } });
    expect(load.disabled).toBe(false);
    expect(seen).toHaveLength(0);
  });

  it("each job state renders its text and its actions; failed reasons and expiry are text", async () => {
    const jobs = [
      job({ status: "pending" }),
      job({ status: "running", days_done: 12 }),
      job({ status: "running", days_done: 5, cancel_requested: true }),
      job({ status: "completed", days_done: 30, expires_at: "2099-01-01T00:00:00Z" }),
      job({ status: "failed", days_done: 0, error: { code: "baseline_unusable", day: "2026-11-01" } }),
      job({ status: "cancelled", days_done: 12 }),
      job({ status: "completed", days_done: 30, expires_at: "2026-01-02T00:00:00Z" }),
      job({ status: "failed", days_done: 1, error: { code: "<img src=x onerror=alert(1)>" } }),
    ];
    const seen = stub({ [`GET ${VPATH}/reprocess-jobs`]: () => json({ jobs }), [`GET ${VPATH}/baselines`]: () => json({ baselines }) });
    const { container } = render(<App />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    await loadJobs();
    const rows = screen.getAllByTestId("job-row");
    expect(rows).toHaveLength(8);
    const text = (i: number) => rows[i]!.textContent ?? "";
    const buttons = (i: number) => within(rows[i]!).queryAllByRole("button").map((b) => b.textContent);
    expect(text(0)).toContain("Pending");
    expect(buttons(0)).toEqual(["Cancel"]);
    expect(text(1)).toContain("Running");
    expect(within(rows[1]!).getByLabelText("12 of 30 days computed")).toBeTruthy();
    expect(text(2)).toContain("Cancelling after the current day");
    expect(buttons(2)).toEqual([]);
    expect(buttons(3)).toEqual(["View results"]);
    expect(text(4)).toContain("The baseline's statistics could not be used on 2026-11-01");
    expect(buttons(4)).toEqual([]);
    expect(text(5)).toContain("12 of 30 days computed");
    expect(buttons(5)).toEqual(["View results"]);
    expect(text(6)).toContain("Results deleted on 2026-01-02");
    expect(buttons(6)).toEqual([]);
    expect(text(7)).toContain("<img src=x onerror=alert(1)>");
    expect(container.querySelector("img")).toBeNull();
    expect(screen.getAllByRole("button", { name: "Cancel job 2026-11-01 to 2026-11-30" })).toHaveLength(2); // pending and running
    const list = seen.find((r) => new URL(r.url).pathname.endsWith("/reprocess-jobs"))!;
    expect(new URL(list.url).searchParams.get("limit")).toBe("20");
    const bl = seen.find((r) => new URL(r.url).pathname.endsWith("/baselines"))!;
    expect(new URL(bl.url).searchParams.get("limit")).toBe("100");
    expect(container.querySelector("table caption")!.textContent).toBe("Reprocess jobs for this version, newest first");
  });

  it("the baseline dropdown offers only ready static baselines; Start's enable rules and the 92-day limit", async () => {
    stub({ [`GET ${VPATH}/reprocess-jobs`]: () => json({ jobs: [] }), [`GET ${VPATH}/baselines`]: () => json({ baselines }) });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    await loadJobs();
    expect(screen.getByText("No reprocess jobs for this version yet.")).toBeTruthy();
    const select = screen.getByLabelText("Baseline") as HTMLSelectElement;
    expect(select.value).toBe(B_READY);
    const opts = Array.from(select.options);
    expect(opts.find((o) => o.value === B_PENDING)!.disabled).toBe(true);
    expect(opts.find((o) => o.value === B_PENDING)!.textContent).toContain("statistics pending");
    expect(opts.find((o) => o.value === B_ROLLING)!.disabled).toBe(true);
    expect(opts.find((o) => o.value === B_ROLLING)!.textContent).toContain("rolling, last 30 days");
    const start = screen.getByRole("button", { name: "Start reprocess" }) as HTMLButtonElement;
    fireEvent.change(screen.getByLabelText("First day (UTC)"), { target: { value: "2026-01-01" } });
    fireEvent.change(screen.getByLabelText("Last day (UTC)"), { target: { value: "2026-04-05" } });
    const note = document.getElementById("day-count")!;
    expect(note.textContent).toContain("95 days · at most 92");
    expect(note.className).toContain("note--error");
    expect(start.disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Last day (UTC)"), { target: { value: "2026-01-30" } });
    expect(note.textContent).toContain("30 days · at most 92");
    expect(start.disabled).toBe(false);
    fireEvent.change(screen.getByLabelText("First day (UTC)"), { target: { value: "2026-02-01" } });
    expect(start.disabled).toBe(true);
    fireEvent.change(select, { target: { value: "" } });
    fireEvent.change(screen.getByLabelText("First day (UTC)"), { target: { value: "2026-01-01" } });
    expect(start.disabled).toBe(true);
  });

  it("Start: 202 prepends the job, highlights it and moves focus to its status; the form keeps its values", async () => {
    const created = job({ status: "pending", from: "2026-01-01", to: "2026-01-30" });
    const seen = stub({
      [`GET ${VPATH}/reprocess-jobs`]: () => json({ jobs: [job({ status: "completed", days_done: 30 })] }),
      [`GET ${VPATH}/baselines`]: () => json({ baselines }),
      [`POST ${VPATH}/reprocess`]: () => json(created, 202),
    });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    await loadJobs();
    fireEvent.change(screen.getByLabelText("First day (UTC)"), { target: { value: "2026-01-01" } });
    fireEvent.change(screen.getByLabelText("Last day (UTC)"), { target: { value: "2026-01-30" } });
    fireEvent.click(screen.getByRole("button", { name: "Start reprocess" }));
    await waitFor(() => expect(screen.getAllByTestId("job-row")).toHaveLength(2));
    const post = seen.find((r) => r.method === "POST")!;
    expect(await post.clone().json()).toEqual({ baseline_id: B_READY, from: "2026-01-01", to: "2026-01-30" });
    const first = screen.getAllByTestId("job-row")[0]!;
    expect(first.className).toContain("job--new");
    expect(first.textContent).toContain("2026-01-01 – 2026-01-30");
    await waitFor(() => expect(document.activeElement?.id).toBe(`job-status-${created.id}`));
    expect((screen.getByLabelText("First day (UTC)") as HTMLInputElement).value).toBe("2026-01-01");
  });

  it.each([
    [429, { error: "too many pending jobs" }, "This tenant already has 3 jobs waiting. Wait for one to start, or cancel one."],
    [409, { error: "baseline statistics not ready" }, "This baseline cannot be used: its statistics are not ready yet, or it is a rolling baseline."],
    [404, { error: "not found" }, "Model version or baseline not found."],
    [400, { errors: [{ field: "from", message: "from is older than the tenant's raw-archive retention" }] }, "from: from is older than the tenant's raw-archive retention"],
  ])("Start: %i shows its message as text", async (status, body, text) => {
    stub({
      [`GET ${VPATH}/reprocess-jobs`]: () => json({ jobs: [] }),
      [`GET ${VPATH}/baselines`]: () => json({ baselines }),
      [`POST ${VPATH}/reprocess`]: () => json(body, status),
    });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    await loadJobs();
    fireEvent.change(screen.getByLabelText("First day (UTC)"), { target: { value: "2026-01-01" } });
    fireEvent.change(screen.getByLabelText("Last day (UTC)"), { target: { value: "2026-01-02" } });
    fireEvent.click(screen.getByRole("button", { name: "Start reprocess" }));
    expect((await screen.findByRole("alert")).textContent).toContain(text);
  });

  it("Cancel asks first; Keep running keeps it; Cancel job posts and updates the row; 409 says it had finished", async () => {
    const running = job({ status: "running", days_done: 3 });
    const pending = job({ status: "pending" });
    const seen = stub({
      [`GET ${VPATH}/reprocess-jobs`]: () => json({ jobs: [running, pending] }),
      [`GET ${VPATH}/baselines`]: () => json({ baselines }),
      [`POST /v1/reprocess-jobs/${running.id}/cancel`]: () => json({ ...running, cancel_requested: true }, 202),
      [`POST /v1/reprocess-jobs/${pending.id}/cancel`]: () => json({ error: "job already finished" }, 409),
      [`GET /v1/reprocess-jobs/${pending.id}`]: () => json({ ...pending, status: "completed", days_done: 30 }),
    });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    await loadJobs();
    const [r0] = screen.getAllByTestId("job-row");
    fireEvent.click(within(r0!).getByRole("button", { name: /Cancel job/ }));
    expect(r0!.textContent).toContain("Cancel this job? Computed days stay until it expires.");
    await waitFor(() => expect(document.activeElement?.textContent).toBe("Keep running"));
    fireEvent.click(within(r0!).getByRole("button", { name: "Keep running" }));
    expect(seen.some((r) => r.method === "POST")).toBe(false);
    fireEvent.click(within(r0!).getByRole("button", { name: /Cancel job/ }));
    fireEvent.keyDown(within(r0!).getByRole("button", { name: "Keep running" }), { key: "Escape" });
    expect(r0!.textContent).not.toContain("Cancel this job?");
    fireEvent.click(within(r0!).getByRole("button", { name: /Cancel job/ }));
    fireEvent.click(within(r0!).getByRole("button", { name: "Cancel job" }));
    await waitFor(() => expect(screen.getAllByTestId("job-row")[0]!.textContent).toContain("Cancelling after the current day"));
    const r1 = screen.getAllByTestId("job-row")[1]!;
    fireEvent.click(within(r1).getByRole("button", { name: /Cancel job/ }));
    fireEvent.click(within(r1).getByRole("button", { name: "Cancel job" }));
    expect((await screen.findByText("The job had already finished.")).textContent).toBeTruthy();
    await waitFor(() => expect(screen.getAllByTestId("job-row")[1]!.textContent).toContain("Completed"));
  });

  it("View results switches to Drift with the job's results (reprocess_job_id, resolution 1d, no window); Clear returns to live data", async () => {
    const done = job({ status: "completed", days_done: 30 });
    const seen = stub({
      [`GET ${VPATH}/reprocess-jobs`]: () => json({ jobs: [done] }),
      [`GET ${VPATH}/baselines`]: () => json({ baselines }),
      [`GET ${VPATH}/drift`]: () => json([]),
    });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    await loadJobs();
    fireEvent.click(screen.getByRole("button", { name: /View results of job/ }));
    await waitFor(() => expect(seen.some((r) => new URL(r.url).pathname.endsWith("/drift"))).toBe(true));
    expect(screen.getByRole("tab", { name: "Drift" }).getAttribute("aria-selected")).toBe("true");
    const drift = new URL(seen.find((r) => new URL(r.url).pathname.endsWith("/drift"))!.url);
    expect(drift.searchParams.get("reprocess_job_id")).toBe(done.id);
    expect(drift.searchParams.get("resolution")).toBe("1d");
    expect(drift.searchParams.has("window")).toBe(false);
    expect(screen.getByTestId("job-chip").textContent).toContain("Results of job 2026-11-01 – 2026-11-30");
    expect((screen.getByLabelText("Time range") as HTMLSelectElement).disabled).toBe(true);
    expect((screen.getByLabelText("Resolution") as HTMLSelectElement).value).toBe("1d");
    fireEvent.click(screen.getByRole("button", { name: "Clear" }));
    expect(screen.queryByTestId("job-chip")).toBeNull();
    expect(screen.queryByLabelText("Resolution")).toBeNull();
    expect((screen.getByLabelText("Time range") as HTMLSelectElement).disabled).toBe(false);
  });

  it("Load more appends the next page with the cursor", async () => {
    const page1 = Array.from({ length: 20 }, () => job({ status: "completed", days_done: 30 }));
    const page2 = [job({ status: "completed", days_done: 30 })];
    const seen = stub({
      [`GET ${VPATH}/reprocess-jobs`]: (req) => json(new URL(req.url).searchParams.get("cursor") === "c2" ? { jobs: page2 } : { jobs: page1, next_cursor: "c2" }),
      [`GET ${VPATH}/baselines`]: () => json({ baselines }),
    });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    await loadJobs();
    expect(screen.getAllByTestId("job-row")).toHaveLength(20);
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(screen.getAllByTestId("job-row")).toHaveLength(21));
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
    expect(seen.filter((r) => new URL(r.url).searchParams.get("cursor") === "c2")).toHaveLength(1);
  });

  it("stacked cards under 560 px (stylesheet), no inline styles", async () => {
    const css = readFileSync(join(__dirname, "..", "styles.css"), "utf8");
    expect(css).toMatch(/@media \(max-width: 559px\)\s*\{[^@]*\.jobs tr\s*\{[^}]*border: 1px solid var\(--line\)/);
    expect(css).toMatch(/prefers-reduced-motion: reduce\)\s*\{\s*\.job--new\s*\{\s*animation: none/);
  });
});

describe("Reprocess jobs view: polling", () => {
  const props = { token: "t", role: undefined, modelId: MODEL, versionId: VERSION, onViewResults: () => undefined, pollMs: 25 };

  it("polls the first page while a job is active, announces changes once, and stops when none is active", async () => {
    let calls = 0;
    const running = job({ status: "running", days_done: 1 });
    stub({
      [`GET ${VPATH}/reprocess-jobs`]: () => {
        calls += 1;
        return json({ jobs: [calls >= 3 ? { ...running, status: "completed", days_done: 30 } : running] });
      },
      [`GET ${VPATH}/baselines`]: () => json({ baselines }),
    });
    render(<ReprocessView {...props} active />);
    await loadJobs();
    await waitFor(() => expect(screen.getByTestId("jobs-live").textContent).toBe("Job 2026-11-01 – 2026-11-30 completed"), { timeout: 2000 });
    const settled = calls;
    await act(() => new Promise((r) => setTimeout(r, 120)));
    expect(calls).toBe(settled);
  });

  it("does not poll while the tab is hidden or the page is not visible", async () => {
    let calls = 0;
    stub({
      [`GET ${VPATH}/reprocess-jobs`]: () => {
        calls += 1;
        return json({ jobs: [job({ status: "running" })] });
      },
      [`GET ${VPATH}/baselines`]: () => json({ baselines }),
    });
    const { rerender } = render(<ReprocessView {...props} active />);
    await loadJobs();
    rerender(<ReprocessView {...props} active={false} />);
    const before = calls;
    await act(() => new Promise((r) => setTimeout(r, 120)));
    expect(calls).toBe(before);
    rerender(<ReprocessView {...props} active />);
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
    try {
      act(() => {
        document.dispatchEvent(new Event("visibilitychange"));
      });
      const hidden = calls;
      await act(() => new Promise((r) => setTimeout(r, 120)));
      expect(calls).toBe(hidden);
    } finally {
      delete (document as unknown as { visibilityState?: string }).visibilityState;
    }
  });
});

describe("Reprocess jobs view (production mode)", () => {
  const SESSION = (role: string) => () => json({ subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role, expires_at: "2026-12-30T00:00:00Z" });

  beforeEach(() => {
    vi.stubEnv("DEV", false);
  });

  it("a viewer sees jobs but no form and no Cancel; baselines are not fetched; no Authorization header", async () => {
    const seen = stub({ "GET /auth/session": SESSION("viewer"), [`GET ${VPATH}/reprocess-jobs`]: () => json({ jobs: [job({ status: "running" })] }) });
    render(<App navigate={vi.fn()} />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    expect(screen.getByText("Your role can view jobs but not start or cancel them.")).toBeTruthy();
    await loadJobs();
    expect(screen.getAllByTestId("job-row")).toHaveLength(1);
    expect(screen.queryByRole("button", { name: /Cancel/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Start reprocess" })).toBeNull();
    expect(seen.some((r) => new URL(r.url).pathname.endsWith("/baselines"))).toBe(false);
    const list = seen.find((r) => new URL(r.url).pathname.endsWith("/reprocess-jobs"))!;
    expect(list.headers.has("Authorization")).toBe(false);
    expect(list.credentials).toBe("same-origin");
  });

  it("a 401 on Load jobs returns to Sign in", async () => {
    stub({ "GET /auth/session": SESSION("ml_engineer"), [`GET ${VPATH}/reprocess-jobs`]: () => new Response("unauthorized\n", { status: 401 }) });
    render(<App navigate={vi.fn()} />);
    await screen.findByTestId("session-bar");
    await openReprocess();
    fireEvent.click(screen.getByRole("button", { name: "Load jobs" }));
    expect(await screen.findByRole("link", { name: "Sign in" })).toBeTruthy();
  });
});
