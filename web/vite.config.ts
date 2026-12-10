import { defineConfig } from "vite";
import preact from "@preact/preset-vite";

// The build output is vendored into internal/webui/dist so `go build` embeds
// the real client even without a Node toolchain (see ADR-000). The dev proxy
// points at the local server binary.
export default defineConfig({
  plugins: [preact()],
  build: {
    outDir: "../internal/webui/dist",
    emptyOutDir: true,
  },
  server: {
    proxy: {
      "/ws": { target: "ws://localhost:8080", ws: true },
      "/healthz": "http://localhost:8080",
      "/stats": "http://localhost:8080",
    },
  },
});
