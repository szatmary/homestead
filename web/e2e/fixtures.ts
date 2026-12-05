// The test's fixtures:
//   - cluster: the cluster of the browser the test runs in, whose two daemons
//     the config's webServer started, once both serve their local sockets.
//     Both daemons' logs are attached to the test's result, so a failure
//     shows what the daemons did.
//   - startJoin: starts homestead join; any join still running when the test
//     ends is interrupted then.
// And expectListening, which waits for a new member's port.

import { test as base, expect } from "@playwright/test";
import { existsSync } from "node:fs";
import { connect } from "node:net";
import { Join } from "./cli";
import { BROWSERS, clusterOf, isBrowser, type Cluster, type Node } from "./cluster";

// How long a daemon the webServer started may take to listen on its local
// socket, and a new member to listen on its port.
const LISTEN_LIMIT_MS = 10_000;

// Whether anything listens on node's port.
function listening(node: Node): Promise<boolean> {
  return new Promise((resolve, reject) => {
    const socket = connect(node.port, "127.0.0.1");
    socket.once("connect", () => {
      socket.destroy();
      resolve(true);
    });
    socket.once("error", (err: NodeJS.ErrnoException) => {
      if (err.code === "ECONNREFUSED") resolve(false);
      else reject(err);
    });
  });
}

// Fails if anything listens on node's port, which the daemon listens on once
// it is a member: else the browser would load whatever listens there, as a
// daemon left by an earlier run does.
async function expectPortFree(node: Node): Promise<void> {
  if (await listening(node)) {
    throw new Error(`${node.address}, the port of the ${node.name}, is in use: stop what listens there, such as a daemon an earlier run left`);
  }
}

// Waits until node's daemon listens on its port. A new member does so a
// moment after homestead init answers: its run takes the first usage sample
// first.
export async function expectListening(node: Node): Promise<void> {
  await expect
    .poll(() => listening(node), {
      message: `the ${node.name} listens on its port, ${node.address}`,
      timeout: LISTEN_LIMIT_MS,
    })
    .toBe(true);
}

interface Fixtures {
  cluster: Cluster;
  startJoin: (node: Node, address: string) => Join;
}

// Playwright reads a fixture's dependencies from its first parameter, which
// must be an object pattern, even an empty one.
export const test = base.extend<Fixtures>({
  cluster: async ({}, use, testInfo) => {
    const browser = testInfo.project.name;
    if (!isBrowser(browser)) throw new Error(`the project ${browser} is none of ${BROWSERS.join(", ")}, which have clusters`);
    const cluster = clusterOf(browser);
    const nodes = [cluster.leader, cluster.joiner];
    try {
      for (const node of nodes) {
        await expectPortFree(node);
        await expect
          .poll(() => existsSync(node.socket), {
            message: `the ${node.name} listens on its local socket, ${node.socket}`,
            timeout: LISTEN_LIMIT_MS,
          })
          .toBe(true);
      }
      await use(cluster);
    } finally {
      for (const node of nodes) await testInfo.attach(`${node.name} log`, { path: node.log, contentType: "text/plain" });
    }
  },

  startJoin: async ({}, use) => {
    const started: Join[] = [];
    await use((node, address) => {
      const join = new Join(node, address);
      started.push(join);
      return join;
    });
    for (const join of started) await join.stop();
  },
});

export { expect };
