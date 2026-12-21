import type { DriftTimeSeries } from "../api/client";
import { seriesLabel } from "../lib/series";

export function PointsTable({ series }: { series: DriftTimeSeries }) {
  return (
    <details>
      <summary>
        Show the {series.points.length} values of {seriesLabel(series)}
      </summary>
      <table>
        <thead>
          <tr>
            <th scope="col">Window start (UTC)</th>
            <th scope="col">Window end (UTC)</th>
            <th scope="col">Value</th>
            <th scope="col">Samples</th>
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
