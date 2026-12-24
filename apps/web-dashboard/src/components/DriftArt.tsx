/**
 * The picture at the top of the pages: several features that stay where they
 * were, and one that leaves its normal range and passes the limit. Drawn, not
 * a photograph (the page may load nothing from elsewhere), and decorative.
 */
export function DriftArt() {
  return (
    <svg className="art" viewBox={`0 0 ${W} ${H}`} preserveAspectRatio="none" aria-hidden="true" focusable="false">
      {COLUMNS.map((x) => (
        <line key={x} className="art-grid" x1={x} x2={x} y1={0} y2={H} />
      ))}
      <line className="art-limit" x1={0} x2={W} y1={LIMIT} y2={LIMIT} />
      {STEADY.map((d) => (
        <path key={d} className="art-steady" d={d} />
      ))}
      <path className="art-breach" d={BREACH} />
      <path className="art-trace" d={line(TRACE)} />
    </svg>
  );
}

const W = 1440;
const H = 400;
const LIMIT = 132;
const STEPS = 180;
const COLUMNS = Array.from({ length: 11 }, (_, i) => (i + 1) * 120);

type Point = { x: number; y: number };

/** The same line on every visit: waves of unrelated lengths, no random numbers. */
function trace(base: number, height: number, phase: number, drift: (t: number) => number = () => 0): Point[] {
  return Array.from({ length: STEPS + 1 }, (_, i) => {
    const wave = Math.sin(i * 0.53 + phase) + 0.6 * Math.sin(i * 1.31 + phase * 2.1) + 0.4 * Math.sin(i * 2.87 + phase * 0.7);
    return { x: (i / STEPS) * W, y: base + wave * height - drift(i / STEPS) };
  });
}

const line = (points: Point[]): string => points.map((p, i) => `${i === 0 ? "M" : "L"}${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ");

const STEADY = [line(trace(262, 5, 0.4)), line(trace(296, 7, 2.2)), line(trace(330, 4, 4.1)), line(trace(364, 6, 5.3))];
const TRACE = trace(230, 5, 1.3, (t) => (t > 0.56 ? ((t - 0.56) / 0.44) ** 1.7 * 196 : 0));
const ABOVE = TRACE.slice(TRACE.findIndex((p) => p.y < LIMIT));
const BREACH = `${line(ABOVE)} L${W},${LIMIT} L${ABOVE[0]!.x.toFixed(1)},${LIMIT} Z`;
