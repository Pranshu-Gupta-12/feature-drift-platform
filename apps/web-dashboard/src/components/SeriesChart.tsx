import { useEffect, useRef, useState, type PointerEvent, type RefObject } from "react";
import type { DriftTimeSeries } from "../api/client";
import { chartGeometry, clockText, dayText, metricScale, nearestPoint, seriesLabel, type ChartGeometry, type ChartScale } from "../lib/series";

const WIDTH = 640;
const HEIGHT = 200;

/** Up to four significant digits; large or tiny values in exponent form. */
export function formatValue(v: number): string {
  if (!Number.isFinite(v)) return String(v);
  const a = Math.abs(v);
  if (a !== 0 && (a >= 10000 || a < 0.001)) return v.toExponential(2);
  return String(Number(v.toPrecision(4)));
}

/** "12-20 10:15" (UTC) from an RFC 3339 time. */
function shortTime(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toISOString().slice(5, 16).replace("T", " ");
}

/** Text of a daily chart (Task 39D): a plain name, the metric's own, an explanation. */
export interface DailyText {
  title: string;
  subtitle: string;
  help: string;
}

interface Props {
  series: DriftTimeSeries;
  /** Set for one point per day: plain names, days instead of windows, no dashes. */
  daily?: DailyText;
  /** The value axis; by default the one that suits the measure. */
  scale?: ChartScale;
  /** What the marked value is, written beside its line. */
  markName?: string;
}

/** The element's own width, so that text in a chart keeps its size. */
function useWidth(ref: RefObject<HTMLElement | null>): number {
  const [width, setWidth] = useState(WIDTH);
  useEffect(() => {
    if (!ref.current || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(([entry]) => {
      const w = Math.floor(entry?.contentRect.width ?? 0);
      if (w > 0) setWidth(w); // 0: the view is hidden
    });
    observer.observe(ref.current);
    return () => observer.disconnect();
  }, [ref]);
  return width;
}

/**
 * One SVG chart per series — a series is (feature, metric, computed_by),
 * so stream and batch measurements are never joined into one line. The
 * axes carry round values and times (UTC); pointing at the chart shows the
 * nearest value, and every value is in the table below it. All API text is
 * rendered as React text (escaped), never as HTML.
 */
export function SeriesChart({ series, daily, scale = metricScale(series.metric_type), markName }: Props) {
  const box = useRef<HTMLElement>(null);
  const [at, setAt] = useState<number | null>(null);
  const g = chartGeometry(series, useWidth(box), HEIGHT, scale);
  const label = daily ? `${daily.title}, ${daily.subtitle}` : seriesLabel(series);
  const first = series.points[0];
  const last = series.points[series.points.length - 1];
  const end = g.points[g.points.length - 1];
  const change = first && last ? last.value - first.value : 0;

  const point = (e: PointerEvent<SVGSVGElement>) => {
    const area = e.currentTarget.getBoundingClientRect();
    if (area.width > 0) setAt(nearestPoint(g.points, ((e.clientX - area.left) * g.width) / area.width));
  };

  return (
    <figure ref={box} className="series" data-testid="series">
      {daily ? (
        <figcaption>
          {daily.title}
          <span className="series-sub">{daily.subtitle}</span>
        </figcaption>
      ) : (
        <figcaption>
          {series.feature_name}
          <span className="visually-hidden"> · </span>
          <span className="series-sub">
            {series.metric_type} · {series.computed_by}
          </span>
        </figcaption>
      )}
      {last && (
        <p className="series-now">
          <b>{formatValue(last.value)}</b> latest
        </p>
      )}
      {daily && daily.help !== "" && <p className="series-help">{daily.help}</p>}
      <svg
        width={g.width}
        height={g.height}
        viewBox={`0 0 ${g.width} ${g.height}`}
        role="img"
        aria-label={label}
        onPointerMove={point}
        onPointerDown={point}
        onPointerLeave={() => setAt(null)}
      >
        <Axes g={g} />
        {g.area !== "" && <path className="series-area" d={g.area} />}
        {g.markY !== undefined && (
          <>
            <line className="series-mark" x1={g.plot.left} x2={g.plot.right} y1={g.markY} y2={g.markY} data-testid="mark" />
            {markName && (
              <text className="series-mark-name" x={g.plot.left + 6} y={g.markY - 6}>
                {markName}
              </text>
            )}
          </>
        )}
        {g.path !== "" && <path className="series-line" d={g.path} strokeDasharray={series.computed_by === "batch" && !daily ? "5 3" : undefined} data-series={label} />}
        {end && <circle className="series-last" cx={end.x} cy={end.y} r={4.5} data-series={g.points.length === 1 ? label : undefined} />}
        {at !== null && <Readout g={g} series={series} at={at} daily={daily !== undefined} />}
      </svg>
      {first && last && (
        <>
          <dl className="series-stats">
            <div>
              <dt>Change since start</dt>
              <dd>
                {change > 0 ? "+" : ""}
                {formatValue(change)}
              </dd>
            </div>
            <div>
              <dt>Highest</dt>
              <dd>{formatValue(g.maxValue)}</dd>
            </div>
            <div>
              <dt>Lowest</dt>
              <dd>{formatValue(g.minValue)}</dd>
            </div>
          </dl>
          <p className="range">
            {daily ? (
              <>
                {first.window_start.slice(0, 10)} to {last.window_start.slice(0, 10)}, {series.points.length}{" "}
                {series.points.length === 1 ? "day" : "days"} with results
              </>
            ) : (
              <>
                {shortTime(first.window_start)} to {shortTime(last.window_end)} UTC, {series.points.length}{" "}
                {series.points.length === 1 ? "window" : "windows"}, {series.computed_by === "batch" ? "batch (dashed line)" : "stream"}
              </>
            )}
          </p>
        </>
      )}
    </figure>
  );
}

function Axes({ g }: { g: ChartGeometry }) {
  const { left, right, bottom } = g.plot;
  return (
    <>
      {g.valueTicks.map((t) => (
        <g key={`v${t.at}`}>
          <line className="series-grid-line" x1={left} x2={right} y1={t.at} y2={t.at} />
          <text className="series-axis" x={left - 8} y={t.at + 4} textAnchor="end">
            {t.label}
          </text>
        </g>
      ))}
      {g.timeTicks.map((t) => (
        <text key={`t${t.at}`} className="series-axis" x={t.at} y={bottom + 18} textAnchor="middle">
          {t.label}
        </text>
      ))}
    </>
  );
}

const TIP_WIDTH = 128;
const TIP_HEIGHT = 58;

/** The value nearest to the pointer: a line, a dot and a small label. */
function Readout({ g, series, at, daily }: { g: ChartGeometry; series: DriftTimeSeries; at: number; daily: boolean }) {
  const p = series.points[at];
  const spot = g.points[at];
  if (!p || !spot) return null;
  const t = Date.parse(p.window_start);
  const right = spot.x + 12 + TIP_WIDTH <= g.width;
  const x = right ? spot.x + 12 : Math.max(0, spot.x - 12 - TIP_WIDTH);
  return (
    <g className="readout" data-testid="readout">
      <line className="readout-line" x1={spot.x} x2={spot.x} y1={g.plot.top} y2={g.plot.bottom} />
      <circle className="series-last" cx={spot.x} cy={spot.y} r={4.5} />
      <rect className="readout-box" x={x} y={g.plot.top} width={TIP_WIDTH} height={TIP_HEIGHT} rx={6} />
      <text className="readout-value" x={x + 10} y={g.plot.top + 20}>
        {formatValue(p.value)}
      </text>
      <text className="readout-text" x={x + 10} y={g.plot.top + 35}>
        {daily ? dayText(t) : `${dayText(t)}, ${clockText(t)} UTC`}
      </text>
      <text className="readout-text" x={x + 10} y={g.plot.top + 49}>
        {p.sample_count} {p.sample_count === 1 ? "sample" : "samples"}
      </text>
    </g>
  );
}
