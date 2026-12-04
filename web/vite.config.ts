import { svelte } from "@sveltejs/vite-plugin-svelte";
import { svelteTesting } from "@testing-library/svelte/vite";
import type { Plugin } from "vite";
import { defineConfig } from "vitest/config";

// The preview page and the fixtures serve the dev server and the tests only.
// The build takes index.html alone, so neither should reach web/dist; this
// check fails the build if either ever does.
function isDevOnly(id: string): boolean {
  return id.includes("/src/testing/") || id.endsWith("/src/preview.ts") || id.endsWith("/preview.html");
}

function keepDevOnlyOutOfTheBuild(): Plugin {
  return {
    name: "homestead:keep-dev-only-out-of-the-build",
    apply: "build",
    generateBundle(_options, bundle) {
      for (const output of Object.values(bundle)) {
        if (output.type === "asset" && output.fileName.endsWith(".html") && output.fileName !== "index.html") {
          this.error(`the build emitted ${output.fileName}; only index.html belongs in web/dist`);
        }
        if (output.type === "chunk") {
          for (const id of output.moduleIds) {
            if (isDevOnly(id)) {
              this.error(`${output.fileName} includes ${id}, which is for the preview and the tests only`);
            }
          }
        }
      }
    },
  };
}

export default defineConfig({
  // Svelte 5 reads `lang="ts"` itself, so the plugin needs no svelte.config.js.
  plugins: [svelte({ configFile: false }), svelteTesting(), keepDevOnlyOutOfTheBuild()],
  test: {
    environment: "jsdom",
    include: ["src/**/*.test.ts"],
    setupFiles: ["src/testing/setup.ts"],
  },
});
