import type { KeyboardEvent } from "react";

export type View = "models" | "drift" | "accuracy" | "repair" | "reprocess" | "alerts" | "settings" | "health";

const TABS: { value: View; label: string }[] = [
  { value: "models", label: "Models" },
  { value: "drift", label: "Drift" },
  { value: "accuracy", label: "Accuracy" },
  { value: "repair", label: "Repair" },
  { value: "reprocess", label: "Reprocess jobs" },
  { value: "alerts", label: "Alerts" },
  { value: "settings", label: "Settings" },
  { value: "health", label: "Health" },
];

export const tabId = (v: View) => `tab-${v}`;
export const panelId = (v: View) => `panel-${v}`;

/**
 * The views of the page (Task 32; Accuracy: Task 39D; Models: Task 39E; Repair: Task 43; Settings, for the roles
 * that may read it: Task 45; Health, for the operator: Task 42): WAI-ARIA tabs. The selected tab lives
 * in React state only (no router, no history: the source guards forbid
 * them), so a reload returns to Drift.
 */
export function ViewTabs({ value, settings, health, onChange }: { value: View; settings: boolean; health: boolean; onChange: (v: View) => void }) {
  const tabs = TABS.filter((t) => (t.value !== "settings" || settings) && (t.value !== "health" || health));
  const move = (e: KeyboardEvent<HTMLButtonElement>) => {
    const forward = e.key === "ArrowRight" || e.key === "ArrowDown";
    if (!forward && e.key !== "ArrowLeft" && e.key !== "ArrowUp") return;
    e.preventDefault();
    const i = tabs.findIndex((t) => t.value === value);
    const next = tabs[(i + (forward ? 1 : tabs.length - 1)) % tabs.length]!;
    onChange(next.value);
    document.getElementById(tabId(next.value))?.focus();
  };
  return (
    <div role="tablist" aria-label="Views" aria-orientation="horizontal" className="tabs">
      {tabs.map((t) => (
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
          {t.label}
        </button>
      ))}
    </div>
  );
}
