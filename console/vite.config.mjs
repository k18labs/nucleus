import { defineConfig } from "vite";
export default defineConfig({
  base: "/console/",
  build: {
    modulePreload: { polyfill: false },
    target: "es2022",
    sourcemap: false,
    assetsInlineLimit: 0,
  },
});
