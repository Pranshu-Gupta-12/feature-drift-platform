import type { DriftTimeSeries } from "../api/client";
import { seriesLabel } from "../lib/series";
import { fullText } from "../lib/time";

export function PointsTable({ series }: { series: DriftTimeSeries }) {
  return (
    <details>
      <summary>
        View data<span className="visually-hidden"> of {seriesLabel(series)}</span>
      </summary>
      <table>
        <thead>
          <tr>
            <th scope="col">Start (IST)</th>
            <th scope="col">End (IST)</th>
            <th scope="col">Value</th>
            <th scope="col">Samples</th>
          </tr>
        </thead>
        <tbody>
          {series.points.map((p) => (
            <tr key={p.window_start}>
              <td>{fullText(p.window_start)}</td>
              <td>{fullText(p.window_end)}</td>
              <td>{String(p.value)}</td>
              <td>{String(p.sample_count)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </details>
  );
}
