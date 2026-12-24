import { useEffect, useId, useRef, useState, type FocusEvent, type KeyboardEvent } from "react";

export interface Choice<T extends string> {
  value: T;
  label: string;
  /** A few words of explanation under the label. */
  hint?: string;
}

interface Props<T extends string> {
  label: string;
  /** What choosing nothing means, such as "All features". */
  all: string;
  choices: readonly Choice<T>[];
  /** The chosen values; empty means all. */
  value: readonly T[];
  disabled?: boolean;
  onChange: (value: T[]) => void;
}

/**
 * A drop-down in which several choices can be ticked. It stays open while
 * choosing; Escape, a click elsewhere or tabbing out closes it. Ticking
 * every choice is the same as "all". The keyboard reaches the choices like
 * any other checkboxes, and with the arrow keys.
 */
export function MultiSelect<T extends string>({ label, all, choices, value, disabled = false, onChange }: Props<T>) {
  const id = useId();
  const root = useRef<HTMLDivElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  const [wanted, setOpen] = useState(false);
  const open = wanted && !disabled;

  useEffect(() => {
    if (!open) return;
    const outside = (e: Event) => {
      if (!root.current?.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", outside);
    return () => document.removeEventListener("pointerdown", outside);
  }, [open]);

  const chosen = choices.filter((c) => value.includes(c.value));
  const text = chosen.length === 0 ? all : chosen.length <= 2 ? chosen.map((c) => c.label).join(", ") : `${chosen.length} of ${choices.length} selected`;

  const toggle = (v: T) => {
    const next = choices.map((c) => c.value).filter((c) => value.includes(c) !== (c === v));
    onChange(next.length === choices.length ? [] : next);
  };

  const keys = (e: KeyboardEvent) => {
    if (e.key === "Escape" && open) {
      setOpen(false);
      button.current?.focus();
      return;
    }
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
    e.preventDefault();
    if (!open) {
      setOpen(true);
      return;
    }
    const boxes = Array.from(root.current?.querySelectorAll("input") ?? []);
    const at = boxes.findIndex((b) => b === document.activeElement);
    const next = e.key === "ArrowDown" ? at + 1 : at < 0 ? -1 : at - 1;
    boxes[(next + boxes.length) % boxes.length]?.focus();
  };

  const leave = (e: FocusEvent) => {
    if (e.relatedTarget && !e.currentTarget.contains(e.relatedTarget as Node)) setOpen(false);
  };

  return (
    <div className="multi" ref={root} onKeyDown={keys} onBlur={leave}>
      <span className="multi-label" id={`${id}-label`}>
        {label}
      </span>
      <button
        type="button"
        ref={button}
        className="multi-button"
        disabled={disabled}
        aria-expanded={open}
        aria-controls={open ? `${id}-menu` : undefined}
        aria-labelledby={`${id}-label ${id}-text`}
        onClick={() => setOpen(!open)}
      >
        <span id={`${id}-text`}>{text}</span>
      </button>
      {open && (
        <div className="multi-menu" id={`${id}-menu`} role="group" aria-labelledby={`${id}-label`}>
          <label className="multi-choice multi-choice--all">
            <input type="checkbox" checked={chosen.length === 0} onChange={() => onChange([])} />
            {all}
          </label>
          {choices.map((c, i) => (
            <label key={c.value} className="multi-choice">
              <input
                type="checkbox"
                checked={value.includes(c.value)}
                aria-label={c.label}
                aria-describedby={c.hint ? `${id}-hint-${i}` : undefined}
                onChange={() => toggle(c.value)}
              />
              <span>
                {c.label}
                {c.hint && (
                  <small id={`${id}-hint-${i}`} className="multi-hint">
                    {c.hint}
                  </small>
                )}
              </span>
            </label>
          ))}
        </div>
      )}
    </div>
  );
}
