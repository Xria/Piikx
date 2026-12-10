import react from "@vitejs/plugin-react";
import { defineConfig, type Plugin } from "vite";

// Open pages compare this file, served beside index.html, with their own build
// to offer a refresh once the Site serves another Web build.
function buildIdentity(): Plugin {
  let identity = "";
  return {
    name: "piik-build-identity",
    apply: "build",
    configResolved(config) {
      identity = `${JSON.stringify({
        version: config.env.VITE_PIIK_VERSION || "development",
        revision: config.env.VITE_PIIK_REVISION ?? "",
      })}\n`;
    },
    generateBundle() {
      this.emitFile({ type: "asset", fileName: "piik-build.json", source: identity });
    },
  };
}

// The Go server owns /api, /healthz and /signal; everything else (including
// /r/<roomId> invitation paths) is the SPA that Vite already serves. Keeping the
// Browser origin on 8787 leaves PUBLIC_BASE_URL, ALLOWED_ORIGINS, the README and
// the LAN-phone instructions unchanged; the Go dev server moves to 8788.
const server = "http://127.0.0.1:8788";

export default defineConfig({
  plugins: [react(), buildIdentity()],
  // Relative asset URLs resolve through index.html's <base>, which the server
  // points at PUBLIC_BASE_URL's path.
  base: "./",
  // Local build output includes Browser profiles, not application entries.
  optimizeDeps: { entries: ["index.html", "site/**/*.html"] },
  build: {
    outDir: "internal/server/webassets/dist",
    emptyOutDir: false,
  },
  server: {
    // host: true keeps the documented LAN-phone workflow reachable.
    host: true,
    port: 8787,
    strictPort: true,
    // Packaging and the embedded Go bundle are outputs, not live UI sources.
    watch: { ignored: ["**/build/**", "**/internal/server/webassets/dist/**"] },
    proxy: {
      "/api": { target: server },
      "/healthz": { target: server },
      "/signal": { target: server, ws: true },
    },
  },
});
