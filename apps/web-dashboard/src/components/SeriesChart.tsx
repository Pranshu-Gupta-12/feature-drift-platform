import type { DriftTimeSeries } from "../api/client";
import { chartGeometry, seriesLabel } from "../lib/series";

const W = 640;
const H = 180;
const PAD = 8;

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

/**
 * One SVG chart per series — a series is (feature, metric, computed_by),
 * so stream and batch measurements are never joined into one line. Drawn
 * like a recorder trace: the dotted line is where the series started, the
 * shaded area is everything under the trace. All API text is rendered as
 * React text (escaped), never as HTML.
 */
export function SeriesChart({ series, colour = 0 }: { series: DriftTimeSeries; colour?: number }) {
  const g = chartGeometry(series, W, H);
  const label = seriesLabel(series);
  const first = series.points[0];
  const last = series.points[series.points.length - 1];
  const start = g.points[0];
  const end = g.points[g.points.length - 1];
  const area = g.path !== "" && start && end ? `${g.path} L${end.x},${H - PAD} L${start.x},${H - PAD} Z` : "";
  const change = first && last ? last.value - first.value : 0;
  return (
    <figure className={`series series-${series.computed_by} series--c${colour % 4}`} data-testid="series">
      <figcaption>{label}</figcaption>
      <svg width={g.width} height={g.height} viewBox={`0 0 ${g.width} ${g.height}`} role="img" aria-label={label}>
        <title>{label}</title>
        {[PAD, H / 2, H - PAD].map((y) => (
          <line key={y} className="series-grid-line" x1={0} x2={W} y1={y} y2={y} />
        ))}
        {area !== "" && <path className="series-area" d={area} />}
        {start && g.points.length > 1 && <line className="series-baseline" x1={0} x2={W} y1={start.y} y2={start.y} />}
        {g.path !== "" && (
          <path
            d={g.path}
            fill="none"
            stroke="currentColor"
            strokeWidth={2}
            strokeLinejoin="round"
            strokeDasharray={series.computed_by === "batch" ? "5 3" : undefined}
            data-series={label}
          />
        )}
        {g.points.length === 1 && <circle cx={g.points[0]!.x} cy={g.points[0]!.y} r={3} fill="currentColor" data-series={label} />}
        {end && g.points.length > 1 && <circle className="series-last" cx={end.x} cy={end.y} r={3.5} />}
      </svg>
      {first && last && (
        <>
          <dl className="series-stats">
            <div>
              <dt>Latest</dt>
              <dd>
                <b>{formatValue(last.value)}</b>
              </dd>
            </div>
            <div>
              <dt>Change since start</dt>
              <dd>
                <b>
                  {change > 0 ? "+" : ""}
                  {formatValue(change)}
                </b>
              </dd>
            </div>
            <div>
              <dt>Peak</dt>
              <dd>
                <b>{formatValue(g.maxValue)}</b>
              </dd>
            </div>
            <div>
              <dt>Low</dt>
              <dd>
                <b>{formatValue(g.minValue)}</b>
              </dd>
            </div>
          </dl>
          <p className="range">
            {shortTime(first.window_start)} to {shortTime(last.window_end)} UTC, {series.points.length}{" "}
            {series.points.length === 1 ? "window" : "windows"}, {series.computed_by === "batch" ? "batch (dashed line)" : "stream"}
          </p>
        </>
      )}
    </figure>
  );
}
