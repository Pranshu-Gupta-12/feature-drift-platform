import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { App } from "../App";
import type { AlertRule } from "../api/client";

// Task 44 (ADR-0036): the Limits and E-mail addresses parts of the Alerts
// view, through the real App and the generated client; fetch is stubbed.

const MODEL = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";
const RULE = "dddddddd-dddd-4ddd-8ddd-dddddddddddd";
const CHANNEL = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
const RULES = `/v1/models/${MODEL}/versions/${VERSION}/alert-rules`;
const CHANNELS = "/v1/notification-channels";
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

const rule = (over: Partial<AlertRule> = {}): AlertRule => ({
  id: RULE,
  model_version_id: VERSION,
  feature_name: "amount",
  metric_type: "psi",
  threshold: 0.2,
  comparison: "gt",
  suppression_window: "24h",
  critical_threshold: null,
  critical_after: null,
  enabled: true,
  ...over,
});
const channel = (over: object = {}) => ({ id: CHANNEL, type: "email", verified: true, disabled: false, created_at: "2026-12-24T10:15:00Z", config: { recipient_masked: "p***@example.com" }, ...over });

type Handler = (req: Request) => Response | Promise<Response>;

function stub(role: string, routes: Record<string, Handler>) {
  const seen: { key: string; url: URL; body: string }[] = [];
  const all: Record<string, Handler> = {
    "GET /auth/session": () => json({ subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role, expires_at: "2026-12-30T00:00:00Z" }),
    "GET /v1/models": () => json([{ id: MODEL, name: "fraud" }]),
    [`GET /v1/models/${MODEL}/versions`]: () =>
      json([
        {
          id: VERSION,
          model_id: MODEL,
          version_label: "v1",
          status: "active",
          feature_schema: { amount: "number", shop: "string" },
          prediction_schema: { is_fraud: "boolean" },
          performance_spec: { targets: [{ label: "is_fraud", task: "binary" }] },
        },
      ]),
    [`GET ${RULES}`]: () => json([]),
    [`GET ${CHANNELS}`]: () => json({ channels: [] }),
    ...routes,
  };
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const req = input instanceof Request ? input : new Request(new URL(String(input), window.location.origin), init);
      const url = new URL(req.url);
      const key = `${req.method} ${url.pathname}`;
      seen.push({ key, url, body: await req.clone().text() });
      return all[key]?.(req) ?? json({ error: "not found" }, 404);
    }),
  );
  return { seen, sent: (key: string) => seen.filter((s) => s.key === key).map((s) => JSON.parse(s.body || "null") as unknown) };
}

async function open(pick = true) {
  render(<App />);
  fireEvent.click(await screen.findByRole("tab", { name: "Alerts" }));
  if (!pick) return;
  await screen.findByRole("option", { name: "fraud" });
  fireEvent.change(screen.getByLabelText("Model"), { target: { value: MODEL } });
  await screen.findByRole("option", { name: "v1" });
  fireEvent.change(screen.getByLabelText("Version"), { target: { value: VERSION } });
}

const limits = () => within(screen.getByRole("region", { name: "Limits" }));
const emails = () => within(screen.getByRole("region", { name: "E-mail addresses" }));
const rows = (part: ReturnType<typeof within>, id: string): HTMLElement[] => part.getAllByTestId(id);
const set = (el: HTMLElement, value: string) => fireEvent.change(el, { target: { value } });

describe("Limits", () => {
  it("asks for a version first", async () => {
    const { seen } = stub("ml_engineer", {});
    await open(false);
    expect(limits().getByText("Set the value at which an alert is raised.")).toBeTruthy();
    expect(limits().getByText("Select a model and a version above.")).toBeTruthy();
    expect(seen.some((s) => s.key.includes("alert-rules"))).toBe(false);
  });

  it("adds a limit: 0.2 is filled in for a number, and the new limit is listed", async () => {
    const { sent } = stub("ml_engineer", { [`POST ${RULES}`]: async (r) => json(rule((await r.json()) as Partial<AlertRule>), 201) });
    await open();
    await limits().findByText("No limits set.");
    set(limits().getByLabelText("Input or answer"), "input:amount");
    expect((limits().getByLabelText("Alert when above") as HTMLInputElement).value).toBe("0.2");
    set(limits().getByLabelText("Alert when above"), "0.35");
    set(limits().getByLabelText("Reminder"), "6h");
    fireEvent.click(limits().getByRole("button", { name: "Add limit" }));
    await limits().findByText("Limit added.");
    expect(sent(`POST ${RULES}`)).toEqual([{ feature_name: "amount", metric_type: "psi", threshold: 0.35, comparison: "gt", suppression_window: "6h" }]);
    const [row] = rows(limits(), "limit-row");
    for (const text of ["On", "amount", "PSI", "Above 0.35", "Every 6 hours"]) expect(row!.textContent).toContain(text);
  });

  it("an accuracy limit is raised below the number and reminded in days", async () => {
    const { sent } = stub("owner", { [`POST ${RULES}`]: async (r) => json(rule((await r.json()) as Partial<AlertRule>), 201) });
    await open();
    await limits().findByText("No limits set.");
    set(limits().getByLabelText("Input or answer"), "answer:is_fraud");
    expect(limits().getByText("Checked once a day. Correct answers are required.")).toBeTruthy();
    const value = limits().getByLabelText("Alert when below") as HTMLInputElement;
    expect(value.value).toBe("");
    const add = limits().getByRole("button", { name: "Add limit" }) as HTMLButtonElement;
    expect(add.disabled).toBe(true);
    set(value, "80");
    expect(limits().getByText("Enter a value from 0 to 1.")).toBeTruthy();
    set(value, "0.8");
    fireEvent.click(add);
    await limits().findByText("Limit added.");
    expect(sent(`POST ${RULES}`)).toEqual([{ feature_name: "is_fraud", metric_type: "accuracy", threshold: 0.8, comparison: "lt", suppression_window: "7d" }]);
  });

  it("does not add the same limit twice", async () => {
    stub("owner", { [`GET ${RULES}`]: () => json([rule()]) });
    await open();
    await limits().findByTestId("limit-row");
    set(limits().getByLabelText("Input or answer"), "input:amount");
    expect(limits().getByText("This limit already exists. Edit it in the list.")).toBeTruthy();
    expect((limits().getByRole("button", { name: "Add limit" }) as HTMLButtonElement).disabled).toBe(true);
    set(limits().getByLabelText("Measure"), "ks");
    expect(limits().queryByText("This limit already exists. Edit it in the list.")).toBeNull();
  });

  it("changes the number and the reminder: only what changed is sent", async () => {
    const { sent } = stub("owner", {
      [`GET ${RULES}`]: () => json([rule()]),
      [`PATCH ${RULES}/${RULE}`]: async (r) => json(rule((await r.json()) as Partial<AlertRule>)),
    });
    await open();
    await limits().findByTestId("limit-row");
    fireEvent.click(limits().getByRole("button", { name: "Edit limit for amount, PSI" }));
    const row = within(limits().getByTestId("limit-row"));
    set(row.getByLabelText("Alert when above"), "0.3");
    fireEvent.click(row.getByRole("button", { name: "Save" }));
    await limits().findByText("Limit saved.");
    expect(sent(`PATCH ${RULES}/${RULE}`)).toEqual([{ threshold: 0.3 }]);
    expect(limits().getByTestId("limit-row").textContent).toContain("Above 0.3");
  });

  it("turns a limit off and on", async () => {
    const { sent } = stub("owner", {
      [`GET ${RULES}`]: () => json([rule()]),
      [`PATCH ${RULES}/${RULE}`]: async (r) => json(rule((await r.json()) as Partial<AlertRule>)),
    });
    await open();
    fireEvent.click(await limits().findByRole("button", { name: "Turn off limit for amount, PSI" }));
    fireEvent.click(await limits().findByRole("button", { name: "Turn on limit for amount, PSI" }));
    await limits().findByRole("button", { name: "Turn off limit for amount, PSI" });
    expect(sent(`PATCH ${RULES}/${RULE}`)).toEqual([{ enabled: false }, { enabled: true }]);
  });

  it("deletes after a confirmation, and explains why a used limit stays", async () => {
    let used = true;
    const { seen } = stub("owner", {
      [`GET ${RULES}`]: () => json([rule()]),
      [`DELETE ${RULES}/${RULE}`]: () => (used ? json({ error: "referenced" }, 409) : new Response(null, { status: 204 })),
    });
    await open();
    const ask = async () => fireEvent.click(await limits().findByRole("button", { name: "Delete limit for amount, PSI" }));
    await ask();
    fireEvent.click(limits().getByRole("button", { name: "Keep" }));
    expect(seen.some((s) => s.key.startsWith("DELETE"))).toBe(false);
    await ask();
    fireEvent.click(limits().getByRole("button", { name: "Delete" }));
    await limits().findByText("This limit has already raised an alert and cannot be deleted. Please turn it off instead.");
    expect(limits().getByTestId("limit-row")).toBeTruthy();
    used = false;
    await ask();
    fireEvent.click(limits().getByRole("button", { name: "Delete" }));
    await limits().findByText("Limit deleted.");
    expect(limits().queryByTestId("limit-row")).toBeNull();
  });

  it("a viewer sees the limits and changes nothing", async () => {
    stub("viewer", { [`GET ${RULES}`]: () => json([rule()]) });
    await open();
    await limits().findByTestId("limit-row");
    expect(limits().queryAllByRole("button")).toHaveLength(0);
    expect(limits().getByText("Your role permits viewing limits only.")).toBeTruthy();
  });

  it("shows the server's reason for a refusal", async () => {
    stub("owner", { [`POST ${RULES}`]: () => json({ errors: [{ field: "threshold", message: "threshold is not valid" }] }, 400) });
    await open();
    await limits().findByText("No limits set.");
    set(limits().getByLabelText("Input or answer"), "input:amount");
    fireEvent.click(limits().getByRole("button", { name: "Add limit" }));
    const alert = await limits().findByRole("alert");
    expect(alert.textContent).toContain("The limit was not accepted.");
    expect(alert.textContent).toContain("threshold: threshold is not valid");
  });
});

describe("E-mail addresses", () => {
  it("are listed partly hidden with their state; other kinds of channel are left out", async () => {
    stub("owner", { [`GET ${CHANNELS}`]: () => json({ channels: [channel({ id: "x", verified: false }), channel(), channel({ id: "s", type: "slack", config: { url_host: "hooks.slack.com" } })] }) });
    await open(false);
    await emails().findAllByTestId("email-row");
    const text = rows(emails(), "email-row").map((r) => r.textContent);
    expect(text).toHaveLength(2);
    expect(text[0]).toContain("Not confirmed");
    expect(text[1]).toContain("Confirmed");
    expect(text[1]).toContain("p***@example.com");
    expect(text[1]).toContain("24 Dec, 3:45 pm");
    expect(within(rows(emails(), "email-row")[1]!).getAllByRole("button").map((b) => b.textContent)).toEqual(["Remove"]);
  });

  it("adds an address, sends the code and confirms it", async () => {
    let verified = false;
    const { sent } = stub("admin", {
      [`POST ${CHANNELS}`]: () => json(channel({ verified: false }), 201),
      [`POST ${CHANNELS}/${CHANNEL}/verify`]: async (r) => {
        const body = await r.text();
        if (body === "") return json({ status: "code_sent" }, 202);
        if ((JSON.parse(body) as { code: string }).code !== "ABCD2345") return json({ error: "invalid_code" }, 422);
        verified = true;
        return json(channel());
      },
    });
    await open(false);
    await emails().findByText("No e-mail addresses added.");
    set(emails().getByLabelText("E-mail address"), " priya@example.com ");
    fireEvent.click(emails().getByRole("button", { name: "Add address" }));
    await emails().findByText("A confirmation code was sent to p***@example.com. It is valid for 15 minutes.");
    expect(sent(`POST ${CHANNELS}`)).toEqual([{ type: "email", config: { recipient: "priya@example.com" } }]);
    set(emails().getByLabelText("Confirmation code"), "WRONG234");
    fireEvent.click(emails().getByRole("button", { name: "Confirm address" }));
    await emails().findByText("The code is incorrect.");
    set(emails().getByLabelText("Confirmation code"), "ABCD2345");
    fireEvent.click(emails().getByRole("button", { name: "Confirm address" }));
    await emails().findByText("Address confirmed.");
    expect(verified).toBe(true);
    expect(emails().queryByLabelText("Confirmation code")).toBeNull();
    expect(rows(emails(), "email-row")[0]!.textContent).toContain("Confirmed");
  });

  it("an address whose code could not be sent stays, to try again", async () => {
    let fail = true;
    stub("owner", {
      [`POST ${CHANNELS}`]: () => json(channel({ verified: false }), 201),
      [`POST ${CHANNELS}/${CHANNEL}/verify`]: () => (fail ? json({ error: "verification_failed", reason: "unreachable_or_blocked" }, 422) : json({ status: "code_sent" }, 202)),
    });
    await open(false);
    await emails().findByText("No e-mail addresses added.");
    set(emails().getByLabelText("E-mail address"), "priya@example.com");
    fireEvent.click(emails().getByRole("button", { name: "Add address" }));
    await emails().findByText("The e-mail could not be sent. Please check the address or try again later.");
    fail = false;
    fireEvent.click(emails().getByRole("button", { name: "Send a new code" }));
    await emails().findByText("A confirmation code was sent to p***@example.com. It is valid for 15 minutes.");
  });

  it("opens the code field again for an address that is not confirmed yet", async () => {
    const { seen } = stub("owner", { [`GET ${CHANNELS}`]: () => json({ channels: [channel({ verified: false })] }) });
    await open(false);
    fireEvent.click(await emails().findByRole("button", { name: "Enter code for p***@example.com" }));
    expect(document.activeElement).toBe(emails().getByLabelText("Confirmation code"));
    expect(seen.some((s) => s.key.startsWith("POST"))).toBe(false);
  });

  it("removes an address after a confirmation", async () => {
    stub("owner", { [`GET ${CHANNELS}`]: () => json({ channels: [channel()] }), [`DELETE ${CHANNELS}/${CHANNEL}`]: () => new Response(null, { status: 204 }) });
    await open(false);
    fireEvent.click(await emails().findByRole("button", { name: "Remove p***@example.com" }));
    expect(emails().getByText("Remove this address? It will receive no further alerts.")).toBeTruthy();
    fireEvent.click(emails().getByRole("button", { name: "Remove" }));
    await emails().findByText("Address removed.");
    expect(emails().queryByTestId("email-row")).toBeNull();
  });

  it("an ML engineer cannot see or manage them", async () => {
    const { seen } = stub("ml_engineer", {});
    await open(false);
    expect(emails().getByText("Only an owner or administrator can manage e-mail addresses.")).toBeTruthy();
    expect(emails().queryAllByRole("button")).toHaveLength(0);
    await waitFor(() => expect(seen.length).toBeGreaterThan(0));
    expect(seen.some((s) => s.key.includes("notification-channels"))).toBe(false);
  });

  it("loads every page of the list", async () => {
    stub("owner", {
      [`GET ${CHANNELS}`]: (r: Request) => (new URL(r.url).searchParams.get("cursor") ? json({ channels: [channel({ id: "second" })] }) : json({ channels: [channel()], next_cursor: "next" })),
    });
    await open(false);
    await waitFor(() => expect(rows(emails(), "email-row")).toHaveLength(2));
  });
});
