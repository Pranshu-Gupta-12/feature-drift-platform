import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";

const MODEL = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";
const ALICE = { subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role: "ml_engineer", expires_at: "2026-12-30T00:00:00Z" };

type Body = unknown;

/**
 * Signed in as ALICE: GET /auth/session answers the session; every other
 * request goes to `api`, whose calls the tests inspect.
 */
function signedIn(api: (req: Request) => Response | Promise<Response>) {
  const fn = vi.fn(async (req: Request) => api(req));
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const req = input instanceof Request ? input : new Request(String(input), init);
      if (new URL(req.url).pathname === "/auth/session") {
        return new Response(JSON.stringify(ALICE), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      // Task 39E: the picker's names are asked for on every page; not what these tests are about.
      if (new URL(req.url).pathname === "/v1/models") return new Response("[]", { status: 200, headers: { "Content-Type": "application/json" } });
      return fn(req);
    }),
  );
  return fn;
}

function stubFetch(status: number, body: Body, contentType = "application/json") {
  return signedIn(async () => new Response(typeof body === "string" ? body : JSON.stringify(body), { status, headers: { "Content-Type": contentType } }));
}

function point(i: number, value: number) {
  const s = new Date(Date.UTC(2026, 9, 7, 11, i * 5));
  return { window_start: s.toISOString(), window_end: new Date(s.getTime() + 300_000).toISOString(), value, sample_count: 10 };
}

function series(feature: string, by: "stream" | "batch", values: number[], metric = "psi") {
  return { model_version_id: VERSION, feature_name: feature, metric_type: metric, computed_by: by, points: values.map((v, i) => point(i, v)) };
}

async function fillAndSubmit(opts: { features?: string; window?: string; metrics?: string[] } = {}) {
  fireEvent.change(await screen.findByLabelText("Model ID"), { target: { value: MODEL } });
  fireEvent.change(screen.getByLabelText("Model version ID"), { target: { value: VERSION } });
  if (opts.window) fireEvent.change(screen.getByLabelText("Time range"), { target: { value: opts.window } });
  if (opts.features !== undefined) fireEvent.change(screen.getByLabelText(/Features/), { target: { value: opts.features } });
  if (opts.metrics) fireEvent.click(screen.getByRole("button", { name: /^Measures/ }));
  for (const m of opts.metrics ?? []) fireEvent.click(screen.getByLabelText(m));
  fireEvent.click(screen.getByRole("button", { name: "Show charts" }));
}

describe("App (signed in)", () => {
  it("there is no development token box: every mode signs in through the gateway", async () => {
    stubFetch(200, []);
    render(<App />);
    expect(await screen.findByTestId("session-bar")).toBeTruthy();
    expect(screen.queryByText(/DEVELOPMENT ONLY/)).toBeNull();
    expect(screen.queryByLabelText(/bearer token/i)).toBeNull();
  });

  it("W-1/W-2/W-9-filters: builds the request from the form through the generated client", async () => {
    const fn = stubFetch(200, []);
    render(<App />);
    await fillAndSubmit({ window: "7d", features: "age\ncountry", metrics: ["psi", "ks"] });
    await waitFor(() => expect(fn).toHaveBeenCalledTimes(1));
    const url = new URL(fn.mock.calls[0]![0].url);
    expect(url.pathname).toBe(`/v1/models/${MODEL}/versions/${VERSION}/drift`);
    expect(url.searchParams.get("window")).toBe("7d");
    expect(url.searchParams.getAll("feature_name")).toEqual(["age", "country"]);
    expect(url.searchParams.getAll("metric_type")).toEqual(["psi", "ks"]);
  });

  it("a chosen version's features are ticked in a drop-down; another version starts again with all", async () => {
    const other = "b2b2b2b2-b2b2-4b2b-8b2b-b2b2b2b2b2b2";
    const version = (id: string, label: string, features: string[]) => ({
      id,
      model_id: MODEL,
      version_label: label,
      status: "active",
      feature_schema: Object.fromEntries(features.map((f) => [f, { type: "number" }])),
      created_at: "2026-10-01T00:00:00Z",
    });
    const seen = routeFetch({
      "/auth/session": session(ALICE),
      [`/v1/models/${MODEL}/versions/`]: session([]),
      [`/v1/models/${MODEL}/versions`]: session([version(VERSION, "v1", ["income", "age"]), version(other, "v2", ["price"])]),
      "/v1/models": session([{ id: MODEL, name: "loans", created_at: "2026-10-01T00:00:00Z" }]),
    });
    render(<App />);
    const features = () => screen.getByRole("button", { name: /^Features/ }) as HTMLButtonElement;
    await screen.findByRole("option", { name: "loans" });
    expect(features().disabled).toBe(true); // no version yet
    fireEvent.change(screen.getByLabelText("Model"), { target: { value: MODEL } });
    await screen.findByRole("option", { name: "v1" });
    fireEvent.change(screen.getByLabelText("Version"), { target: { value: VERSION } });
    fireEvent.click(features());
    expect(screen.getByLabelText("income")).toBeTruthy();
    fireEvent.click(screen.getByLabelText("age"));
    fireEvent.click(screen.getByRole("button", { name: "Show charts" }));
    await screen.findByText("No metrics in this window.");
    const asked = new URL(seen.find((r) => r.url.includes("/drift"))!.url);
    expect(asked.searchParams.getAll("feature_name")).toEqual(["age"]);
    fireEvent.change(screen.getByLabelText("Version"), { target: { value: other } });
    expect(features().textContent).toBe("All features");
  });

  it("pointing at a chart shows the nearest value, its time and its samples", async () => {
    stubFetch(200, [series("age", "stream", [0.1, 0.4, 0.2])]);
    render(<App />);
    await fillAndSubmit();
    const svg = (await screen.findByTestId("series")).querySelector("svg")!;
    svg.getBoundingClientRect = () => ({ left: 0, top: 0, width: 640, height: 200 }) as DOMRect;
    expect(screen.queryByTestId("readout")).toBeNull();
    fireEvent(svg, new MouseEvent("pointermove", { bubbles: true, clientX: 330 }));
    expect(screen.getByTestId("readout").textContent).toBe("0.47 Oct, 11:05 UTC10 samples");
    fireEvent.pointerOut(svg, { relatedTarget: document.body });
    expect(screen.queryByTestId("readout")).toBeNull();
  });

  it("default window is 24h", async () => {
    const fn = stubFetch(200, []);
    render(<App />);
    await fillAndSubmit();
    await waitFor(() => expect(fn).toHaveBeenCalled());
    expect(new URL(fn.mock.calls[0]![0].url).search).toBe("?window=24h");
  });

  it("W-4: loading state disables the form", async () => {
    let resolve!: (r: Response) => void;
    signedIn(() => new Promise<Response>((r) => (resolve = r)));
    render(<App />);
    await fillAndSubmit();
    expect(await screen.findByText("Loading…")).toBeTruthy();
    expect((screen.getByRole("button", { name: "Show charts" }) as HTMLButtonElement).disabled).toBe(true);
    resolve(new Response("[]", { status: 200, headers: { "Content-Type": "application/json" } }));
    expect(await screen.findByText("No metrics in this window.")).toBeTruthy();
  });

  it("W-5: empty state", async () => {
    stubFetch(200, []);
    render(<App />);
    await fillAndSubmit();
    expect(await screen.findByText("No metrics in this window.")).toBeTruthy();
  });

  it.each([
    [400, { errors: [{ field: "window", message: "bad" }] }, "The query was rejected (400)."],
    [403, { error: "forbidden" }, "Not authorized (403): your role cannot read drift metrics."],
    [404, { error: "model version not found" }, "Model version not found (404)."],
    [500, { error: "internal error" }, "The Query Service failed (500). Try again later."],
  ])("W-6: %i error state", async (status, body, text) => {
    stubFetch(status, body, typeof body === "string" ? "text/plain" : "application/json");
    render(<App />);
    await fillAndSubmit();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain(text);
  });

  it("W-7: stream-only, batch-only and overlapping stream+batch render as separate series with separate paths", async () => {
    stubFetch(200, [
      series("bo", "batch", [0.3, 0.4]),
      series("ov", "batch", [0.17, 0.18]),
      series("ov", "stream", [0.21, 0.22, 0.23]),
      series("so", "stream", [0.5, 0.6]),
    ]);
    const { container } = render(<App />);
    await fillAndSubmit();
    await waitFor(() => expect(screen.getAllByTestId("series")).toHaveLength(4));
    const captions = screen.getAllByTestId("series").map((f) => f.querySelector("figcaption")!.textContent);
    expect(captions).toEqual(["bo · psi · batch", "ov · psi · batch", "ov · psi · stream", "so · psi · stream"]);
    const paths = Array.from(container.querySelectorAll("path[data-series]"));
    expect(paths).toHaveLength(4);
    expect(new Set(paths.map((p) => p.getAttribute("data-series"))).size).toBe(4);
    // The overlapping feature's two series never share a path.
    const ovPaths = paths.filter((p) => p.getAttribute("data-series")!.startsWith("ov "));
    expect(ovPaths).toHaveLength(2);
    expect(ovPaths[0]!.getAttribute("d")).not.toBe(ovPaths[1]!.getAttribute("d"));
  });

  it("W-8: hostile feature names are rendered as text only", async () => {
    const hostile = [
      "<script>alert(1)</script>",
      "<img src=x onerror=alert(1)>",
      '"><svg onload=alert(1)>',
      "'; DROP TABLE drift_metrics;--",
    ];
    stubFetch(200, hostile.map((h, i) => series(h, "stream", [0.1 * (i + 1), 0.2])));
    const { container } = render(<App />);
    await fillAndSubmit();
    await waitFor(() => expect(screen.getAllByTestId("series")).toHaveLength(4));
    const text = container.textContent ?? "";
    for (const h of hostile) {
      expect(text).toContain(`${h} · psi · stream`);
    }
    expect(container.querySelector("script")).toBeNull();
    expect(container.querySelector("img")).toBeNull();
    // only the four chart SVGs, the picture and the interface's own icons
    expect(container.querySelectorAll("[data-testid=series] svg").length).toBe(4);
    for (const svg of Array.from(container.querySelectorAll("svg"))) {
      expect(svg.closest("[data-testid=series]") !== null || ["art", "icon"].includes(svg.getAttribute("class") ?? "")).toBe(true);
    }
    for (const el of Array.from(container.querySelectorAll("*"))) {
      for (const attr of Array.from(el.attributes)) {
        expect(attr.name.startsWith("on")).toBe(false);
      }
    }
  });

  it("W-9: a hostile error payload is rendered as text", async () => {
    stubFetch(500, { error: "<img src=x onerror=alert(1)>" });
    const { container } = render(<App />);
    await fillAndSubmit();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("<img src=x onerror=alert(1)>");
    expect(container.querySelector("img")).toBeNull();
  });

  it("W-10: nothing is stored, put in the URL/history or logged; the session cookie is the only credential", async () => {
    const fn = stubFetch(200, [series("age", "stream", [0.1, 0.2])]);
    const setItem = vi.spyOn(Storage.prototype, "setItem");
    const cookieSet = vi.spyOn(Document.prototype, "cookie", "set");
    const push = vi.spyOn(window.history, "pushState");
    const replace = vi.spyOn(window.history, "replaceState");
    const logs = (["log", "info", "warn", "error", "debug"] as const).map((m) => vi.spyOn(console, m));
    render(<App />);
    await fillAndSubmit();
    await waitFor(() => expect(screen.getAllByTestId("series")).toHaveLength(1));
    expect(setItem).not.toHaveBeenCalled();
    expect(cookieSet).not.toHaveBeenCalled();
    expect(push).not.toHaveBeenCalled();
    expect(replace).not.toHaveBeenCalled();
    expect(window.localStorage.length).toBe(0);
    expect(window.sessionStorage.length).toBe(0);
    expect(document.cookie).toBe("");
    const req = fn.mock.calls[0]![0];
    expect(req.headers.has("Authorization")).toBe(false);
    expect(req.credentials).toBe("same-origin");
    for (const spy of logs) {
      for (const call of spy.mock.calls) {
        expect(JSON.stringify(call)).not.toContain(ALICE.tenant_id);
      }
    }
  });

});

// Production: the API Gateway's browser login (Task 24, ADR-0014).
const JSON_TYPE = { "Content-Type": "application/json" };
const SIGNED_IN = { subject: "alice", tenant_id: "11111111-1111-4111-8111-111111111111", role: "viewer", expires_at: "2026-12-14T00:00:00Z" };

function requestOf(input: RequestInfo | URL, init?: RequestInit): Request {
  return input instanceof Request ? input : new Request(String(input), init);
}

/** A fetch stub that answers by path prefix; every request is recorded. */
function routeFetch(routes: Record<string, (req: Request) => Response>) {
  const seen: Request[] = [];
  const fn = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const req = requestOf(input, init);
    seen.push(req);
    const path = new URL(req.url).pathname;
    for (const [prefix, answer] of Object.entries(routes)) {
      if (path.startsWith(prefix)) return answer(req);
    }
    return new Response("not found", { status: 404 });
  });
  vi.stubGlobal("fetch", fn);
  return seen;
}

const session = (body: unknown, status = 200) => () => new Response(JSON.stringify(body), { status, headers: JSON_TYPE });

describe("App (production mode)", () => {
  beforeEach(() => {
    vi.stubEnv("DEV", false);
  });

  it("W-12/L-1: signed out: a Sign in link to /auth/login, no token input, no /v1 call", async () => {
    const seen = routeFetch({ "/auth/session": session({ error: "not signed in" }, 401) });
    render(<App navigate={vi.fn()} />);
    const link = await screen.findByRole("link", { name: "Sign in" });
    expect(link.getAttribute("href")).toBe("/auth/login");
    expect(screen.queryByTestId("dev-token-input")).toBeNull();
    expect(screen.queryByLabelText(/OIDC bearer token/)).toBeNull();
    expect(screen.queryByRole("button", { name: "Show charts" })).toBeNull();
    expect(seen.map((r) => new URL(r.url).pathname)).toEqual(["/auth/session"]);
    expect(seen[0]!.credentials).toBe("same-origin");
  });

  it("L-2: signed in: user, tenant and role as text; the query goes to /v1 with the cookie and no Authorization header", async () => {
    const hostile = "<img src=x onerror=alert(1)>";
    const seen = routeFetch({
      "/auth/session": session({ ...SIGNED_IN, subject: hostile }),
      "/v1/": () => new Response(JSON.stringify([series("age", "stream", [0.1, 0.2])]), { status: 200, headers: JSON_TYPE }),
    });
    const { container } = render(<App navigate={vi.fn()} />);
    const bar = await screen.findByTestId("session-bar");
    expect(bar.textContent).toContain(hostile);
    expect(bar.textContent).toContain(SIGNED_IN.tenant_id);
    expect(bar.textContent).toContain("viewer");
    expect(container.querySelector("img")).toBeNull();
    expect(screen.queryByTestId("dev-token-input")).toBeNull();
    fireEvent.change(screen.getByLabelText("Model ID"), { target: { value: MODEL } });
    fireEvent.change(screen.getByLabelText("Model version ID"), { target: { value: VERSION } });
    fireEvent.click(screen.getByRole("button", { name: "Show charts" }));
    await waitFor(() => expect(screen.getAllByTestId("series")).toHaveLength(1));
    const drift = seen.find((r) => new URL(r.url).pathname.endsWith("/drift"))!;
    expect(new URL(drift.url).pathname).toBe(`/v1/models/${MODEL}/versions/${VERSION}/drift`);
    expect(new URL(drift.url).origin).toBe(window.location.origin);
    expect(drift.headers.has("Authorization")).toBe(false);
    expect(drift.headers.has("X-Api-Key")).toBe(false);
    expect(drift.credentials).toBe("same-origin");
  });

  it("L-3: Sign out posts to /auth/logout and goes to the provider's end-session URL", async () => {
    const end = "https://idp.example.test/realms/fddp/protocol/openid-connect/logout?client_id=fddp-dashboard";
    const seen = routeFetch({ "/auth/session": session(SIGNED_IN), "/auth/logout": session({ logout_url: end }) });
    const navigate = vi.fn();
    render(<App navigate={navigate} />);
    fireEvent.click(await screen.findByRole("button", { name: "Sign out" }));
    await waitFor(() => expect(navigate).toHaveBeenCalledWith(end));
    const out = seen.find((r) => new URL(r.url).pathname === "/auth/logout")!;
    expect(out.method).toBe("POST");
    expect(out.credentials).toBe("same-origin");
  });

  it.each(["javascript:alert(1)", "data:text/html,x", 42])("L-4: a non-http end-session URL (%s) is never followed", async (bad) => {
    routeFetch({ "/auth/session": session(SIGNED_IN), "/auth/logout": session({ logout_url: bad }) });
    const navigate = vi.fn();
    render(<App navigate={navigate} />);
    fireEvent.click(await screen.findByRole("button", { name: "Sign out" }));
    await waitFor(() => expect(navigate).toHaveBeenCalledWith("/"));
  });

  it("L-5: a 401 from /v1 (the session ended) returns to Sign in", async () => {
    routeFetch({
      "/auth/session": session(SIGNED_IN),
      "/v1/models/": () => new Response("unauthorized\n", { status: 401, headers: { "Content-Type": "text/plain" } }),
    });
    render(<App navigate={vi.fn()} />);
    await screen.findByTestId("session-bar");
    fireEvent.change(screen.getByLabelText("Model ID"), { target: { value: MODEL } });
    fireEvent.change(screen.getByLabelText("Model version ID"), { target: { value: VERSION } });
    fireEvent.click(screen.getByRole("button", { name: "Show charts" }));
    expect(await screen.findByRole("link", { name: "Sign in" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Show charts" })).toBeNull();
  });

  it("T39E: a 401 while the names load returns to Sign in; any other failure leaves the IDs usable", async () => {
    routeFetch({ "/auth/session": session(SIGNED_IN), "/v1/models": () => new Response("unauthorized", { status: 401 }) });
    const { unmount } = render(<App navigate={vi.fn()} />);
    expect(await screen.findByRole("link", { name: "Sign in" })).toBeTruthy();
    unmount();
    routeFetch({ "/auth/session": session(SIGNED_IN), "/v1/models": () => new Response("x", { status: 503 }) });
    render(<App navigate={vi.fn()} />);
    expect(await screen.findByText("The names could not be loaded. You can still use the IDs.")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    expect((screen.getByLabelText("Model ID") as HTMLInputElement).disabled).toBe(false);
  });

  it.each([
    ["a server error", () => new Response("boom", { status: 500 })],
    ["a malformed body", () => new Response(JSON.stringify({ subject: 1 }), { status: 200, headers: JSON_TYPE })],
  ])("L-6: sign-in unavailable on %s", async (_name, answer) => {
    routeFetch({ "/auth/session": answer });
    render(<App navigate={vi.fn()} />);
    expect((await screen.findByRole("alert")).textContent).toContain("Sign-in is unavailable");
    expect(screen.queryByRole("button", { name: "Show charts" })).toBeNull();
  });
});
