import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "../App";
import type { ModelVersion, Repair, RepairResult } from "../api/client";
import { RepairView } from "./RepairView";

// Task 43 (ADR-0035): the Repair view through the generated client; fetch is
// stubbed per method and path.

const MODEL = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";
const MADE = "b2b2b2b2-b2b2-4b2b-8b2b-b2b2b2b2b2b2";
const JOB = "c0000000-0000-4000-8000-000000000001";
const LIST = `/v1/models/${MODEL}/versions/${VERSION}/repairs`;
const JSON_TYPE = { "Content-Type": "application/json" };

const version: ModelVersion = {
  id: VERSION,
  model_id: MODEL,
  version_label: "v1",
  status: "active",
  feature_schema: { x: "number" },
  performance_spec: { targets: [{ label: "bad", task: "binary", score: "risk", positive: true, threshold: 0.5 }] },
};

const result: RepairResult = {
  task: "binary",
  measure: "macro_f1",
  rows: { used: 5000, learn: 3000, tune: 1000, test: 1000 },
  days: { from: "2026-12-01", to: "2026-12-23", test_from: "2026-12-19T04:00:00Z" },
  answers: { predictions: 9000, known: 5000 },
  best: "new_model",
  candidates: [
    { name: "current", metrics: { accuracy: 0.6, macro_f1: 0.43 } },
    { name: "quick_fix", metrics: { accuracy: 0.7, macro_f1: 0.5 }, better: true, cut_off: 0.35 },
    { name: "new_model", metrics: { accuracy: 0.9, macro_f1: 0.86 }, better: true, cut_off: 0.4 },
    { name: "simple_guess", metrics: { accuracy: 0.6, macro_f1: 0.38 } },
  ],
  inputs: [{ name: "x", type: "number" }],
  left_out: [{ name: "id", reason: "no_common_words" }],
};

const repair = (over: Partial<Repair> = {}): Repair => ({
  id: JOB,
  model_id: MODEL,
  model_version_id: VERSION,
  from: "2026-12-01",
  to: "2026-12-23",
  target: "bad",
  status: "completed",
  best: "new_model",
  created_at: "2026-12-24T09:14:00Z",
  ...over,
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: JSON_TYPE });
type Handler = (req: Request) => Response | Promise<Response>;

function stub(routes: Record<string, Handler>) {
  const seen: { key: string; body: string }[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const req = input instanceof Request ? input : new Request(String(input), init);
      const key = `${req.method} ${new URL(req.url).pathname}`;
      seen.push({ key, body: req.method === "GET" ? "" : await req.clone().text() });
      const all: Record<string, Handler> = { "GET /v1/training-setting": () => json({ enabled: true }), [`GET ${LIST}`]: () => json({ repairs: [] }), ...routes };
      const h = all[key];
      return h ? h(req.clone()) : new Response("not found", { status: 404 });
    }),
  );
  return seen;
}

function show(over: Partial<Parameters<typeof RepairView>[0]> = {}, v: ModelVersion = version) {
  const added = vi.fn();
  const catalog = { models: [{ id: MODEL, name: "m" }], versions: [v], failed: false, added };
  render(<RepairView token="" role="owner" modelId={MODEL} versionId={VERSION} catalog={catalog} active pollMs={20} {...over} />);
  return added;
}

const openResult = async () => {
  fireEvent.click(await screen.findByRole("button", { name: /^Show result/ }));
  return screen.findByTestId("repair-result");
};

describe("Repair view", () => {
  beforeEach(() => stub({}));

  it("an owner turns training on, then the form appears", async () => {
    let on = false;
    const seen = stub({
      "GET /v1/training-setting": () => json({ enabled: on }),
      "PATCH /v1/training-setting": async (r) => json({ enabled: (on = ((await r.json()) as { enabled: boolean }).enabled) }),
    });
    show();
    await screen.findByText("Training is not allowed.");
    expect(screen.queryByRole("form", { name: "New repair" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Allow training" }));
    await screen.findByRole("form", { name: "New repair" });
    expect(screen.getByTestId("training-state").textContent).toBe("Training is allowed.");
    expect(seen.find((s) => s.key.startsWith("PATCH"))?.body).toBe('{"enabled":true}');
  });

  it("an ML engineer cannot change the setting but may start; a viewer may do neither", async () => {
    stub({ "GET /v1/training-setting": () => json({ enabled: false }) });
    show({ role: "ml_engineer" });
    await screen.findByText(/Only an owner or administrator/);
    expect(screen.queryByRole("button", { name: /llow/ })).toBeNull();
  });

  it("a viewer sees results without any decision", async () => {
    stub({ [`GET ${LIST}`]: () => json({ repairs: [repair()] }), [`GET /v1/repairs/${JOB}`]: () => json(repair({ result })) });
    show({ role: "viewer" });
    const box = await openResult();
    expect(screen.getByText(/permits viewing repairs only/)).toBeTruthy();
    expect(screen.queryByRole("form")).toBeNull();
    expect(within(box).queryByRole("button")).toBeNull();
  });

  it("starts with costs, follows the job and stops asking when it ends", async () => {
    let asked = 0;
    const seen = stub({
      [`POST ${LIST}`]: () => json(repair({ status: "pending", best: undefined }), 202),
      [`GET ${LIST}`]: () => json({ repairs: asked++ === 0 ? [] : [repair({ status: asked < 3 ? "running" : "completed" })] }),
    });
    show();
    fireEvent.click(await screen.findByLabelText("Include the cost of errors"));
    const start = screen.getByRole("button", { name: "Start repair" }) as HTMLButtonElement;
    expect(start.disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Cost of a missed “yes”"), { target: { value: "100" } });
    fireEvent.change(screen.getByLabelText("Cost of a wrong “yes”"), { target: { value: "2.5" } });
    fireEvent.click(start);
    await screen.findByText("Waiting");
    await screen.findByText("New model performs better");
    expect(screen.queryByText(/in progress\. This/)).toBeNull();
    expect(JSON.parse(seen.find((s) => s.key.startsWith("POST"))!.body)).toMatchObject({ target: "bad", costs: { missed_yes: 100, false_yes: 2.5 } });
    const after = asked;
    await act(() => new Promise((r) => setTimeout(r, 80)));
    expect(asked).toBe(after);
  });

  it("shows why a start was refused", async () => {
    stub({ [`POST ${LIST}`]: () => json({ error: "at most 3 repairs may wait per workspace" }, 429) });
    show();
    fireEvent.click(await screen.findByRole("button", { name: "Start repair" }));
    expect((await screen.findByRole("alert")).textContent).toContain("Three repairs are already waiting");
  });

  it("compares, approves, adds the version with its own normal data, and downloads", async () => {
    const seen = stub({
      [`GET ${LIST}`]: () => json({ repairs: [repair()] }),
      [`GET /v1/repairs/${JOB}`]: () => json(repair({ result })),
      [`POST /v1/repairs/${JOB}/approve`]: () => json(repair({ result, decision: "approved", chosen: "new_model", created_version_id: MADE, file_expires_at: "2027-01-23T09:00:00Z" })),
      [`GET /v1/models/${MODEL}/versions`]: () => json([version, { ...version, id: MADE, version_label: "v2" }]),
      [`POST /v1/models/${MODEL}/versions/${MADE}/baselines`]: () => json({ id: "b1", stats_status: "pending" }, 201),
      [`GET /v1/repairs/${JOB}/model`]: () => new Response("onnx", { status: 200, headers: { "Content-Type": "application/octet-stream" } }),
    });
    const added = show();
    const box = await openResult();
    expect(within(box).getByRole("heading", { level: 2 }).textContent).toBe("The new model performs better: 86 compared with 43.");
    const row = within(box).getByRole("row", { name: /Balanced score/ });
    expect(within(row).getAllByRole("cell").map((c) => c.textContent)).toEqual(["43", "50", "86", "38"]);
    expect(within(box).getByText(/id \(no recurring words\)/)).toBeTruthy();
    expect((screen.getByLabelText("New version name") as HTMLInputElement).value).toBe("v2");
    fireEvent.click(screen.getByRole("button", { name: "Approve new model" }));
    await screen.findByText(/New model approved. Version/);
    expect(JSON.parse(seen.find((s) => s.key.endsWith("/approve"))!.body)).toEqual({ candidate: "new_model", version_label: "v2" });
    expect(JSON.parse(seen.find((s) => s.key.endsWith("/baselines"))!.body)).toEqual({ type: "rolling", rolling_window_config: { days: 7 } });
    expect(added).toHaveBeenCalledWith({ modelId: MODEL, version: expect.objectContaining({ id: MADE, version_label: "v2" }) });

    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: () => "blob:x", revokeObjectURL: () => {} }));
    expect(screen.getByText(/Available until 23 Jan 2027/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Download new model" }));
    await waitFor(() => expect(click).toHaveBeenCalledTimes(1));
  });

  it("a taken name keeps the form; the quick fix can be approved and has no download", async () => {
    const seen = stub({
      [`GET ${LIST}`]: () => json({ repairs: [repair()] }),
      [`GET /v1/repairs/${JOB}`]: () => json(repair({ result })),
      [`POST /v1/repairs/${JOB}/approve`]: () =>
        seen.filter((s) => s.key.endsWith("/approve")).length === 1
          ? json({ error: "a version with this label already exists" }, 409)
          : json(repair({ result, decision: "approved", chosen: "quick_fix", created_version_id: MADE })),
    });
    show();
    await openResult();
    fireEvent.change(screen.getByLabelText("Model to approve"), { target: { value: "quick_fix" } });
    fireEvent.click(screen.getByRole("button", { name: "Approve adjusted model" }));
    expect((await screen.findByRole("alert")).textContent).toContain("a version with this label already exists");
    fireEvent.click(screen.getByRole("button", { name: "Approve adjusted model" }));
    await screen.findByText(/answer “yes” when the score is 0.35 or higher/);
    expect(screen.queryByRole("button", { name: "Download new model" })).toBeNull();
  });

  it("no better model: nothing to approve, it can be closed", async () => {
    const none: RepairResult = { ...result, best: null, candidates: result.candidates.map((c) => ({ ...c, better: c.better === undefined ? undefined : false })) };
    stub({
      [`GET ${LIST}`]: () => json({ repairs: [repair({ best: undefined })] }),
      [`GET /v1/repairs/${JOB}`]: () => json(repair({ best: undefined, result: none })),
      [`POST /v1/repairs/${JOB}/reject`]: () => json(repair({ best: undefined, result: none, decision: "rejected" })),
    });
    show();
    const box = await openResult();
    expect(within(box).getByRole("heading", { level: 2 }).textContent).toMatch(/No better model was found/);
    expect(screen.queryByRole("button", { name: /^Approve/ })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Close repair" }));
    await screen.findByText("Closed. No changes were made.");
  });

  it("explains a failed repair and a version that cannot be repaired", async () => {
    stub({ [`GET ${LIST}`]: () => json({ repairs: [repair({ status: "failed", best: undefined, error_code: "not_enough_rows" })] }) });
    show({}, { ...version, performance_spec: undefined });
    await screen.findByText(/At least 1,000 rows with correct answers/);
    expect(screen.getByText(/cannot be repaired/)).toBeTruthy();
    expect(screen.queryByRole("form")).toBeNull();
  });

  it("several answers: the user chooses one", async () => {
    show({}, { ...version, performance_spec: { targets: [{ label: "price", task: "regression" }, { label: "kind", task: "multiclass" }] } });
    const start = (await screen.findByRole("button", { name: "Start repair" })) as HTMLButtonElement;
    expect(start.disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Output to repair"), { target: { value: "price" } });
    expect(start.disabled).toBe(false);
  });

  it("a 401 signs out; the view does nothing while hidden", async () => {
    const seen = stub({ [`GET ${LIST}`]: () => json({ error: "unauthorized" }, 401) });
    const out = vi.fn();
    show({ onUnauthorized: out });
    await waitFor(() => expect(out).toHaveBeenCalled());
    seen.length = 0;
    show({ active: false });
    await act(() => new Promise((r) => setTimeout(r, 60)));
    expect(seen).toEqual([]);
  });

  it("opens from an alert with the alert's version chosen", async () => {
    stub({
      "GET /auth/session": () => json({ subject: "a", tenant_id: MODEL, role: "ml_engineer", expires_at: "2026-12-30T00:00:00Z" }),
      "GET /v1/models": () => json([{ id: MODEL, name: "m" }]),
      [`GET /v1/models/${MODEL}/versions`]: () => json([version]),
      "GET /v1/alerts": () =>
        json({ alerts: [{ id: "d1", alert_rule_id: "d2", triggered_at: "2026-12-24T01:00:00Z", resolved_at: null, severity: "warning", status: "new", model_id: MODEL, model_version_id: VERSION, feature_name: "x", metric_type: "psi", breach_count: 1 }] }),
    });
    render(<App />);
    fireEvent.click(await screen.findByRole("tab", { name: "Alerts" }));
    fireEvent.click(screen.getByRole("button", { name: "Load alerts" }));
    fireEvent.click(await screen.findByRole("button", { name: "Repair the model of the alert on x, PSI" }));
    expect(screen.getByRole("tab", { name: "Repair" }).getAttribute("aria-selected")).toBe("true");
    await screen.findByRole("form", { name: "New repair" });
  });
});
