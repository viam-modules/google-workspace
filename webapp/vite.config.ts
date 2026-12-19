import { defineConfig } from "vite";

// The build goes to dist/, which the Go component embeds and the Viam
// application serves: the Google accounts page. Relative
// asset paths work in both places (the Viam app serves under /machine/<id>/).
export default defineConfig({
  base: "./",
  build: {
    outDir: "dist",
    emptyOutDir: true,
  },
});
