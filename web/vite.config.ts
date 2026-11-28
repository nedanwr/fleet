import { defineConfig } from "vite"

// The build is embedded into fleet-plane with go:embed (see embed.go).
export default defineConfig({
  build: {
    outDir: "dist",
    emptyOutDir: true
  }
})
