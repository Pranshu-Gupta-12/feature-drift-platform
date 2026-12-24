import type { KeyboardEvent } from "react";
import { Icon } from "./Icons";

export type View = "models" | "drift" | "accuracy" | "reprocess" | "alerts";

const TABS: { value: View; label: string }[] = [
  { value: "models", label: "Models" },
  { value: "drift", label: "Drift" },
  { value: "accuracy", label: "Accuracy" },
  { value: "reprocess", label: "Reprocess jobs" },
  { value: "alerts", label: "Alerts" },
];

export const tabId = (v: View) => `tab-${v}`;
export const panelId = (v: View) => `panel-${v}`;

/**
 * The views of the page (Task 32; Accuracy: Task 39D; Models: Task 39E): WAI-ARIA tabs. The selected tab lives
 * in React state only (no router, no history: the source guards forbid
 * them), so a reload returns to Drift.
 */
export function ViewTabs({ value, onChange }: { value: View; onChange: (v: View) => void }) {
  const move = (e: KeyboardEvent<HTMLButtonElement>) => {
    const forward = e.key === "ArrowRight" || e.key === "ArrowDown";
    if (!forward && e.key !== "ArrowLeft" && e.key !== "ArrowUp") return;
    e.preventDefault();
    const i = TABS.findIndex((t) => t.value === value);
    const next = TABS[(i + (forward ? 1 : TABS.length - 1)) % TABS.length]!;
    onChange(next.value);
    document.getElementById(tabId(next.value))?.focus();
  };
  return (
    <div role="tablist" aria-label="Views" aria-orientation="vertical" className="tabs">
      {TABS.map((t) => (
        <button
          key={t.value}
          type="button"
          role="tab"
          id={tabId(t.value)}
          aria-selected={t.value === value}
          aria-controls={panelId(t.value)}
          tabIndex={t.value === value ? 0 : -1}
          className={t.value === value ? "tab tab--active" : "tab"}
          onClick={() => onChange(t.value)}
          onKeyDown={move}
        >
          <Icon name={t.value === "reprocess" ? "jobs" : t.value} />
          <span className="tab-label">{t.label}</span>
        </button>
      ))}
    </div>
  );
}
