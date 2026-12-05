// Where the end-to-end run's daemons live. Each browser project has a cluster
// of its own, so that each runs the whole test from empty nodes: two daemons,
// which the config's webServer starts, each on a fresh data directory and a
// port of its own. The test makes the leader a cluster with homestead init,
// and joins the joiner to it with homestead join.

import { mkdirSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

// The browsers the test runs in. Firefox is not among them yet: Playwright's
// Firefox could not start where this test was written (Risk check 5,
// "Firefox", in docs/superpowers/plans/2026-12-03-cluster-core-risk-results.md).
export const BROWSERS = ["chromium", "webkit"] as const;
export type Browser = (typeof BROWSERS)[number];

// The binary that `make build` writes, with this tree's page embedded.
export const BINARY = resolve(import.meta.dirname, "../../bin/homestead");

export interface Node {
  // The daemon's name in the run's output: its browser and its part.
  name: string;
  dataDir: string;
  // The daemon's local socket, in its data directory, through which the
  // command-line tool drives it.
  socket: string;
  // The file that holds what the daemon writes to stderr: its log.
  log: string;
  // The node's one port, as the daemon listens on it and homestead join
  // takes it.
  address: string;
  port: number;
}

export interface Cluster {
  leader: Node;
  joiner: Node;
}

// The ports of the first browser's leader and joiner, then the next
// browser's pair: none is the default port, 7443, and all are below the
// ephemeral range from which other programs' tests are given ports.
const FIRST_PORT = 17451;

// The environment variable through which the runner hands the run's
// directory to the processes it starts, which load this file again.
const RUN_DIR = "HOMESTEAD_E2E_DIR";

// The run's directory, under the system's temporary directory. It holds a
// directory per browser, and in it each daemon's data directory and log. The
// runner, which loads this file first, makes it, and removes it as it exits,
// which is after the webServer has stopped every daemon. Its path is short: a
// data directory holds the daemon's Unix socket, whose path the system limits
// to about 100 bytes.
function runDir(): string {
  const made = process.env[RUN_DIR];
  if (made !== undefined) return made;
  const dir = mkdtempSync(join(tmpdir(), "hs-e2e-"));
  for (const browser of BROWSERS) mkdirSync(join(dir, browser));
  process.env[RUN_DIR] = dir;
  process.on("exit", () => rmSync(dir, { recursive: true }));
  return dir;
}

const RUN = runDir();

function node(browser: Browser, part: "leader" | "joiner", port: number): Node {
  const dataDir = join(RUN, browser, part);
  return {
    name: `${browser} ${part}`,
    dataDir,
    socket: join(dataDir, "homestead.sock"),
    log: join(RUN, browser, `${part}.log`),
    address: `127.0.0.1:${port}`,
    port,
  };
}

export function clusterOf(browser: Browser): Cluster {
  const port = FIRST_PORT + 2 * BROWSERS.indexOf(browser);
  return { leader: node(browser, "leader", port), joiner: node(browser, "joiner", port + 1) };
}

export function isBrowser(name: string): name is Browser {
  return (BROWSERS as readonly string[]).includes(name);
}
