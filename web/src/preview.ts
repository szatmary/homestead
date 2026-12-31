// The preview page: the real App, served by the fixtures instead of a
// daemon. `npm run preview:fixtures` serves it at /preview.html.
//   /preview.html                the Frame, logged in (then #/nodes,
//                                #/nodes/<id>, #/containers/db, #/settings),
//                                with three containers: db, whose folders
//                                are Cluster, whose password is a secret,
//                                and whose logs are kept; web, on two
//                                nodes with web pages; one no node takes;
//                                and some whose images have updates:
//                                notes, which can go back too, photos,
//                                which downloads one, and wiki, whose last
//                                one failed
//   /preview.html?screen=open    the Frame of a cluster with no password
//   /preview.html?screen=setup   the setup form
//   /preview.html?screen=login   the login form
//   /preview.html?update=...     an update of Homestead itself, on #/nodes:
//                                available, blocked, running, stopped, done,
//                                newer or failed-check, and &readonly as who may only read sees it

import { create } from "@bufbuild/protobuf";
import { mount } from "svelte";
import App from "./App.svelte";
import {
  ClusterCopyState,
  ImagesServiceListResponseSchema,
  OtherImageSchema,
  type UpdateStatus,
  UpdateStatusSchema,
  WorkloadFieldsSchema,
  type WorkloadsServiceLogsRequest,
  WorkloadsServiceLogsResponseSchema,
} from "./gen/homestead/v1/public_pb";
import { Failover, ImageChange_State, ImageCheck_State, LogSource, WorkloadState } from "./gen/homestead/v1/records_pb";
import { createClients } from "./lib/api";
import { fixtureImages, fixtureTransport, fixtureUpdate, LEADER_ID, viewThenHold, WORKER_ID, type FixtureStart } from "./testing/fixtures";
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
  imageCheck: { container: "web", image: "docker.io/library/nginx:1.29", state: ImageCheck_State.CURRENT },
  nodes: [
    onNode(1, WorkloadState.RUNNING, { nodeId: LEADER_ID, nodeName: "nuc-office", links: links("nuc-office") }),
    onNode(2, WorkloadState.RUNNING, { nodeId: WORKER_ID, nodeName: "pi-attic", links: links("pi-attic") }),
  ],
});
const nowhere = container("encoder", "registry.example/encoder:2", [], {
  fields: create(WorkloadFieldsSchema, { image: "registry.example/encoder:2", copies: 1, failover: Failover.MOVE }),
  unplaced: [{ nodeId: LEADER_ID, nodeName: "nuc-office", reason: "no linux/riscv64 build" }],
});

// The containers whose images were checked, as web's was. notes-worker is on
// the network of notes.
const { UPDATE_AVAILABLE, UNKNOWN } = ImageCheck_State;
const NGINX = "docker.io/library/nginx:1.29";
const NOTES = "registry.example.com/team/notes:latest";
const onLeader = [onNode(1, WorkloadState.RUNNING, { nodeId: LEADER_ID, nodeName: "nuc-office" })];
const checked = [
  container("notes", NOTES, [], {
    nodes: onLeader,
    runningImage: "registry.example.com/team/notes@sha256:3f9c2a1b7d0e4c8a9b1f2e3d4c5b6a7980716253a4b5c6d7e8f90a1b2c3d4e5f",
    canGoBack: true,
    imageCheck: { container: "notes", image: NOTES, state: UPDATE_AVAILABLE, version: "1.2", newVersion: "1.3" },
  }),
  container("notes-worker", NOTES, [], {
    nodes: onLeader,
    fileOnly: [{ line: 3, section: "Container", key: "Network", value: "notes.container" }],
    imageCheck: { container: "notes-worker", image: NOTES, state: UPDATE_AVAILABLE, version: "1.2", newVersion: "1.3" },
  }),
  container("photos", "registry.example.com/team/photos:stable", [], {
    nodes: onLeader,
    canGoBack: true,
    runningImage: "registry.example.com/team/photos@sha256:8e1d4a7c0f3b6e9d2a5c8f1b4e7a0d3c6f9b2e5a8d1c4f7b0e3a6d9c2f5b8e14",
    imageCheck: { container: "photos", image: "registry.example.com/team/photos:stable", state: UPDATE_AVAILABLE },
    imageChange: { state: ImageChange_State.DOWNLOADING },
  }),
  container("wiki", "registry.example.com/team/wiki:latest", [], {
    nodes: onLeader,
    imageCheck: { container: "wiki", image: "registry.example.com/team/wiki:latest", state: UPDATE_AVAILABLE },
    imageChange: { state: ImageChange_State.FAILED, error: "pi-attic: no space left on device" },
  }),
  container("dashboard", "registry.homestead.internal/home/dashboard:1.5", [], {
    nodes: onLeader,
    imageCheck: {
      container: "dashboard",
      image: "registry.homestead.internal/home/dashboard:1.5",
      state: UPDATE_AVAILABLE,
      version: "1.5.0",
      newVersion: "1.5.1",
    },
  }),
  container("blog", NGINX, [], {
    nodes: onLeader,
    imageCheck: { container: "blog", image: NGINX, state: UNKNOWN, error: "pi-attic: Podman didn't answer" },
  }),
];
const images = create(ImagesServiceListResponseSchema, {
  ...fixtureImages(),
  others: [
    { name: "docker.io/library/postgres:17", usedBy: ["db"] },
    { name: NGINX, usedBy: ["blog", "web"] },
    { name: NOTES, usedBy: ["notes", "notes-worker"] },
    { name: "registry.example.com/team/photos:stable", usedBy: ["photos"] },
    { name: "registry.example.com/team/wiki:latest", usedBy: ["wiki"] },
  ].map((other) => create(OtherImageSchema, other)),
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

const params = new URLSearchParams(location.search);

// How an update of Homestead itself stands, until one is started or stopped.
function firstUpdate(state: string | null): UpdateStatus {
  let status: UpdateStatus;
  switch (state) {
    case null:
      return create(UpdateStatusSchema);
    case "available":
    case "running":
    case "stopped":
    case "done":
    case "newer":
    case "failed-check":
      status = fixtureUpdate(state);
      break;
    case "blocked":
      status = create(UpdateStatusSchema, { ...fixtureUpdate("available"), offer: "", blocked: "update pi-garage first" });
      break;
    default:
      throw new Error(`preview: no update "${state}"; use available, blocked, running, stopped, done, newer or failed-check`);
  }
  return params.has("readonly") ? create(UpdateStatusSchema, { ...status, offer: "", blocked: "", canStop: false }) : status;
}
let update = firstUpdate(params.get("update"));

const transport = fixtureTransport(start(params.get("screen")), {
  updates: {
    status: () => ({ status: update }),
    start: () => ({ status: (update = fixtureUpdate("running")) }),
    stop: () => ({ status: (update = fixtureUpdate("stopped")) }),
  },
  workloads: { watch: (_req, ctx) => viewThenHold(viewOf(db, nowhere, web, ...checked), ctx.signal), logs },
  images: { list: () => images },
});
mount(App, { target, props: { clients: createClients(transport) } });
