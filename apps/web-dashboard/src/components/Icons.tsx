// Stroke icons drawn for this dashboard (24×24 grid). Decorative: the text
// beside them, or the button's label, carries the meaning.

export type IconName = "models" | "drift" | "accuracy" | "jobs" | "alerts" | "sidebar";

const PATHS: Record<IconName, string[]> = {
  // a box: something you add
  models: ["M12 3l8 4.5v9L12 21l-8-4.5v-9z", "M4 7.5l8 4.5 8-4.5", "M12 12v9"],
  // a trace leaving its baseline
  drift: ["M3 17h4l3-4 3 2 4-7 4 2", "M3 21h18"],
  // a target
  accuracy: ["M12 3a9 9 0 1 0 0 18a9 9 0 0 0 0-18", "M12 8a4 4 0 1 0 0 8a4 4 0 0 0 0-8", "M12 12h.01"],
  // a loop: recompute
  jobs: ["M20 11a8 8 0 0 0-14.6-4.5", "M4 4v3.5h3.5", "M4 13a8 8 0 0 0 14.6 4.5", "M20 20v-3.5h-3.5"],
  // a bell
  alerts: ["M6 16V11a6 6 0 0 1 12 0v5l1.5 2h-15z", "M10 20.5a2 2 0 0 0 4 0"],
  // a panel with its side column
  sidebar: ["M4 5h16v14H4z", "M9 5v14"],
};

export function Icon({ name }: { name: IconName }) {
  return (
    <svg className="icon" viewBox="0 0 24 24" aria-hidden="true" focusable="false">
      {PATHS[name].map((d) => (
        <path key={d} d={d} />
      ))}
    </svg>
  );
}
