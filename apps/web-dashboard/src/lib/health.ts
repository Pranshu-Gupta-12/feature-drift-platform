// The operator's Health view (Task 42, ADR-0040): the answer of the gateway's
// /auth/operator/health, which is not part of the /v1 contract, checked here.
import type { DriftTimeSeries } from "../api/client";
import type { ChartScale } from "./series";

export interface Health {
  checked_at: string;
  warnings: { text: string; since: string }[];
  /** Empty when the message queue does not answer. */
  programs: { name: string; running: boolean; waiting: number }[];
  points: { at: string; received: number; delay_seconds: number }[];
  late_after_seconds: number;
}

type Kind = "string" | "number" | "boolean";

function fits(value: unknown, fields: Record<string, Kind>): boolean {
  if (typeof value !== "object" || value === null) return false;
  const v = value as Record<string, unknown>;
  return Object.entries(fields).every(([name, kind]) => typeof v[name] === kind);
}

/** null when the answer is not what the page can show. */
export function parseHealth(body: unknown): Health | null {
  if (!fits(body, { checked_at: "string", late_after_seconds: "number" })) return null;
  const b = body as Record<string, unknown>;
  const list = (name: string, fields: Record<string, Kind>) => Array.isArray(b[name]) && b[name].every((x) => fits(x, fields));
  return list("warnings", { text: "string", since: "string" }) &&
    list("programs", { name: "string", running: "boolean", waiting: "number" }) &&
    list("points", { at: "string", received: "number", delay_seconds: "number" })
    ? (body as Health)
    : null;
}

/** A program that stopped a moment ago is no warning yet, but not "all is well" either. */
export const allWell = (h: Health): boolean => h.warnings.length === 0 && h.programs.length > 0 && h.programs.every((p) => p.running);

const FIVE_MINUTES = 5 * 60_000;

function graph(h: Health, name: string, value: (p: Health["points"][number]) => number): DriftTimeSeries {
  return {
    model_version_id: "",
    feature_name: name,
    metric_type: "",
    computed_by: "stream",
    points: h.points.map((p) => ({ window_start: p.at, window_end: new Date(Date.parse(p.at) + FIVE_MINUTES).toISOString(), value: value(p), sample_count: 0 })),
  };
}

export interface Graph {
  series: DriftTimeSeries;
  subtitle: string;
  scale: ChartScale;
  markName?: string;
}

/** Does data arrive, and are the results on time? */
export function healthGraphs(h: Health): Graph[] {
  const limit = h.late_after_seconds / 60;
  return [
    { series: graph(h, "Predictions received", (p) => p.received), subtitle: "every 5 minutes", scale: { fromZero: true, reach: 20 } },
    {
      series: graph(h, "Drift delay", (p) => Math.round(p.delay_seconds / 6) / 10),
      subtitle: "in minutes",
      scale: { fromZero: true, reach: limit * 1.2, mark: limit },
      markName: "Limit",
    },
  ];
}
