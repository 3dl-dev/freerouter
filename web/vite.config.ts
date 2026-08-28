import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// freerouter web shell — a STATIC SPA. It builds to plain files served from
// storage/CDN (serverless-hosting.md §5.8); it is deliberately decoupled from the
// streaming gateway (no co-located server session). The dev/preview server proxies
// /api and /health to the local gateway so the shell can talk to it in dev.
const GATEWAY = process.env.FREEROUTER_GATEWAY ?? "http://127.0.0.1:8080";

export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      "/api": { target: GATEWAY, changeOrigin: true },
      "/health": { target: GATEWAY, changeOrigin: true },
    },
  },
  build: {
    outDir: "dist",
    sourcemap: false,
  },
});
