import { useState } from "react";
import { chooseTheme, savedTheme, type Theme } from "../lib/theme";
import { Moon, Sun } from "./Icons";

/** Switches between light and dark; names what a press leads to. */
export function ThemeButton() {
  const [theme, setTheme] = useState<Theme>(savedTheme);
  const next: Theme = theme === "dark" ? "light" : "dark";
  const words = next === "dark" ? "Dark mode" : "Light mode";
  return (
    <button
      type="button"
      className="text-button theme-button"
      title={words}
      onClick={() => {
        chooseTheme(next);
        setTheme(next);
      }}
    >
      {next === "dark" ? <Moon /> : <Sun />}
      <span>{words}</span>
    </button>
  );
}
