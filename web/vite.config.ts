import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Production assets land in internal/console/dist and are embedded into the
// Go binary with go:embed. Everything is same-origin: no CDNs, web fonts or
// inline scripts, so the console loads offline under a strict CSP.
export default defineConfig({
  plugins: [react()],
  base: "/",
  build: {
    outDir: "../internal/console/dist",
    emptyOutDir: true,
    assetsDir: "assets",
    sourcemap: false,
    // Keep every asset a real file so the CSP needs no data: script/style.
    assetsInlineLimit: 0,
    modulePreload: { polyfill: false },
    target: "es2022",
  },
  server: {
    // `npm run dev` proxies the API to a locally running controller.
    proxy: {
      "/api": "http://127.0.0.1:7400",
      "/healthz": "http://127.0.0.1:7400",
    },
  },
  test: {
    environment: "node",
    include: ["src/**/*.test.ts"],
  },
});
