import type { DriftTimeSeries } from "../api/client";
import { chartGeometry, seriesLabel } from "../lib/series";

/**
 * One SVG chart per series — a series is (feature, metric, computed_by),
 * so stream and batch measurements are never joined into one line. All
 * API text is rendered as React text (escaped), never as HTML.
 */
export function SeriesChart({ series }: { series: DriftTimeSeries }) {
  const g = chartGeometry(series);
  const label = seriesLabel(series);
  const first = series.points[0];
  const last = series.points[series.points.length - 1];
  return (
    <figure className={`series series-${series.computed_by}`} data-testid="series">
      <figcaption>{label}</figcaption>
      <svg width={g.width} height={g.height} viewBox={`0 0 ${g.width} ${g.height}`} role="img" aria-label={label}>
        <title>{label}</title>
        {g.path !== "" && (
          <path
            d={g.path}
            fill="none"
            stroke="currentColor"
            strokeWidth={1.5}
            strokeDasharray={series.computed_by === "batch" ? "4 3" : undefined}
            data-series={label}
          />
        )}
        {g.points.length === 1 && <circle cx={g.points[0]!.x} cy={g.points[0]!.y} r={3} fill="currentColor" data-series={label} />}
        <text x={4} y={12} fontSize={10}>
          {String(g.maxValue)}
        </text>
        <text x={4} y={g.height - 2} fontSize={10}>
          {String(g.minValue)}
        </text>
      </svg>
      {first && last && (
        <p className="range">
          {first.window_start} — {last.window_end}
        </p>
      )}
    </figure>
  );
}
