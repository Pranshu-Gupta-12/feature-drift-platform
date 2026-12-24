import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { savedTheme, showTheme } from "./lib/theme";
import "./styles.css";

showTheme(savedTheme());

const root = document.getElementById("root");
if (root) {
  createRoot(root).render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}
