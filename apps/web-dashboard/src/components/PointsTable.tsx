import type { DriftTimeSeries } from "../api/client";
import { seriesLabel } from "../lib/series";

export function PointsTable({ series }: { series: DriftTimeSeries }) {
  return (
    <details>
      <summary>
        {series.points.length} points — {seriesLabel(series)}
      </summary>
      <table>
        <thead>
          <tr>
            <th>window_start</th>
            <th>window_end</th>
            <th>value</th>
            <th>sample_count</th>
          </tr>
        </thead>
        <tbody>
          {series.points.map((p) => (
            <tr key={p.window_start}>
              <td>{p.window_start}</td>
              <td>{p.window_end}</td>
              <td>{String(p.value)}</td>
              <td>{String(p.sample_count)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </details>
  );
}
