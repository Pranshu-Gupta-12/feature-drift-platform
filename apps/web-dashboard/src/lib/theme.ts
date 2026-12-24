// Light or dark pages. Light until the visitor presses the button. The choice
// is the one thing the dashboard keeps in the browser: the word "dark" or
// "light" (src/test/source-guards.test.ts allows it in this file only).

export type Theme = "light" | "dark";

const KEY = "theme";

export function savedTheme(): Theme {
  try {
    return window.localStorage.getItem(KEY) === "dark" ? "dark" : "light";
  } catch {
    return "light"; // storage is blocked: nothing to remember
  }
}

/** styles.css has the colours of each. */
export function showTheme(theme: Theme): void {
  document.documentElement.dataset.theme = theme;
}

export function chooseTheme(theme: Theme): void {
  showTheme(theme);
  try {
    window.localStorage.setItem(KEY, theme);
  } catch {
    // Shown now, forgotten on the next visit.
  }
}
