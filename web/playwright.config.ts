// The end-to-end test (e2e/core.spec.ts): the page, embedded in bin/homestead
// as `make build` builds it, against real daemons. Each browser project has a
// cluster of its own (e2e/cluster.ts), whose two daemons the webServer starts
// and, as the run ends, pass or fail, stops.

import { defineConfig, type PlaywrightTestConfig } from "@playwright/test";
import { existsSync } from "node:fs";
import { BINARY, BROWSERS, clusterOf, type Node } from "./e2e/cluster";

if (!existsSync(BINARY)) throw new Error(`${BINARY} does not exist: run make build at the repository root first`);

// One entry of the config's webServer list.
type WebServer = Exclude<NonNullable<PlaywrightTestConfig["webServer"]>, unknown[]>;

// A word the shell reads as it is.
function quoted(word: string): string {
  return `'${word.replaceAll("'", `'\\''`)}'`;
}

// The webServer entry that runs node's daemon. The daemon logs to its log
// file, not to the run's output. It listens on its port only once it is a
// member, which the test makes it, so the webServer has no port or URL to
// wait for: the test waits for the daemon's local socket instead. SIGTERM
// stops the daemon as the run ends; the shell execs it, so that it, not a
// shell, receives the signal.
function daemon(node: Node): WebServer {
  return {
    name: node.name,
    command: `exec ${quoted(BINARY)} daemon --data-dir ${quoted(node.dataDir)} --listen ${node.address} 2> ${quoted(node.log)}`,
    gracefulShutdown: { signal: "SIGTERM", timeout: 15_000 },
  };
}

export default defineConfig({
  testDir: "e2e",
  forbidOnly: true,
  retries: 0,
  reporter: "list",
  timeout: 90_000,
  use: {
    // The cluster's web CA is made for the run, and no trust store holds it.
    ignoreHTTPSErrors: true,
    trace: "retain-on-failure",
  },
  webServer: BROWSERS.flatMap((browser) => {
    const { leader, joiner } = clusterOf(browser);
    return [daemon(leader), daemon(joiner)];
  }),
  projects: BROWSERS.map((browser) => ({
    name: browser,
    use: { browserName: browser, baseURL: `https://${clusterOf(browser).leader.address}` },
  })),
});
