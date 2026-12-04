import { describe, expect, it } from "vitest";

// Every .svelte file under src, as text.
const sources: Record<string, string> = import.meta.glob("./**/*.svelte", {
  query: "?raw",
  import: "default",
  eager: true,
});

describe("the page's Svelte files", () => {
  it("are all read", () => {
    expect(Object.keys(sources)).toContain("./App.svelte");
    expect(Object.keys(sources)).toContain("./components/NodeRow.svelte");
  });

  it("never render raw HTML with {@html}, so every name stays text", () => {
    const offenders = Object.entries(sources)
      .filter(([, source]) => /\{\s*@html/.test(source))
      .map(([path]) => path);
    expect(offenders).toEqual([]);
  });
});
