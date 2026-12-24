import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { App } from "../App";
import { AccuracyView } from "./AccuracyView";
import { DownloadResults } from "./DownloadResults";

const MODEL = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";
const JOB = "c3c3c3c3-c3c3-4c3c-8c3c-c3c3c3c3c3c3";

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

/** Records every request and answers it with `api`. */
function stub(api: (req: Request) => Response | Promise<Response>): Request[] {
  const seen: Request[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const req = input instanceof Request ? input : new Request(String(input), init);
      seen.push(req.clone());
      return api(req);
    }),
  );
  return seen;
}

const series = (feature: string, metric: string, values: number[]) => ({
  model_version_id: VERSION,
  feature_name: feature,
  metric_type: metric,
  computed_by: "batch",
  points: values.map((value, i) => ({
    window_start: new Date(Date.UTC(2026, 10, 1 + i)).toISOString(),
    window_end: new Date(Date.UTC(2026, 10, 2 + i)).toISOString(),
    value,
    sample_count: 50,
  })),
});

const view = (over: Partial<Parameters<typeof AccuracyView>[0]> = {}) => <AccuracyView onRepair={() => {}} token="" modelId={MODEL} versionId={VERSION} active {...over} />;
const show = () => fireEvent.click(screen.getByRole("button", { name: "Show charts" }));

describe("Accuracy view (Task 39D)", () => {
  it("asks for 30 days of daily results and draws one plainly named chart per metric", async () => {
    const seen = stub(() => json([series("is_fraud", "label_count", [40, 50]), series("is_fraud", "accuracy", [0.9, 0.8])]));
    const { container } = render(view());
    show();
    await waitFor(() => expect(screen.getAllByTestId("series")).toHaveLength(2));
    const url = new URL(seen[0]!.url);
    expect(url.pathname).toBe(`/v1/models/${MODEL}/versions/${VERSION}/drift`);
    expect(url.searchParams.get("window")).toBe("30d");
    expect(url.searchParams.get("resolution")).toBe("1d");
    expect(url.searchParams.getAll("metric_type")).toEqual(["accuracy", "f1", "macro_f1", "auc", "brier", "ece", "label_count"]);
    const first = screen.getAllByTestId("series")[0]!;
    expect(first.textContent).toContain("Accuracy");
    expect(first.textContent).toContain("is_fraud · accuracy");
    expect(first.textContent).toContain("Lower is worse.");
    expect(first.textContent).toContain("2026-11-01 to 2026-11-02, 2 days with results");
    expect(container.querySelector("path[stroke-dasharray]")).toBeNull();
    expect(screen.queryByTestId("mark")).toBeNull();
  });

  it("a number model: its own metrics, 90 days, and the zero line on bias", async () => {
    const seen = stub(() => json([series("price", "mae", [2, 3]), series("price", "bias", [1, 2])]));
    render(view());
    fireEvent.change(screen.getByLabelText("Days back"), { target: { value: "90" } });
    fireEvent.change(screen.getByLabelText("What the model predicts"), { target: { value: "number" } });
    show();
    expect(await screen.findByText("Average error")).toBeTruthy();
    const q = new URL(seen[0]!.url).searchParams;
    expect(q.get("window")).toBe("90d");
    expect(q.getAll("metric_type")).toEqual(["mae", "rmse", "bias", "label_count"]);
    expect(screen.getAllByTestId("mark")).toHaveLength(1);
  });

  it("the change signal asks for the cusum metrics and marks the level", async () => {
    const seen = stub(() => json([series("is_fraud", "cusum_accuracy", [0, 6])]));
    render(view());
    fireEvent.click(screen.getByLabelText("Show the change signal"));
    show();
    expect(await screen.findByText("Change signal: Accuracy")).toBeTruthy();
    expect(new URL(seen[0]!.url).searchParams.getAll("metric_type")).toContain("cusum_accuracy");
    expect(screen.getAllByTestId("mark")).toHaveLength(1);
  });

  it("explains an empty answer; shows a refusal; ends the session on a 401", async () => {
    let answer = () => json([]);
    stub(() => answer());
    const out = vi.fn();
    render(view({ onUnauthorized: out }));
    show();
    expect(await screen.findByText(/at least 30 predictions a day/)).toBeTruthy();
    answer = () => json({ error: "forbidden" }, 403);
    show();
    expect((await screen.findByRole("alert")).textContent).toContain("Not authorized (403)");
    answer = () => json({ error: "unauthorized" }, 401);
    show();
    await waitFor(() => expect(out).toHaveBeenCalledTimes(1));
  });

  it("charts of a version disappear when another is entered; labels are text, never HTML", async () => {
    stub(() => json([series("<img src=x>", "accuracy", [0.9, 0.8])]));
    const { container, rerender } = render(view());
    show();
    await screen.findByTestId("series");
    expect(container.querySelector("img")).toBeNull();
    rerender(view({ versionId: JOB }));
    expect(screen.queryByTestId("series")).toBeNull();
    rerender(view({ versionId: "nope" }));
    expect((screen.getByRole("button", { name: "Show charts" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("in the app: a tab after Drift that uses the shared IDs", async () => {
    const seen = stub((req) =>
      new URL(req.url).pathname === "/auth/session"
        ? json({ subject: "alice", tenant_id: MODEL, role: "viewer", expires_at: "2026-12-30T00:00:00Z" })
        : json([]),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("tab", { name: "Accuracy" }));
    fireEvent.change(screen.getByLabelText("Model ID"), { target: { value: MODEL } });
    fireEvent.change(screen.getByLabelText("Model version ID"), { target: { value: VERSION } });
    show();
    await waitFor(() => expect(seen.some((r) => r.url.includes(`/versions/${VERSION}/drift?`))).toBe(true));
    expect(within(screen.getByRole("tabpanel")).getByRole("heading", { name: "Download results" })).toBeTruthy();
  });
});

describe("Download results (Task 39D)", () => {
  const job = (status: string, more: object = {}) => ({ job_id: JOB, status, ...more });
  const box = (over: Partial<Parameters<typeof DownloadResults>[0]> = {}) => <DownloadResults token="" versionId={VERSION} active pollMs={5} {...over} />;
  const prepare = () => fireEvent.click(screen.getByRole("button", { name: "Prepare file" }));

  it("prepares, follows the job and downloads the file under a clear name", async () => {
    const states = ["running", "completed"];
    const seen = stub((req) => {
      if (req.method === "POST") return json(job("pending"), 202);
      if (req.url.endsWith("/download")) return new Response("day,value\r\n", { status: 200, headers: { "Content-Type": "text/csv; charset=utf-8" } });
      return json(job(states.shift() ?? "completed", { row_count: 12 }));
    });
    const create = vi.fn((_: Blob) => "blob:x");
    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: create, revokeObjectURL: vi.fn() }));
    const names: string[] = [];
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
      names.push(this.download);
    });
    render(box());
    fireEvent.change(screen.getByLabelText("Download from (UTC day)"), { target: { value: "2026-11-01" } });
    fireEvent.change(screen.getByLabelText("Download to (UTC day)"), { target: { value: "2026-11-30" } });
    prepare();
    expect(await screen.findByText(/The file is ready: 12 rows/)).toBeTruthy();
    expect(new URL(seen[0]!.url).pathname).toBe("/v1/export/drift");
    expect(await seen[0]!.json()).toEqual({ model_version_id: VERSION, resolution: "1d", from: "2026-11-01", to: "2026-11-30" });
    fireEvent.click(screen.getByRole("button", { name: "Download CSV" }));
    await waitFor(() => expect(names).toEqual(["drift-results-a1a1a1a1-daily-2026-11-01-to-2026-11-30.csv"]));
    expect(new URL(seen[seen.length - 1]!.url).pathname).toBe(`/v1/export/drift/${JOB}/download`);
    expect(create.mock.calls[0]![0].size).toBe(11);
  });

  it("polling stops when the job is finished, and does not run in a hidden view", async () => {
    const seen = stub((req) => (req.method === "POST" ? json(job("pending"), 202) : json(job("failed", { error: "too_many_rows" }))));
    const { rerender } = render(box({ active: false }));
    prepare();
    expect(await screen.findByText(/Waiting to start/)).toBeTruthy();
    await act(() => new Promise((r) => setTimeout(r, 40)));
    expect(seen).toHaveLength(1);
    rerender(box());
    expect(await screen.findByText(/Too many results for one file/)).toBeTruthy();
    await act(() => new Promise((r) => setTimeout(r, 40)));
    expect(seen).toHaveLength(2);
    expect(screen.queryByRole("button", { name: "Download CSV" })).toBeNull();
  });

  it("a passing failure while following is asked again; a lost job is said", async () => {
    const answers = [() => json({ error: "x" }, 503), () => json(job("running")), () => json({ error: "not found" }, 404)];
    stub((req) => (req.method === "POST" ? json(job("pending"), 202) : answers.shift()!()));
    render(box());
    prepare();
    expect((await screen.findByRole("alert")).textContent).toContain("not found");
    expect(answers).toHaveLength(0);
  });

  it("refusals are explained and leave the form usable; a 401 ends the session", async () => {
    let status = 429;
    stub(() => json({ error: "x" }, status));
    const out = vi.fn();
    render(box({ onUnauthorized: out }));
    prepare();
    expect((await screen.findByRole("alert")).textContent).toContain("already preparing 3 files");
    expect((screen.getByRole("button", { name: "Prepare file" }) as HTMLButtonElement).disabled).toBe(false);
    status = 401;
    prepare();
    await waitFor(() => expect(out).toHaveBeenCalledTimes(1));
  });
});
