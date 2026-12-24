import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { savedTheme, showTheme } from "../lib/theme";
import { ThemeButton } from "./ThemeButton";

const shown = () => document.documentElement.dataset.theme;

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  window.localStorage.clear();
  delete document.documentElement.dataset.theme;
});

describe("dark mode", () => {
  it("is off until the button is pressed, remembered after it, and off again", () => {
    expect(savedTheme()).toBe("light");
    render(<ThemeButton />);
    fireEvent.click(screen.getByRole("button", { name: "Dark mode" }));
    expect(shown()).toBe("dark");
    expect(savedTheme()).toBe("dark"); // what the next visit starts with
    cleanup();
    render(<ThemeButton />);
    fireEvent.click(screen.getByRole("button", { name: "Light mode" }));
    expect(shown()).toBe("light");
    expect(savedTheme()).toBe("light");
  });

  it("keeps one word and nothing else in the browser", () => {
    render(<ThemeButton />);
    fireEvent.click(screen.getByRole("button", { name: "Dark mode" }));
    expect({ ...window.localStorage }).toEqual({ theme: "dark" });
  });

  it("works without storage, and ignores an unknown word", () => {
    window.localStorage.setItem("theme", "<b>");
    expect(savedTheme()).toBe("light");
    const blocked = () => {
      throw new DOMException("blocked");
    };
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(blocked);
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(blocked);
    showTheme(savedTheme());
    render(<ThemeButton />);
    fireEvent.click(screen.getByRole("button", { name: "Dark mode" }));
    expect(shown()).toBe("dark");
    expect(screen.getByRole("button", { name: "Light mode" })).toBeTruthy();
  });
});
