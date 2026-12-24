import { fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { describe, expect, it, vi } from "vitest";
import { MultiSelect } from "./MultiSelect";

const FRUIT = ["apple", "banana", "cherry"] as const;
type Fruit = (typeof FRUIT)[number];

function Field({ onChange, disabled }: { onChange?: (v: Fruit[]) => void; disabled?: boolean }) {
  const [value, setValue] = useState<Fruit[]>([]);
  return (
    <>
      <MultiSelect<Fruit>
        label="Fruit"
        all="All fruit"
        choices={FRUIT.map((f) => ({ value: f, label: f, hint: f === "apple" ? "red or green" : undefined }))}
        value={value}
        disabled={disabled}
        onChange={(v) => {
          setValue(v);
          onChange?.(v);
        }}
      />
      <button type="button">elsewhere</button>
    </>
  );
}

const button = () => screen.getByRole("button", { name: /^Fruit/ });
const box = (name: string) => screen.getByRole("checkbox", { name }) as HTMLInputElement;

describe("MultiSelect", () => {
  it("nothing chosen means all; the button says what is chosen", () => {
    const onChange = vi.fn();
    render(<Field onChange={onChange} />);
    expect(button().textContent).toBe("All fruit");
    expect(button().getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(button());
    expect(button().getAttribute("aria-expanded")).toBe("true");
    expect(box("All fruit").checked).toBe(true);
    expect(box("apple").getAttribute("aria-describedby")).toBeTruthy();
    fireEvent.click(box("cherry"));
    fireEvent.click(box("apple"));
    // in the order of the list, not of the clicks; the menu stays open
    expect(onChange).toHaveBeenLastCalledWith(["apple", "cherry"]);
    expect(button().textContent).toBe("apple, cherry");
    expect(box("All fruit").checked).toBe(false);
    fireEvent.click(box("cherry"));
    expect(button().textContent).toBe("apple");
  });

  it("choosing everything is the same as all, and All clears the choice", () => {
    const onChange = vi.fn();
    render(<Field onChange={onChange} />);
    fireEvent.click(button());
    for (const f of FRUIT) fireEvent.click(box(f));
    expect(onChange).toHaveBeenLastCalledWith([]);
    expect(box("All fruit").checked).toBe(true);
    fireEvent.click(box("banana"));
    fireEvent.click(box("All fruit"));
    expect(onChange).toHaveBeenLastCalledWith([]);
  });

  it("Escape closes it and returns to the button; so do a click elsewhere and tabbing out", () => {
    render(<Field />);
    fireEvent.click(button());
    box("apple").focus();
    fireEvent.keyDown(box("apple"), { key: "Escape" });
    expect(screen.queryByRole("checkbox")).toBeNull();
    expect(document.activeElement).toBe(button());
    fireEvent.click(button());
    fireEvent.pointerDown(document.body);
    expect(screen.queryByRole("checkbox")).toBeNull();
    fireEvent.click(button());
    fireEvent.blur(box("cherry"), { relatedTarget: screen.getByRole("button", { name: "elsewhere" }) });
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it("the arrow keys open it and move through the choices", () => {
    render(<Field />);
    button().focus();
    fireEvent.keyDown(button(), { key: "ArrowDown" });
    fireEvent.keyDown(button(), { key: "ArrowDown" });
    expect(document.activeElement).toBe(box("All fruit"));
    fireEvent.keyDown(box("All fruit"), { key: "ArrowUp" });
    expect(document.activeElement).toBe(box("cherry"));
    fireEvent.keyDown(box("cherry"), { key: "ArrowDown" });
    expect(document.activeElement).toBe(box("All fruit"));
  });

  it("disabled: does not open", () => {
    render(<Field disabled />);
    fireEvent.click(button());
    expect(screen.queryByRole("checkbox")).toBeNull();
  });
});
