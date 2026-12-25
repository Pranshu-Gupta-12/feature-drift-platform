import { useEffect, useState } from "react";
import { fetchHealth } from "../api/session";
import { allWell, healthGraphs, type Health } from "../lib/health";
import { clockText, shortText } from "../lib/time";
import { SeriesChart } from "./SeriesChart";

const POLL_MS = 30_000;

/**
 * The Health view (Task 42, ADR-0040), for the operator of the platform only:
 * what is wrong now, two graphs of the last 24 hours and the background
 * programs. It asks again while it is shown.
 */
export function HealthView({ active, onUnauthorized }: { active: boolean; onUnauthorized?: () => void }) {
  const [health, setHealth] = useState<Health | null>(null);
  const [silent, setSilent] = useState(false);

  useEffect(() => {
    if (!active) return;
    let live = true;
    let timer: ReturnType<typeof setTimeout>;
    const check = async () => {
      const r = document.visibilityState === "hidden" ? null : await fetchHealth();
      if (!live) return;
      if (r?.kind === "signed-out") {
        onUnauthorized?.();
        return;
      }
      if (r) setSilent(r.kind !== "ok");
      if (r?.kind === "ok") setHealth(r.health);
      timer = setTimeout(() => void check(), POLL_MS);
    };
    void check();
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [active, onUnauthorized]);

  return (
    <div className="health">
      <State health={health} silent={silent} />
      {health && (
        <>
          <p className="note">Checked at {clockText(Date.parse(health.checked_at))}.</p>
          {health.points.length === 0 ? <p className="note">The graphs begin 5 minutes after the start.</p> : <Graphs health={health} />}
          {health.programs.length > 0 && <Programs programs={health.programs} />}
        </>
      )}
    </div>
  );
}

function State({ health, silent }: { health: Health | null; silent: boolean }) {
  if (silent) {
    return (
      <div className="status error" role="alert">
        <p>The health check does not answer. Trying again.</p>
      </div>
    );
  }
  if (!health) return <p className="note">Loading…</p>;
  if (health.warnings.length > 0) {
    return (
      <div className="status error" role="alert">
        <ul>
          {health.warnings.map((w) => (
            <li key={w.text}>
              <b>{w.text}</b> <span className="health-since">Since {shortText(w.since)}.</span>
            </li>
          ))}
        </ul>
      </div>
    );
  }
  const well = allWell(health);
  return (
    <div className={well ? "status health-well" : "status warn"} role="status">
      <p>{well ? "Everything is working." : "Something has changed. Checking again."}</p>
    </div>
  );
}

function Graphs({ health }: { health: Health }) {
  return (
    <div className="series-grid">
      {healthGraphs(health).map((g) => (
        <div key={g.series.feature_name} className="series-block">
          <SeriesChart series={g.series} daily={{ title: g.series.feature_name, subtitle: g.subtitle, help: "", clock: true }} scale={g.scale} markName={g.markName} />
        </div>
      ))}
    </div>
  );
}

function Programs({ programs }: { programs: Health["programs"] }) {
  return (
    <section className="card health-programs" aria-labelledby="programs-heading">
      <h3 id="programs-heading">Background programs</h3>
      <table>
        <thead>
          <tr>
            <th scope="col">Program</th>
            <th scope="col">Status</th>
            <th scope="col" className="number">
              Work waiting
            </th>
          </tr>
        </thead>
        <tbody>
          {programs.map((p) => (
            <tr key={p.name} className={p.running ? "job--completed" : "job--failed"}>
              <td>{p.name}</td>
              <td>
                <span className="job-status">{p.running ? "Running" : "Stopped"}</span>
              </td>
              <td className="number">{p.waiting.toLocaleString("en-IN")}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  );
}
