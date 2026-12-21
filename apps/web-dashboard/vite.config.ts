/// <reference types="vitest/config" />
import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

// Development only: the dev server proxies /v1 and the browser sign-in
// (/auth) to QUERY_SERVICE_URL — an API Gateway, or the local mock — so the
// browser makes same-origin requests, the session cookie works, and no
// service needs CORS (ADR-0004). In production the API Gateway serves both.
export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      "/v1": {
        target: process.env.QUERY_SERVICE_URL ?? "http://127.0.0.1:8080",
        changeOrigin: false,
      },
      "/auth": {
        target: process.env.QUERY_SERVICE_URL ?? "http://127.0.0.1:8080",
        changeOrigin: false,
      },
    },
  },
  test: {
    environment: "jsdom",
    globals: true,
    setupFiles: ["src/test/setup.ts"],
  },
});
