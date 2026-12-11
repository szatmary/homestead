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

// web/dist/.gitkeep is committed, so that the Go code can embed web/dist
// before any web build. Vite empties web/dist on every build, then copies
// web/public into it, and web/public/.gitkeep puts the placeholder back. This
// check fails the build if it ever does not, which would leave the tree dirty.
function keepTheDistPlaceholder(): Plugin {
  return {
    name: "homestead:keep-the-dist-placeholder",
    apply: "build",
    async writeBundle(options) {
      if (options.dir === undefined) this.error("the build has no output directory");
      const placeholder = `${options.dir}/.gitkeep`;
      try {
        await this.fs.stat(placeholder);
      } catch (err) {
        this.error(`the build left no ${placeholder} (${String(err)}); web/public/.gitkeep puts it there`);
      }
    },
  };
}

export default defineConfig({
  // Svelte 5 reads `lang="ts"` itself, so the plugin needs no svelte.config.js.
  plugins: [svelte({ configFile: false }), svelteTesting(), keepDevOnlyOutOfTheBuild(), keepTheDistPlaceholder()],
  test: {
    environment: "jsdom",
    include: ["src/**/*.test.ts"],
    // A component's <style> reaches jsdom, so a test can read what the page
    // would show (getComputedStyle). Vitest leaves styles out by default.
    css: { include: [/\.svelte\?svelte&type=style/] },
    setupFiles: ["src/testing/setup.ts"],
    // Vitest's speed hints all suggest sharing a jsdom across test files. The
    // tests keep one per file on purpose, so the hints are only noise.
    experimental: { diagnostics: false },
  },
});
