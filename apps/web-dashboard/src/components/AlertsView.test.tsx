import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "../App";
import type { Alert } from "../api/client";
import { valueText } from "../lib/alerts";

// Task 33 (ADR-0023): the Alerts view, through the real App and the
// generated client; fetch is stubbed per method and path.

const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";
const JSON_TYPE = { "Content-Type": "application/json" };

let n = 0;
function alert(over: Partial<Alert> = {}): Alert {
  n += 1;
  return {
    id: `f0000000-0000-4000-8000-${String(n).padStart(12, "0")}`,
    alert_rule_id: "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
    triggered_at: "2026-12-20T10:15:00Z",
    resolved_at: null,
    severity: "warning",
    status: "new",
    model_id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
    model_version_id: VERSION,
    feature_name: "age",
    metric_type: "psi",
    threshold_at_trigger: 0.25,
    comparison_at_trigger: "gte",
    last_observed_value: 0.42,
    breach_count: 3,
    first_window_start: "2026-12-20T10:00:00Z",
    last_window_start: "2026-12-20T10:10:00Z",
    ...over,
  };
}

type Handler = (req: Request) => Response | Promise<Response>;
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: JSON_TYPE });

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
      const path = new URL(req.url).pathname;
      const key = `${req.method} ${path.startsWith("/v1/alerts/") ? "/v1/alerts/:id" : path}`;
      const h = routes[key];
      return h ? h(req.clone()) : new Response("not found", { status: 404 });
    }),
  );
  return seen;
}

async function openAlerts() {
  fireEvent.click(await screen.findByRole("tab", { name: "Alerts" }));
}

/** Opens a drop-down, ticks choices and closes it. */
function choose(label: string, ...choices: string[]) {
  const button = screen.getByRole("button", { name: new RegExp(`^${label}`) });
  fireEvent.click(button);
  for (const c of choices) fireEvent.click(screen.getByLabelText(c));
  fireEvent.keyDown(button, { key: "Escape" });
}

async function loadAlerts() {
  fireEvent.click(screen.getByRole("button", { name: "Load alerts" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Loading…" })).toBeNull());
}

describe("Alerts view (signed in)", () => {
  beforeEach(() => {
    n = 0;
  });

  it("a third tab; nothing is fetched before Load alerts", async () => {
    const seen = stub({});
    render(<App />);
    await screen.findByTestId("session-bar");
    await openAlerts();
    expect(screen.getByRole("tab", { name: "Alerts" }).getAttribute("aria-selected")).toBe("true");
    expect(screen.getByText("Choose filters, then Load alerts.")).toBeTruthy();
    expect(seen).toHaveLength(0);
  });

  it("lists alerts newest first with their context; values are text", async () => {
    const hostile = "<img src=x onerror=alert(1)>";
    const seen = stub({
      "GET /v1/alerts": () =>
        json({ alerts: [alert({ status: "escalated", severity: "critical" }), alert({ status: "acknowledged", feature_name: hostile }), alert({ status: "resolved", resolved_at: "2026-12-20T11:00:00Z" })] }),
    });
    const { container } = render(<App />);
    await screen.findByTestId("session-bar");
    await openAlerts();
    await loadAlerts();
    const rows = screen.getAllByTestId("alert-row");
    expect(rows).toHaveLength(3);
    expect(rows[0]!.textContent).toContain("Escalated");
    expect(rows[0]!.textContent).toContain("critical");
    expect(rows[0]!.textContent).toContain("age · psi");
    expect(rows[0]!.textContent).toContain("0.42 (rule ≥ 0.25)");
    expect(rows[0]!.textContent).toContain("3 breaches");
    expect(rows[0]!.textContent).toContain("12-20 10:15");
    expect(within(rows[0]!).getAllByRole("button").map((b) => b.textContent)).toEqual(["Acknowledge", "Resolve", "Repair"]);
    expect(within(rows[1]!).getAllByRole("button").map((b) => b.textContent)).toEqual(["Resolve", "Repair"]);
    expect(rows[1]!.textContent).toContain(hostile);
    expect(within(rows[2]!).queryAllByRole("button")).toHaveLength(0);
    expect(rows[2]!.textContent).toContain("resolved 12-20 11:00");
    expect(container.querySelector("img")).toBeNull();
    const url = new URL(seen[0]!.url);
    expect(url.pathname).toBe("/v1/alerts");
    expect(url.searchParams.get("limit")).toBe("20");
    expect(url.searchParams.has("status")).toBe(false);
  });

  it("filters: status, severity and the version above", async () => {
    const seen = stub({ "GET /v1/alerts": () => json({ alerts: [] }) });
    render(<App />);
    await screen.findByTestId("session-bar");
    const only = () => screen.getByLabelText("Only the model version above") as HTMLInputElement;
    await openAlerts();
    expect(only().disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Model version ID"), { target: { value: VERSION } });
    expect(only().disabled).toBe(false);
    choose("Status", "Acknowledged");
    choose("Severity", "Critical");
    fireEvent.click(only());
    await loadAlerts();
    expect(screen.getByText("No alerts match these filters.")).toBeTruthy();
    const url = new URL(seen[0]!.url);
    expect(url.searchParams.get("status")).toBe("acknowledged");
    expect(url.searchParams.get("severity")).toBe("critical");
    expect(url.searchParams.get("model_version_id")).toBe(VERSION);
  });

  it("several statuses: one request each, shown as one list; both severities are no filter", async () => {
    const at = (day: number, status: Alert["status"]) => alert({ status, triggered_at: `2026-12-${day}T10:00:00Z`, feature_name: `f${day}` });
    const pages: Record<string, unknown> = {
      new: { alerts: [at(20, "new"), at(17, "new")], next_cursor: "older" },
      older: { alerts: [at(12, "new")] },
      resolved: { alerts: [at(19, "resolved"), at(15, "resolved")] },
    };
    const seen = stub({
      "GET /v1/alerts": (req) => {
        const q = new URL(req.url).searchParams;
        return json(pages[q.get("cursor") ?? q.get("status")!]);
      },
    });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openAlerts();
    choose("Status", "New", "Resolved");
    choose("Severity", "Warning", "Critical");
    await loadAlerts();
    const names = () => screen.getAllByTestId("alert-row").map((r) => /f\d+/.exec(r.textContent!)![0]);
    // f15 waits: a new alert between f17 and f15 may be on the next page.
    expect(names()).toEqual(["f20", "f19", "f17"]);
    expect(seen.map((r) => new URL(r.url).searchParams.get("status"))).toEqual(["new", "resolved"]);
    expect(seen.every((r) => !new URL(r.url).searchParams.has("severity"))).toBe(true);
    // Changing the filters does not change what "Load more" continues.
    choose("Severity", "Critical");
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(names()).toEqual(["f20", "f19", "f17", "f15", "f12"]));
    expect(seen).toHaveLength(3);
    expect(new URL(seen[2]!.url).searchParams.get("status")).toBe("new");
    expect(new URL(seen[2]!.url).searchParams.has("severity")).toBe(false);
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
  });

  it("Acknowledge then Resolve update the row from the response", async () => {
    const a = alert({ status: "new" });
    const seen = stub({
      "GET /v1/alerts": () => json({ alerts: [a] }),
      "PATCH /v1/alerts/:id": async (req) => {
        const body = (await req.json()) as { status: "acknowledged" | "resolved" };
        return json({ ...a, status: body.status, resolved_at: body.status === "resolved" ? "2026-12-20T12:00:00Z" : null });
      },
    });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openAlerts();
    await loadAlerts();
    fireEvent.click(screen.getByRole("button", { name: "Acknowledge alert on age psi" }));
    await waitFor(() => expect(screen.getByTestId("alert-row").textContent).toContain("Acknowledged"));
    expect(screen.getByRole("status").textContent).toBe("Alert acknowledged.");
    const patch = seen.find((r) => r.method === "PATCH")!;
    expect(new URL(patch.url).pathname).toBe(`/v1/alerts/${a.id}`);
    expect(await patch.clone().json()).toEqual({ status: "acknowledged" });
    fireEvent.click(screen.getByRole("button", { name: "Resolve alert on age psi" }));
    await waitFor(() => expect(screen.getByTestId("alert-row").textContent).toContain("Resolved"));
    expect(within(screen.getByTestId("alert-row")).queryAllByRole("button")).toHaveLength(0);
  });

  it.each([
    [409, "The alert was already resolved."],
    [404, "Alert not found."],
    [403, "Your role cannot acknowledge or resolve alerts."],
  ])("a %i on a change shows its message", async (status, text) => {
    stub({ "GET /v1/alerts": () => json({ alerts: [alert()] }), "PATCH /v1/alerts/:id": () => json({ error: "x" }, status) });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openAlerts();
    await loadAlerts();
    fireEvent.click(screen.getByRole("button", { name: "Resolve alert on age psi" }));
    expect((await screen.findByRole("alert")).textContent).toBe(text);
  });

  it("Load more appends the next page with the cursor", async () => {
    const first = Array.from({ length: 20 }, () => alert());
    const seen = stub({
      "GET /v1/alerts": (req) => json(new URL(req.url).searchParams.get("cursor") === "c2" ? { alerts: [alert()] } : { alerts: first, next_cursor: "c2" }),
    });
    render(<App />);
    await screen.findByTestId("session-bar");
    await openAlerts();
    await loadAlerts();
    expect(screen.getAllByTestId("alert-row")).toHaveLength(20);
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(screen.getAllByTestId("alert-row")).toHaveLength(21));
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
    expect(seen.filter((r) => new URL(r.url).searchParams.get("cursor") === "c2")).toHaveLength(1);
  });

  it("an alert from before the evidence columns shows dashes, not errors", async () => {
    expect(valueText(alert({ last_observed_value: null, threshold_at_trigger: null, comparison_at_trigger: null }))).toBe("–");
  });
});

describe("Alerts view (production mode)", () => {
  const SESSION = (role: string) => () => json({ subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role, expires_at: "2026-12-30T00:00:00Z" });

  beforeEach(() => {
    vi.stubEnv("DEV", false);
  });

  it("a viewer sees alerts without Acknowledge or Resolve; the cookie, no Authorization header", async () => {
    const seen = stub({ "GET /auth/session": SESSION("viewer"), "GET /v1/alerts": () => json({ alerts: [alert()] }) });
    render(<App navigate={vi.fn()} />);
    await screen.findByTestId("session-bar");
    await openAlerts();
    expect(screen.getByText("Your role can view alerts but not acknowledge or resolve them.")).toBeTruthy();
    await loadAlerts();
    expect(screen.getAllByTestId("alert-row")).toHaveLength(1);
    expect(screen.queryByRole("button", { name: /Acknowledge|Resolve/ })).toBeNull();
    const list = seen.find((r) => new URL(r.url).pathname === "/v1/alerts")!;
    expect(list.headers.has("Authorization")).toBe(false);
    expect(list.credentials).toBe("same-origin");
  });

  it("a 401 returns to Sign in", async () => {
    stub({ "GET /auth/session": SESSION("owner"), "GET /v1/alerts": () => new Response("unauthorized\n", { status: 401 }) });
    render(<App navigate={vi.fn()} />);
    await screen.findByTestId("session-bar");
    await openAlerts();
    fireEvent.click(screen.getByRole("button", { name: "Load alerts" }));
    expect(await screen.findByRole("link", { name: "Sign in" })).toBeTruthy();
  });
});
