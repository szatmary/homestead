// The preview page: the real App, served by the fixtures instead of a
// daemon. `npm run preview:fixtures` serves it at /preview.html.
//   /preview.html                the Frame, logged in (then #/nodes,
//                                #/nodes/<id>, #/containers/db, #/settings),
//                                with three containers: db, whose folders
//                                are Cluster, whose password is a secret,
//                                and whose logs are kept; web, on two
//                                nodes with web pages; and one no node takes
//   /preview.html?screen=open    the Frame of a cluster with no password
//   /preview.html?screen=setup   the setup form
//   /preview.html?screen=login   the login form

import { create } from "@bufbuild/protobuf";
import { mount } from "svelte";
import App from "./App.svelte";
import {
  ClusterCopyState,
  WorkloadFieldsSchema,
  WorkloadsServiceLogsResponseSchema,
  type WorkloadsServiceLogsRequest,
} from "./gen/homestead/v1/public_pb";
import { Failover, LogSource, WorkloadState } from "./gen/homestead/v1/records_pb";
import { createClients } from "./lib/api";
import { fixtureTransport, LEADER_ID, viewThenHold, WORKER_ID, type FixtureStart } from "./testing/fixtures";
import { container, onNode, viewOf } from "./testing/workloads";

const target = document.getElementById("app");
if (target === null) throw new Error("preview.html has no element with id app");

function start(screen: string | null): FixtureStart {
  switch (screen) {
    case null:
      return { setupNeeded: false, passwordSet: true, loggedIn: true };
    case "open":
      return { setupNeeded: false, passwordSet: false, loggedIn: false };
    case "setup":
      return { setupNeeded: true, passwordSet: true, loggedIn: false };
    case "login":
      return { setupNeeded: false, passwordSet: true, loggedIn: false };
    default:
      throw new Error(`preview: no screen "${screen}"; use ?screen=open, ?screen=setup, ?screen=login, or no screen`);
  }
}

// db runs on nuc-office and keeps /config and /data in the cluster, on pi-attic too,
// which has all of /config and is still copying /data. Its password is the
// secret db/POSTGRES_PASSWORD.
const db = container("db", "docker.io/library/postgres:17", [], {
  fields: create(WorkloadFieldsSchema, {
    image: "docker.io/library/postgres:17",
    copies: 1,
    failover: Failover.MOVE,
    nodes: [LEADER_ID, WORKER_ID],
    cluster: ["/config", "/data"],
    keepLogs: true,
    environment: [
      { key: "TZ", value: "Europe/London" },
      { key: "POSTGRES_PASSWORD", secret: "db/POSTGRES_PASSWORD" },
    ],
  }),
  nodes: [onNode(1, WorkloadState.RUNNING, { nodeId: LEADER_ID, nodeName: "nuc-office", hostname: "nuc-office" })],
  clusterCopies: [
    { nodeId: LEADER_ID, nodeName: "nuc-office", folder: "/config", state: ClusterCopyState.IN_SYNC },
    { nodeId: WORKER_ID, nodeName: "pi-attic", folder: "/config", state: ClusterCopyState.IN_SYNC },
    { nodeId: LEADER_ID, nodeName: "nuc-office", folder: "/data", state: ClusterCopyState.IN_SYNC },
    { nodeId: WORKER_ID, nodeName: "pi-attic", folder: "/data", state: ClusterCopyState.CATCHING_UP },
  ],
});

// web runs on two nodes, each serving pages.
const links = (host: string) => [
  { url: `http://${host}.local:8080/`, label: ":8080" },
  { url: `https://${host}.local:8443/admin`, label: ":8443/admin" },
];
const web = container("web", "docker.io/library/nginx:1.29", [], {
  nodes: [
    onNode(1, WorkloadState.RUNNING, { nodeId: LEADER_ID, nodeName: "nuc-office", links: links("nuc-office") }),
    onNode(2, WorkloadState.RUNNING, { nodeId: WORKER_ID, nodeName: "pi-attic", links: links("pi-attic") }),
  ],
});
const nowhere = container("encoder", "registry.example/encoder:2", [], {
  fields: create(WorkloadFieldsSchema, { image: "registry.example/encoder:2", copies: 1, failover: Failover.MOVE }),
  unplaced: [{ nodeId: LEADER_ID, nodeName: "nuc-office", reason: "no linux/riscv64 build" }],
});

// db's logs: a line a second since KEPT_LINES seconds before the page was
// opened, each call giving 500, and one that follows no new ones.
const KEPT_LINES = 6000;
const opened = Math.floor(Date.now() / 1000);
async function* logs(req: WorkloadsServiceLogsRequest, ctx: { signal: AbortSignal }) {
  const end = req.before ? Number(req.before.seconds) - opened + KEPT_LINES : KEPT_LINES;
  const first = Math.max(0, end - 500);
  const lines = Array.from({ length: end - first }, (_, i) => ({
    source: LogSource.APP,
    time: { seconds: BigInt(opened - KEPT_LINES + first + i) },
    text: `checkpoint ${first + i} complete`,
    nodeId: LEADER_ID,
  }));
  yield create(WorkloadsServiceLogsResponseSchema, { lines, more: first > 0 });
  if (req.follow) await new Promise((done) => ctx.signal.addEventListener("abort", done));
}

const transport = fixtureTransport(start(new URLSearchParams(location.search).get("screen")), {
  workloads: { watch: (_req, ctx) => viewThenHold(viewOf(db, nowhere, web), ctx.signal), logs },
});
mount(App, { target, props: { clients: createClients(transport) } });
