// The store the Frame reads for containers: every container and how each
// node runs it, and every network folder, kept current by WorkloadsService.Watch, which sends the
// whole view with each message. It checks every view against public.proto's
// contract, so the screens can rely on what it holds.

import type { Client } from "@connectrpc/connect";
import {
  ClusterCopyState,
  ImageChange_State,
  ImageCheck_State,
  type NetworkFolder,
  type Workload,
  type WorkloadFields,
  type WorkloadsService,
  type WorkloadsServiceWatchResponse,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { contractError, required } from "./api";
import { WatchLoop } from "./watch";

// A container as the store holds it: checked against the contract.
export type HeldWorkload = Workload & { fields: WorkloadFields };

// The view as the store holds it: every container, by name, each once, and
// every network folder, by name, no two of one name in any case.
export interface HeldView {
  readonly workloads: readonly HeldWorkload[];
  readonly networkFolders: readonly NetworkFolder[];
}

export class WorkloadsStore {
  // The latest view; undefined until the first message arrives, and kept
  // while the stream is down, or once a message broke the contract.
  view = $state.raw<HeldView | undefined>(undefined);
  // The stream is open and a view has arrived on it.
  live = $state.raw(false);
  // Why the stream last failed; cleared by the next view.
  error = $state.raw<string | undefined>(undefined);

  readonly #loop: WatchLoop<WorkloadsServiceWatchResponse>;

  constructor(client: Client<typeof WorkloadsService>) {
    this.#loop = new WatchLoop("WorkloadsStore", " of containers", {
      open: (signal) => client.watch({}, { signal }),
      apply: (response) => {
        this.view = checkedView(required(response.view, "the view in a Watch message"));
        this.live = true;
        this.error = undefined;
      },
      closed: () => (this.live = false),
      failed: (text) => (this.error = text),
    });
  }

  // Watches until stop, calling Watch again RECONNECT_DELAY_MS after each
  // stream ends or fails, except after Unauthenticated, which needs a login.
  start(): void {
    this.#loop.start();
  }

  // Ends the stream and any wait to reconnect.
  stop(): void {
    this.#loop.stop();
  }
}

// The view, checked against what public.proto promises of it. A container
// may set a variable twice, or publish a host port twice, as its file may:
// those are no break.
function checkedView(view: WorkloadsView): HeldView {
  const names = new Set<string>();
  const workloads = view.workloads.map((w) => {
    if (names.has(w.name)) throw contractError(`Watch sent two containers called ${w.name}`);
    names.add(w.name);
    return checkedWorkload(w);
  });
  const ids = new Set<string>();
  const networkFolderNames = new Set<string>();
  for (const s of view.networkFolders) {
    if (ids.has(s.id)) throw contractError(`Watch sent two network folders with the ID ${s.id}`);
    ids.add(s.id);
    const name = s.name.toLowerCase();
    if (networkFolderNames.has(name)) throw contractError(`Watch sent two network folders called ${s.name}`);
    networkFolderNames.add(name);
  }
  return { workloads, networkFolders: view.networkFolders };
}

function checkedWorkload(w: Workload): HeldWorkload {
  const fields = required(w.fields, `the fields of ${w.name}`);
  if (fields.failover === Failover.UNSPECIFIED) {
    throw contractError(`the failover of ${w.name} is UNSPECIFIED`);
  }
  if (!fields.allNodes && fields.copies < 1) {
    throw contractError(`${w.name} runs no copies and is not on all nodes`);
  }
  // A view never carries a secret's value.
  for (const e of fields.environment) {
    if (e.secret !== "" && e.value !== "") {
      throw contractError(`the variable ${e.key} of ${w.name} names a secret and has a value`);
    }
  }
  // A container whose image's platforms are not read yet, or were never read
  // as its first read failed, runs nowhere, no node has a reason, and it has
  // no spares.
  if (
    w.platformsRead === undefined &&
    (w.nodes.length > 0 || w.unplaced.length > 0 || w.spares !== undefined || w.platforms.length > 0)
  ) {
    throw contractError(
      `${w.name} has rows, reasons, spares or platforms, but no list of its image's platforms has been read`,
    );
  }
  const nodes = new Set<string>();
  for (const on of w.nodes) {
    if (nodes.has(on.nodeId)) throw contractError(`${w.name} has two rows for node ${on.nodeId}`);
    nodes.add(on.nodeId);
    if (on.state === WorkloadState.UNSPECIFIED) {
      throw contractError(`the state of ${w.name} on node ${on.nodeId} is UNSPECIFIED`);
    }
  }
  const copies = new Set<string>();
  for (const c of w.clusterCopies) {
    const key = `${c.folder} ${c.nodeId}`;
    if (copies.has(key)) throw contractError(`${w.name} has two copies of ${c.folder} on node ${c.nodeId}`);
    copies.add(key);
    if (c.state === ClusterCopyState.UNSPECIFIED) {
      throw contractError(`the state of ${w.name}'s copy of ${c.folder} on node ${c.nodeId} is UNSPECIFIED`);
    }
  }
  if (w.imageCheck?.state === ImageCheck_State.UNSPECIFIED) {
    throw contractError(`the state of ${w.name}'s image check is UNSPECIFIED`);
  }
  if (w.imageChange?.state === ImageChange_State.UNSPECIFIED) {
    throw contractError(`the state of ${w.name}'s image change is UNSPECIFIED`);
  }
  return { ...w, fields };
}
