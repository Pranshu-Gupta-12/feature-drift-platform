import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { App } from "../App";

// Task 45 (ADR-0037): the Settings view (API keys and Team), through the
// real App and the generated client; fetch is stubbed.

const MODEL = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";
const KEY = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
const NEW_KEY = "dddddddd-dddd-4ddd-8ddd-dddddddddddd";
const PERSON = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee";
const SECRET = "fddp_made_up_key_for_this_test";
const KEYS = "/v1/api-keys";
const USERS = "/v1/users";
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

const apiKey = (over: object = {}) => ({ id: KEY, scopes: ["ingest"], status: "active", created_at: "2026-12-24T09:15:00Z", ...over });
const person = (over: object = {}) => ({ id: PERSON, tenant_id: "11111111-1111-4111-8111-111111111111", email: "meera@example.com", role: "viewer", status: "active", ...over });

type Handler = (req: Request) => Response | Promise<Response>;

function stub(role: string, routes: Record<string, Handler> = {}) {
  const seen: { key: string; url: URL; body: string }[] = [];
  const all: Record<string, Handler> = {
    "GET /auth/session": () => json({ subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role, expires_at: "2026-12-30T00:00:00Z" }),
    "GET /v1/models": () => json([{ id: MODEL, name: "fraud" }]),
    [`GET /v1/models/${MODEL}/versions`]: () =>
      json([{ id: VERSION, model_id: MODEL, version_label: "v1", status: "active", feature_schema: { amount: "number" }, prediction_schema: { is_fraud: "boolean" } }]),
    [`GET ${KEYS}`]: () => json({ api_keys: [] }),
    [`GET ${USERS}`]: () => json({ users: [] }),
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
  return {
    seen,
    sent: (key: string) => seen.filter((s) => s.key === key).map((s) => JSON.parse(s.body || "null") as unknown),
    count: (key: string) => seen.filter((s) => s.key === key).length,
  };
}

async function open() {
  render(<App />);
  fireEvent.click(await screen.findByRole("tab", { name: "Settings" }));
}

const keys = () => within(screen.getByRole("region", { name: "API keys" }));
const team = () => within(screen.getByRole("region", { name: "Team" }));
const set = (el: HTMLElement, value: string) => fireEvent.change(el, { target: { value } });
const click = (part: ReturnType<typeof within>, name: string) => fireEvent.click(part.getByRole("button", { name }));

describe("Settings: who sees what", () => {
  it("an owner sees both parts, and no model selection", async () => {
    stub("owner");
    await open();
    expect(screen.getByRole("heading", { level: 2, name: "Settings" })).toBeTruthy();
    expect(keys().getByText("API keys allow your systems to send data to this workspace.")).toBeTruthy();
    expect(team().getByText("Invite team members and manage their roles.")).toBeTruthy();
    expect(await keys().findByText("No API keys created.")).toBeTruthy();
    expect(screen.queryByLabelText("Model")).toBeNull();
    fireEvent.click(screen.getByRole("tab", { name: "Alerts" }));
    expect(screen.getByLabelText("Model")).toBeTruthy();
  });

  it.each(["viewer", "billing_admin"])("a %s has no Settings", async (role) => {
    const { count } = stub(role);
    render(<App />);
    await screen.findByTestId("session-bar");
    expect(screen.queryByRole("tab", { name: "Settings" })).toBeNull();
    fireEvent.keyDown(screen.getByRole("tab", { name: "Drift" }), { key: "ArrowLeft" });
    fireEvent.keyDown(screen.getByRole("tab", { name: "Models" }), { key: "ArrowLeft" });
    expect(screen.getByRole("tab", { name: "Alerts" }).getAttribute("aria-selected")).toBe("true");
    expect(count(`GET ${KEYS}`) + count(`GET ${USERS}`)).toBe(0);
  });

  it("an ML engineer sees the keys and changes nothing", async () => {
    const { count } = stub("ml_engineer", { [`GET ${KEYS}`]: () => json({ api_keys: [apiKey()] }) });
    await open();
    await keys().findByTestId("key-row");
    expect(keys().getByText("Your role permits viewing API keys only.")).toBeTruthy();
    expect(keys().queryAllByRole("button")).toHaveLength(0);
    expect(team().getByText("Only an owner can manage the team.")).toBeTruthy();
    expect(count(`GET ${USERS}`)).toBe(0);
  });

  it("an administrator manages the keys, not the team", async () => {
    const { count } = stub("admin");
    await open();
    expect(keys().getByRole("button", { name: "Create key" })).toBeTruthy();
    expect(team().getByText("Only an owner can manage the team.")).toBeTruthy();
    expect(count(`GET ${USERS}`)).toBe(0);
  });

  it("nothing is loaded before the view is opened; an ended session returns to sign-in", async () => {
    const { count } = stub("owner", { [`GET ${KEYS}`]: () => json({ error: "unauthorized" }, 401) });
    render(<App />);
    const tab = await screen.findByRole("tab", { name: "Settings" });
    expect(count(`GET ${KEYS}`) + count(`GET ${USERS}`)).toBe(0);
    fireEvent.click(tab);
    expect(await screen.findByRole("link", { name: "Sign in" })).toBeTruthy();
  });
});

describe("API keys", () => {
  it("creates a key, shows it once with an example, and lists it", async () => {
    let list = [apiKey()];
    const { sent } = stub("owner", {
      [`GET ${KEYS}`]: () => json({ api_keys: list }),
      [`POST ${KEYS}`]: () => {
        list = [apiKey({ id: NEW_KEY, scopes: ["ingest", "query:read"], created_at: "2026-12-25T06:00:00Z" }), ...list];
        return json({ id: NEW_KEY, key: SECRET, scopes: ["ingest", "query:read"] }, 201);
      },
    });
    const copied = vi.fn(async () => undefined);
    vi.stubGlobal("navigator", Object.assign(Object.create(window.navigator) as Navigator, { clipboard: { writeText: copied } }));
    render(<App />);
    await screen.findByRole("option", { name: "fraud" });
    set(screen.getByLabelText("Model"), MODEL);
    await screen.findByRole("option", { name: "v1" });
    set(screen.getByLabelText("Version"), VERSION);
    fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
    await keys().findByTestId("key-row");
    set(keys().getByLabelText("Permission"), "both");
    click(keys(), "Create key");

    const field = (await keys().findByLabelText("New API key")) as HTMLInputElement;
    expect(field.value).toBe(SECRET);
    expect(field.readOnly).toBe(true);
    expect(sent(`POST ${KEYS}`)).toEqual([{ scopes: ["ingest", "query:read"] }]);
    expect(keys().getByText("Copy this key now. It will not be shown again.")).toBeTruthy();
    const example = keys().getByTestId("send-example").textContent!;
    expect(example).toContain(`${window.location.origin}/v1/predictions`);
    expect(example).toContain(VERSION);
    expect(example).not.toContain(SECRET);
    const python = keys().getByTestId("python-example").textContent!;
    expect(python).toContain(`url="${window.location.origin}"`);
    expect(python).toContain(`version_id="${VERSION}"`);
    expect(python).not.toContain(SECRET);
    click(keys(), "Copy key");
    expect(await keys().findByText("Key copied.")).toBeTruthy();
    expect(copied).toHaveBeenCalledWith(SECRET);
    await waitFor(() => expect(keys().getAllByTestId("key-row")).toHaveLength(2));
    for (const text of ["Active", "Send data and read results", "25 Dec, 11:30 am"]) expect(keys().getAllByTestId("key-row")[0]!.textContent).toContain(text);

    click(keys(), "Done");
    expect(document.body.innerHTML).not.toContain(SECRET);
    expect(keys().getByRole("button", { name: "Create key" })).toBeTruthy();
  });

  it("a key that only reads results has no sending example", async () => {
    const { sent } = stub("owner", { [`POST ${KEYS}`]: () => json({ id: NEW_KEY, key: SECRET, scopes: ["query:read"] }, 201) });
    await open();
    set(keys().getByLabelText("Permission"), "read");
    click(keys(), "Create key");
    await keys().findByLabelText("New API key");
    expect(sent(`POST ${KEYS}`)).toEqual([{ scopes: ["query:read"] }]);
    expect(keys().queryByTestId("send-example")).toBeNull();
    expect(keys().queryByTestId("python-example")).toBeNull();
  });

  it("where the browser does not allow copying, the key is selected instead", async () => {
    stub("owner", { [`POST ${KEYS}`]: () => json({ id: NEW_KEY, key: SECRET, scopes: ["ingest"] }, 201) });
    vi.stubGlobal("navigator", Object.assign(Object.create(window.navigator) as Navigator, { clipboard: undefined }));
    await open();
    click(keys(), "Create key");
    const field = (await keys().findByLabelText("New API key")) as HTMLInputElement;
    click(keys(), "Copy key");
    expect(await keys().findByText("The key is selected. Press Ctrl+C to copy it.")).toBeTruthy();
    expect(field.value.slice(field.selectionStart ?? 0, field.selectionEnd ?? 0)).toBe(SECRET);
  });

  it("replaces a key after a confirmation; the previous one works until the given time", async () => {
    let list = [apiKey()];
    const { sent } = stub("admin", {
      [`GET ${KEYS}`]: () => json({ api_keys: list }),
      [`POST ${KEYS}/${KEY}/rotate`]: () => {
        list = [apiKey({ id: NEW_KEY }), apiKey({ status: "rotating", revoked_at: "2026-12-26T06:00:00Z" })];
        return json({ id: NEW_KEY, key: SECRET, scopes: ["ingest"], revokes_previous_at: "2026-12-26T06:00:00Z" }, 201);
      },
    });
    await open();
    await keys().findByTestId("key-row");
    click(keys(), "Replace key created 24 Dec, 2:45 pm");
    expect(keys().getByText("Replace this key? The current key will work for another 24 hours.")).toBeTruthy();
    expect(sent(`POST ${KEYS}/${KEY}/rotate`)).toHaveLength(0);
    click(keys(), "Replace");
    expect(((await keys().findByLabelText("New API key")) as HTMLInputElement).value).toBe(SECRET);
    expect(keys().getByText("The previous key works until 26 Dec 2026, 11:30 am.")).toBeTruthy();
    await waitFor(() => expect(keys().getAllByTestId("key-row")).toHaveLength(2));
    const old = within(keys().getAllByTestId("key-row")[1]!);
    expect(old.getByText("Works until 26 Dec, 11:30 am")).toBeTruthy();
    expect(old.queryByRole("button", { name: /^Replace/ })).toBeNull();
    expect(old.getByRole("button", { name: /^Revoke/ })).toBeTruthy();
  });

  it("revokes a key after a confirmation; Escape keeps it", async () => {
    let list = [apiKey()];
    const { count } = stub("owner", {
      [`GET ${KEYS}`]: () => json({ api_keys: list }),
      [`DELETE ${KEYS}/${KEY}`]: () => {
        list = [apiKey({ status: "revoked", revoked_at: "2026-12-25T06:00:00Z" })];
        return new Response(null, { status: 204 });
      },
    });
    await open();
    await keys().findByTestId("key-row");
    click(keys(), "Revoke key created 24 Dec, 2:45 pm");
    expect(document.activeElement?.textContent).toBe("Keep");
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    expect(count(`DELETE ${KEYS}/${KEY}`)).toBe(0);
    click(keys(), "Revoke key created 24 Dec, 2:45 pm");
    expect(keys().getByText("Revoke this key? It will stop working within 5 minutes. This cannot be undone.")).toBeTruthy();
    click(keys(), "Revoke");
    await keys().findByText("Key revoked. It will stop working within 5 minutes.");
    await waitFor(() => expect(keys().getByTestId("key-row").textContent).toContain("Revoked"));
    expect(within(keys().getByTestId("key-row")).queryAllByRole("button")).toHaveLength(0);
  });

  it("lists every page and puts a refusal in words", async () => {
    const { seen } = stub("owner", {
      [`GET ${KEYS}`]: (r) => (new URL(r.url).searchParams.get("cursor") === "next" ? json({ api_keys: [apiKey()] }) : json({ api_keys: [apiKey({ id: NEW_KEY })], next_cursor: "next" })),
      [`POST ${KEYS}/${KEY}/rotate`]: () => json({ error: "the API key is revoked or already being rotated" }, 409),
    });
    await open();
    await waitFor(() => expect(keys().getAllByTestId("key-row")).toHaveLength(2));
    expect(seen.filter((s) => s.key === `GET ${KEYS}`).map((s) => s.url.searchParams.get("limit"))).toEqual(["100", "100"]);
    fireEvent.click(keys().getAllByRole("button", { name: /^Replace key/ })[1]!);
    click(keys(), "Replace");
    expect((await keys().findByRole("alert")).textContent).toBe("This key has already been replaced or revoked.");
  });
});

describe("Team", () => {
  it("invites a person and says that no e-mail is sent", async () => {
    const { sent } = stub("owner", {
      [`GET ${USERS}`]: () => json({ users: [person({ role: "owner", email: "owner@example.com" })] }),
      [`POST ${USERS}/invite`]: () => json(person({ email: "ravi@example.com", role: "ml_engineer", status: "invited", id: NEW_KEY }), 201),
    });
    await open();
    await team().findByTestId("person-row");
    expect(team().getByText("No invitation e-mail is sent. Ask the person to create an account with this e-mail address.")).toBeTruthy();
    expect(team().getByText("Each person can use one workspace at a time. A person who already has a workspace will move to this one at the next sign-in.")).toBeTruthy();
    const add = team().getByRole("button", { name: "Invite" }) as HTMLButtonElement;
    expect(add.disabled).toBe(true);
    set(team().getByLabelText("E-mail address"), "ravi");
    expect(team().getByText("Enter a valid e-mail address.")).toBeTruthy();
    set(team().getByLabelText("E-mail address"), " ravi@example.com ");
    set(team().getByLabelText("Role"), "ml_engineer");
    fireEvent.click(add);
    await team().findByText("ravi@example.com has been invited.");
    expect(sent(`POST ${USERS}/invite`)).toEqual([{ email: "ravi@example.com", role: "ml_engineer" }]);
    const row = team().getAllByTestId("person-row")[0]!.textContent;
    for (const text of ["Invited", "ravi@example.com", "ML engineer"]) expect(row).toContain(text);
    expect(team().getAllByTestId("person-row")[1]!.textContent).toContain("Joined");
    expect((team().getByLabelText("E-mail address") as HTMLInputElement).value).toBe("");
  });

  it("changes a role", async () => {
    const { sent } = stub("owner", {
      [`GET ${USERS}`]: () => json({ users: [person()] }),
      [`PATCH ${USERS}/${PERSON}/role`]: () => json(person({ role: "admin" })),
    });
    await open();
    await team().findByTestId("person-row");
    click(team(), "Change role of meera@example.com");
    const row = within(team().getByTestId("person-row"));
    expect((row.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
    set(row.getByLabelText("Role"), "admin");
    fireEvent.click(row.getByRole("button", { name: "Save" }));
    await team().findByText("Role changed. It takes effect within 5 minutes.");
    expect(sent(`PATCH ${USERS}/${PERSON}/role`)).toEqual([{ role: "admin" }]);
    expect(team().getByTestId("person-row").textContent).toContain("Administrator");
  });

  it("removes a person after a confirmation", async () => {
    const { count } = stub("owner", {
      [`GET ${USERS}`]: () => json({ users: [person()] }),
      [`DELETE ${USERS}/${PERSON}`]: () => new Response(null, { status: 204 }),
    });
    await open();
    await team().findByTestId("person-row");
    click(team(), "Remove meera@example.com");
    expect(team().getByText("Remove this person? Access ends within 5 minutes.")).toBeTruthy();
    expect(count(`DELETE ${USERS}/${PERSON}`)).toBe(0);
    click(team(), "Remove");
    await team().findByText("meera@example.com has been removed.");
    expect(team().queryByTestId("person-row")).toBeNull();
  });

  it("the last owner stays, and says why", async () => {
    stub("owner", {
      [`GET ${USERS}`]: () => json({ users: [person({ role: "owner" })] }),
      [`DELETE ${USERS}/${PERSON}`]: () => json({ error: "the last owner cannot be removed or demoted" }, 409),
    });
    await open();
    await team().findByTestId("person-row");
    click(team(), "Remove meera@example.com");
    click(team(), "Remove");
    expect((await team().findByRole("alert")).textContent).toBe("The workspace must have at least one owner.");
    expect(team().getByTestId("person-row")).toBeTruthy();
  });
});
