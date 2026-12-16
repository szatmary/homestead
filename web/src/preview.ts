// The preview page: the real App, served by the fixtures instead of a
// daemon. `npm run preview:fixtures` serves it at /preview.html.
//   /preview.html                the Frame, logged in (then #/nodes,
//                                #/nodes/<id>, #/workloads/db, #/settings),
//                                with one container, db, whose folders
//                                are Synced and whose password is a
//                                secret
//   /preview.html?screen=open    the Frame of a cluster with no password
//   /preview.html?screen=setup   the setup form
//   /preview.html?screen=login   the login form

import { create } from "@bufbuild/protobuf";
import { mount } from "svelte";
import App from "./App.svelte";
import { SyncedState, WorkloadFieldsSchema } from "./gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "./gen/homestead/v1/records_pb";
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

// db runs on nuc-office and keeps /config and /data Synced on pi-attic too,
// which has all of /config and is still copying /data. Its password is the
// secret db/POSTGRES_PASSWORD.
const db = container("db", "docker.io/library/postgres:17", [], {
  fields: create(WorkloadFieldsSchema, {
    image: "docker.io/library/postgres:17",
    copies: 1,
    failover: Failover.MOVE,
    nodes: [LEADER_ID, WORKER_ID],
    synced: ["/config", "/data"],
    environment: [
      { key: "TZ", value: "Europe/London" },
      { key: "POSTGRES_PASSWORD", secret: "db/POSTGRES_PASSWORD" },
    ],
  }),
  nodes: [onNode(1, WorkloadState.RUNNING, { nodeId: LEADER_ID, nodeName: "nuc-office", hostname: "nuc-office" })],
  synced: [
    { nodeId: LEADER_ID, nodeName: "nuc-office", folder: "/config", state: SyncedState.IN_SYNC },
    { nodeId: WORKER_ID, nodeName: "pi-attic", folder: "/config", state: SyncedState.IN_SYNC },
    { nodeId: LEADER_ID, nodeName: "nuc-office", folder: "/data", state: SyncedState.IN_SYNC },
    { nodeId: WORKER_ID, nodeName: "pi-attic", folder: "/data", state: SyncedState.CATCHING_UP },
  ],
});

const transport = fixtureTransport(start(new URLSearchParams(location.search).get("screen")), {
  workloads: { watch: (_req, ctx) => viewThenHold(viewOf(db), ctx.signal) },
});
mount(App, { target, props: { clients: createClients(transport) } });
