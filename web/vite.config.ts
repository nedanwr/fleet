import { defineConfig } from "vite"

// The build is embedded into fleet-plane with go:embed (see embed.go).
export default defineConfig({
  build: {
    // Lightning CSS 1.33.0 can't parse the tooltip's @container anchored() rule.
    cssMinify: false,
    outDir: "dist",
    emptyOutDir: true
  }
})
