import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../App";
import { putFile } from "../api/upload";

// The Models view and picking by name (Task 39E, ADR-0033), through the app.

const M = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const V = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
const VERSION = { id: V, model_id: M, version_label: "v1", feature_schema: { age: "number" }, prediction_schema: { approved: "boolean" }, status: "active" };
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const LINK = "https://store.test/up/x.csv?X-Amz-Signature=s";

type Handler = (req: Request) => Response | Promise<Response>;
function stub(role: string, routes: Record<string, Handler>) {
  const seen: Request[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const req = input instanceof Request ? input : new Request(String(input), init);
      const u = new URL(req.url);
      if (u.pathname === "/auth/session") return json({ subject: "alice", tenant_id: "t", role, expires_at: "2026-12-30T00:00:00Z" });
      seen.push(req.clone());
      const h = routes[`${req.method} ${u.pathname}`];
      return h ? h(req) : json({ error: "not found" }, 404);
    }),
  );
  return seen;
}
const versions = `/v1/models/${M}/versions`;
const baselines = `${versions}/${V}/baselines`;
const listed: Record<string, Handler> = {
  "GET /v1/models": () => json([{ id: M, name: "Loan approval" }]),
  [`GET ${versions}`]: () => json([VERSION]),
  [`GET ${baselines}`]: () => json({ baselines: [] }),
};
const baselineRow = (created_at: string) => ({ id: "b1", model_version_id: V, type: "static", stats_status: "ready", created_at });

async function open(choose = true) {
  fireEvent.click(await screen.findByRole("tab", { name: "Models" }));
  if (!choose) return;
  await screen.findByRole("option", { name: "Loan approval" });
  fireEvent.change(screen.getByLabelText("Model"), { target: { value: M } });
  await screen.findByRole("option", { name: "v1" });
  fireEvent.change(screen.getByLabelText("Version"), { target: { value: V } });
}
const upload = (label: string, button: string) => {
  fireEvent.change(screen.getByLabelText(label), { target: { files: [new File(["features.age,prediction.approved\n1,true\n"], "d.csv", { type: "text/csv" })] } });
  fireEvent.click(screen.getByRole("button", { name: button }));
};

describe("Models view", () => {
  afterEach(() => vi.useRealTimers());

  it("picking a model and a version by name fills the IDs every view uses", async () => {
    stub("viewer", listed);
    render(<App />);
    await open();
    expect((screen.getByLabelText("Model ID") as HTMLInputElement).value).toBe(M);
    expect((screen.getByLabelText("Model version ID") as HTMLInputElement).value).toBe(V);
    // an ID that is not in the list still works, and shows no wrong name
    fireEvent.change(screen.getByLabelText("Model ID"), { target: { value: V } });
    expect((screen.getByLabelText("Model") as HTMLSelectElement).value).toBe("");
  });

  it("an empty workspace: add a model, then a version, and both are chosen", async () => {
    const made: unknown[] = [];
    stub("owner", {
      "GET /v1/models": () => json([]),
      "POST /v1/models": async (r) => (made.push(await r.json()), json({ id: M, name: "Loan approval" }, 201)),
      [`GET ${versions}`]: () => json([]),
      [`POST ${versions}`]: async (r) => (made.push(await r.json()), json(VERSION, 201)),
      [`GET ${baselines}`]: () => json({ baselines: [] }),
    });
    render(<App />);
    await open(false);
    const model = await screen.findByRole("form", { name: "Add a model" });
    fireEvent.change(within(model).getByLabelText("Model name"), { target: { value: " Loan approval " } });
    fireEvent.click(within(model).getByRole("button", { name: "Add model" }));

    const form = await screen.findByRole("form", { name: "Add a version" });
    const f = within(form);
    const add = f.getByRole("button", { name: "Add version" }) as HTMLButtonElement;
    expect(add.disabled).toBe(true);
    fireEvent.change(f.getByLabelText("Version name"), { target: { value: "v1" } });
    fireEvent.change(f.getByLabelText("Input 1 name"), { target: { value: "age" } });
    fireEvent.click(f.getByRole("button", { name: "Add input" }));
    expect(add.disabled).toBe(true);
    fireEvent.click(f.getByRole("button", { name: "Remove input 2" }));
    fireEvent.change(f.getByLabelText("Output 1 name"), { target: { value: "approved" } });
    fireEvent.change(f.getByLabelText("Output 1 type"), { target: { value: "boolean" } });
    fireEvent.click(add);

    expect(await screen.findByText("features.age,prediction.approved")).toBeTruthy();
    expect(screen.getByText("ground_truth.approved")).toBeTruthy();
    expect(made).toEqual([
      { name: "Loan approval" },
      { version_label: "v1", feature_schema: { age: "number" }, prediction_schema: { approved: "boolean" }, performance_spec: { targets: [{ label: "approved", task: "binary" }] } },
    ]);
    expect((screen.getByLabelText("Version") as HTMLSelectElement).value).toBe(V);
    expect(await screen.findByText("Not uploaded yet.")).toBeTruthy();
    expect((screen.getByLabelText("New data file") as HTMLInputElement).disabled).toBe(true);
  });

  it("a name that is taken is said so", async () => {
    stub("admin", { "GET /v1/models": () => json([]), "POST /v1/models": () => json({ error: "conflict" }, 409) });
    render(<App />);
    await open(false);
    const f = within(await screen.findByRole("form", { name: "Add a model" }));
    fireEvent.change(f.getByLabelText("Model name"), { target: { value: "x" } });
    fireEvent.click(f.getByRole("button", { name: "Add model" }));
    expect((await screen.findByRole("alert")).textContent).toContain("A model with this name already exists.");
  });

  it("a viewer sees the version but no form and no upload", async () => {
    stub("viewer", listed);
    render(<App />);
    await open();
    expect(await screen.findByText("Not uploaded yet.")).toBeTruthy();
    expect(screen.getByText("Your role can view models but not add them or upload data.")).toBeTruthy();
    for (const name of ["Add a model", "Add a version", "Upload normal data", "Upload new data"]) expect(screen.queryByRole("form", { name })).toBeNull();
  });

  it("normal data, from the file to ready: the file goes to the storage alone, the version is locked meanwhile", async () => {
    let isReady = false;
    const seen = stub("ml_engineer", {
      ...listed,
      [`GET ${baselines}`]: () => json({ baselines: isReady ? [baselineRow(new Date().toISOString())] : [] }),
      "POST /v1/predictions/batch-upload/files": () => json({ pointer: "s3://up/x.csv", upload_url: LINK, expires_at: "2026-12-24T10:15:00Z" }, 201),
      "PUT /up/x.csv": () => new Response(null, { status: 200 }),
      "POST /v1/predictions/batch-upload": () => json({ batch_job_id: "j1" }, 202),
      "GET /v1/predictions/batch-upload/j1": () =>
        json({ batch_job_id: "j1", status: "completed", rows_accepted: 1, rows_rejected: 1, errors: [{ row: 2, field: "features.age", message: "must be a number" }], error_code: null, finished_at: new Date().toISOString(), archive_prefix: "s3://raw/tenant_id=t/date=d/" }),
      [`POST ${baselines}`]: () => ((isReady = true), json({ id: "b1", stats_status: "ready", computed_stats: { features: { age: { counts: [1] } } } }, 201)),
    });
    render(<App />);
    await open();
    await screen.findByText("Not uploaded yet.");
    vi.useFakeTimers({ shouldAdvanceTime: true });
    upload("Normal data file", "Upload normal data");
    expect(await screen.findByText("Checking the rows…")).toBeTruthy();
    expect((screen.getByLabelText("Version") as HTMLSelectElement).disabled).toBe(true);
    await vi.advanceTimersByTimeAsync(3_000);
    expect(await screen.findByText(/Waiting about a minute/)).toBeTruthy();
    expect(seen.some((r) => r.method === "POST" && r.url.endsWith("/baselines"))).toBe(false);
    await vi.advanceTimersByTimeAsync(65_000);
    expect(await screen.findByText("Normal data is ready.")).toBeTruthy();
    expect(screen.getByText("Rows accepted: 1. Rows not used: 1.")).toBeTruthy();
    expect(screen.getByText("must be a number")).toBeTruthy();
    expect(await screen.findByText(/^Ready since /)).toBeTruthy();
    // normal rows of this moment and new ones must not share a 5-minute group
    expect(screen.getByText(/so that normal and new rows are not mixed/)).toBeTruthy();
    expect((screen.getByLabelText("New data file") as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByLabelText("Version") as HTMLSelectElement).disabled).toBe(false);

    const put = seen.find((r) => r.method === "PUT")!;
    expect(put.url).toBe(LINK);
    expect(put.credentials).toBe("omit");
    expect(put.headers.has("Authorization")).toBe(false);
    const made = seen.find((r) => r.method === "POST" && r.url.endsWith("/baselines"))!;
    expect(await made.json()).toEqual({ type: "static", reference_pointer: "s3://raw/tenant_id=t/date=d/" });
  });

  it("new data, once normal data is old enough: says when to look, makes no baseline; errors are alerts", async () => {
    let status = 201;
    const seen = stub("owner", {
      ...listed,
      [`GET ${baselines}`]: () => json({ baselines: [baselineRow("2026-12-01T08:00:00Z")] }),
      "POST /v1/predictions/batch-upload/files": () => (status === 201 ? json({ pointer: "s3://up/x.csv", upload_url: LINK, expires_at: "" }, 201) : json({ error: "off" }, status)),
      "PUT /up/x.csv": () => new Response(null, { status: 200 }),
      "POST /v1/predictions/batch-upload": () => json({ batch_job_id: "j1" }, 202),
      "GET /v1/predictions/batch-upload/j1": () => json({ batch_job_id: "j1", status: "completed", rows_accepted: 1, rows_rejected: 0, errors: [], error_code: null, finished_at: new Date().toISOString(), archive_prefix: null }),
    });
    render(<App />);
    await open();
    expect(await screen.findByText("Ready since 12-01 08:00 UTC.")).toBeTruthy();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    upload("New data file", "Upload new data");
    await vi.advanceTimersByTimeAsync(3_100);
    expect(await screen.findByText(/^Uploaded\. Open Drift in about \d+ minutes? and press Show charts\.$/)).toBeTruthy();
    expect(seen.some((r) => r.method === "POST" && r.url.endsWith("/baselines"))).toBe(false);
    status = 503;
    upload("New data file", "Upload new data");
    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("File uploads are not switched on here"));
  });

  it("putFile follows only http(s) links, sends no type, and tells refusal from no answer", async () => {
    const fn = vi.fn(async (_url: string, _init: RequestInit) => new Response(null, { status: 403 }));
    vi.stubGlobal("fetch", fn);
    const file = new File(["x"], "d.csv", { type: "text/csv" });
    expect(await putFile("javascript:alert(1)", file)).toEqual({ kind: "network" });
    expect(await putFile("not a link", file)).toEqual({ kind: "network" });
    expect(fn).not.toHaveBeenCalled();
    expect(await putFile(LINK, file)).toEqual({ kind: "refused", status: 403 });
    expect((fn.mock.calls[0]![1].body as Blob).type).toBe("");
    fn.mockRejectedValueOnce(new TypeError("Failed to fetch"));
    expect(await putFile(LINK, file)).toEqual({ kind: "network" });
  });
});
