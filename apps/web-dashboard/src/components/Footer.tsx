import type { ReactNode } from "react";

/** The end of every page. */
export function Footer({ children }: { children: ReactNode }) {
  return (
    <footer className="footer">
      <div className="footer-row">
        <span className="wordmark">Feature Drift</span>
        <span>{children}</span>
      </div>
    </footer>
  );
}
