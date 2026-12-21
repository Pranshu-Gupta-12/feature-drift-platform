import { describe, expect, it, vi } from "vitest";
import { apiBaseUrl, fetchDrift } from "./client";

const MODEL = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const VERSION = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1";

function stubFetch(status: number, body: unknown, contentType = "application/json") {
  const fn = vi.fn(async (_req: Request) =>
    new Response(typeof body === "string" ? body : JSON.stringify(body), {
      status,
      headers: { "Content-Type": contentType },
    }),
  );
  vi.stubGlobal("fetch", fn);
  return fn;
}

describe("generated client wiring", () => {
  it("W-16: calls /v1 on the page origin with exactly one Bearer credential", async () => {
    const fn = stubFetch(200, []);
    await fetchDrift({ id: MODEL, version_id: VERSION }, { window: "24h" }, "tok-123");
    expect(fn).toHaveBeenCalledTimes(1);
    const req = fn.mock.calls[0]![0];
    const url = new URL(req.url);
    expect(url.origin).toBe(window.location.origin);
    expect(url.pathname).toBe(`/v1/models/${MODEL}/versions/${VERSION}/drift`);
    expect(url.search).toBe("?window=24h");
    expect(req.method).toBe("GET");
    expect(req.headers.get("Authorization")).toBe("Bearer tok-123");
    expect(req.headers.has("X-Api-Key")).toBe(false);
    expect(req.url).not.toContain("example.invalid");
    expect(req.url).not.toContain("tok-123");
    expect(apiBaseUrl()).toBe(`${window.location.origin}/v1`);
  });

  it("L-7: without a token (production) no Authorization header is sent: the session cookie is the credential", async () => {
    const fn = stubFetch(200, []);
    await fetchDrift({ id: MODEL, version_id: VERSION }, { window: "24h" }, "");
    const req = fn.mock.calls[0]![0];
    expect(req.headers.has("Authorization")).toBe(false);
    expect(req.headers.has("X-Api-Key")).toBe(false);
    expect(req.credentials).toBe("same-origin");
    expect(new URL(req.url).origin).toBe(window.location.origin);
  });

  it("W-3: repeated, percent-encoded query parameters", async () => {
    const fn = stubFetch(200, []);
    await fetchDrift(
      { id: MODEL, version_id: VERSION },
      { window: "7d", feature_name: ["a+b", "a&b", "é", "%", ";", "x y"], metric_type: ["psi", "ks"] },
      "t",
    );
    const url = new URL(fn.mock.calls[0]![0].url);
    // Round-trip: what a server's query parser sees is exactly what was asked.
    expect(url.searchParams.getAll("feature_name")).toEqual(["a+b", "a&b", "é", "%", ";", "x y"]);
    expect(url.searchParams.getAll("metric_type")).toEqual(["psi", "ks"]);
    expect(url.searchParams.getAll("window")).toEqual(["7d"]);
    expect(url.search).not.toMatch(/[;&]b/); // raw delimiters inside values are encoded
    expect(url.search).toContain("a%2Bb");
  });

  it("returns series on 200", async () => {
    stubFetch(200, [{ model_version_id: VERSION, feature_name: "f", metric_type: "psi", computed_by: "stream", points: [] }]);
    const r = await fetchDrift({ id: MODEL, version_id: VERSION }, {}, "t");
    expect(r.kind).toBe("ok");
  });

  it.each([
    [400, { errors: [{ field: "window", message: "must be 1h-168h or 1d-7d and appear at most once" }] }, ["window: must be 1h-168h or 1d-7d and appear at most once"]],
    [403, { error: "forbidden" }, ["forbidden"]],
    [404, { error: "model version not found" }, ["model version not found"]],
    [500, { error: "internal error" }, ["internal error"]],
  ])("maps %i errors", async (status, body, messages) => {
    stubFetch(status, body);
    const r = await fetchDrift({ id: MODEL, version_id: VERSION }, {}, "t");
    expect(r).toEqual({ kind: "error", status, messages });
  });

  it("maps a text/plain 401", async () => {
    stubFetch(401, "unauthorized\n", "text/plain; charset=utf-8");
    expect(await fetchDrift({ id: MODEL, version_id: VERSION }, {}, "t")).toEqual({ kind: "error", status: 401, messages: [] });
  });

  it("reports network failures", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => {
      throw new TypeError("network down");
    }));
    expect(await fetchDrift({ id: MODEL, version_id: VERSION }, {}, "t")).toEqual({ kind: "network" });
  });
});
