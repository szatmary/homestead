import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
  NodeDeviceSchema,
  NodeFactsSchema,
  WorkloadFieldsSchema,
  WorkloadOnNodeSchema,
  WorkloadSchema,
  WorkloadSparesSchema,
  WorkloadUnplacedSchema,
  type Workload,
  type WorkloadFields,
} from "../gen/homestead/v1/public_pb";
import { DeviceKind, Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { LEADER_ID, REMOVED_ID, UNKNOWN_ID, WORKER_ID } from "../testing/fixtures";
import { container, copiesOf, onNode } from "../testing/workloads";
import {
  ifNodeGoesDown,
  listedUnnamed,
  runningOn,
  runningWords,
  shortReason,
  trouble,
  unnamedNode,
  waitsForItsNode,
  whyCannotRun,
  whyShort,
} from "./workload";
import type { HeldWorkload } from "./workloads.svelte";

function on(...states: WorkloadState[]): Workload {
  const nodes = states.map((state, i) => create(WorkloadOnNodeSchema, { nodeId: `node-${i}`, state }));
  return create(WorkloadSchema, { name: "whoami", nodes });
}

const { RUNNING, FAILED, BLOCKED, STOPPED, OFFLINE } = WorkloadState;
const IMAGE = "docker.io/traefik/whoami:v1.10";
const EVERY_NODE = create(WorkloadFieldsSchema, { image: IMAGE, allNodes: true, failover: Failover.MOVE });

// A container as the store holds it, with fields, and a row for each state.
function held(fields: WorkloadFields, ...states: WorkloadState[]): HeldWorkload {
  return { ...container("whoami", IMAGE, states), fields };
}

describe("runningOn", () => {
  it("counts the nodes in the RUNNING state only", () => {
    expect(runningOn(on(RUNNING, RUNNING, FAILED, STOPPED))).toBe(2);
  });
});

describe("a stopped container", () => {
  const stopped = (...states: WorkloadState[]): HeldWorkload => ({ ...held(copiesOf(IMAGE, 1), ...states), stopped: true });

  it("is stopping while a copy runs, then stopped, and nothing more is said of it", () => {
    expect(runningWords(stopped(RUNNING))).toBe("stopping");
    expect(runningWords(stopped(STOPPED))).toBe("stopped");
    expect(runningWords(stopped(OFFLINE))).toBe("stopped");
    expect(ifNodeGoesDown({ ...stopped(RUNNING), fields: copiesOf(IMAGE, 1, Failover.STAY) })).toBe("");
    const unplaced = [create(WorkloadUnplacedSchema, { nodeId: "id-1", nodeName: "node-1", reason: "offline" })];
    expect(whyShort({ ...stopped(), unplaced })).toEqual([]);
  });
});

describe("runningWords", () => {
  it("counts the running copies of the copies wanted", () => {
    expect(runningWords(held(copiesOf(IMAGE, 3), RUNNING, FAILED))).toBe("running 1 of 3 copies");
  });

  it("counts the copies wanted, not the rows, so a copy no node took counts as missing", () => {
    expect(runningWords(held(copiesOf(IMAGE, 2), RUNNING, RUNNING))).toBe("running 2 of 2 copies");
    expect(runningWords(held(copiesOf(IMAGE, 2)))).toBe("running 0 of 2 copies");
  });

  it("for every node, counts the running copies of the nodes it is assigned", () => {
    expect(runningWords(held(EVERY_NODE, RUNNING, RUNNING, RUNNING, RUNNING, RUNNING, BLOCKED))).toBe(
      "running on 5 of 6 nodes",
    );
  });

  it("says copy and node for one", () => {
    expect(runningWords(held(copiesOf(IMAGE, 1), RUNNING))).toBe("running 1 of 1 copy");
    expect(runningWords(held(EVERY_NODE, STOPPED))).toBe("running on 0 of 1 node");
  });
});

describe("shortReason", () => {
  it("says the leader's long reasons in a few words", () => {
    expect(shortReason("can't run here: containers run on Linux nodes only, for now")).toBe("needs Linux");
    expect(shortReason("doesn't have the device gpu")).toBe("no gpu");
    expect(shortReason("can't run here: the image has no linux/arm64 build")).toBe("no linux/arm64 build");
  });

  it("gives any other reason as the leader does", () => {
    expect(shortReason("offline")).toBe("offline");
    expect(shortReason("app1: doesn't have the device gpu")).toBe("app1: no gpu");
    expect(shortReason("port 8080/tcp is used here by web")).toBe("port 8080/tcp is used here by web");
  });
});

describe("whyShort", () => {
  // A container whose copies run on the given states' nodes, and that the
  // leader gives reasons for the nodes it does not run on.
  function short(fields: WorkloadFields, states: WorkloadState[], unplaced: [string, string][]): HeldWorkload {
    return {
      ...held(fields, ...states),
      unplaced: unplaced.map(([nodeName, reason]) =>
        create(WorkloadUnplacedSchema, { nodeId: `id-${nodeName}`, nodeName, reason }),
      ),
    };
  }

  it("groups the reasons, shortened, in the leader's order of the nodes, while copies are missing", () => {
    const w = short(copiesOf(IMAGE, 2), [RUNNING], [
      ["hub1", "doesn't have the device gpu"],
      ["hub2", "offline"],
      ["hub3", "doesn't have the device gpu"],
    ]);
    expect(whyShort(w)).toEqual([
      { reason: "no gpu", nodes: ["hub1", "hub3"] },
      { reason: "offline", nodes: ["hub2"] },
    ]);
  });

  it("is nothing while every copy runs", () => {
    expect(whyShort(short(copiesOf(IMAGE, 1), [RUNNING], [["hub2", "offline"]]))).toEqual([]);
  });

  it("is nothing while every copy is placed, though one is not running: its row says why", () => {
    for (const state of [WorkloadState.STARTING, FAILED, BLOCKED, OFFLINE]) {
      expect(whyShort(short(copiesOf(IMAGE, 1), [state], [["hub1", "doesn't have the device gpu"]]))).toEqual([]);
    }
  });

  it("skips the nodes left out of the container's node list", () => {
    const fields = create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, nodes: ["id-hub1"] });
    const w = short(fields, [], [
      ["hub1", "offline"],
      ["hub2", "not in this container's node list"],
    ]);
    expect(whyShort(w)).toEqual([{ reason: "offline", nodes: ["hub1"] }]);
  });

  it("is nothing for a container on every node, even short of a copy: its rows say why", () => {
    const linuxOnly = "can't run here: containers run on Linux nodes only, for now";
    expect(whyShort(short(EVERY_NODE, [RUNNING, FAILED], [["frame", linuxOnly]]))).toEqual([]);
  });
});

describe("whyCannotRun", () => {
  // A node of os with a device plugged in under each share named.
  function node(os: string, ...shares: string[]) {
    return {
      facts: create(NodeFactsSchema, { os, arch: "arm64" }),
      devices: shares.map((share) =>
        create(NodeDeviceSchema, { share, device: { kind: DeviceKind.USB, name: share, path: `usb/${share}` } }),
      ),
    };
  }

  it("is nothing for a Linux node with every device used plugged in", () => {
    expect(whyCannotRun(node("linux", "gpu", "ups"), ["ups", "gpu"])).toBe("");
    expect(whyCannotRun(node("linux"), [])).toBe("");
  });

  it("names every device used that the node does not have, in the form's order", () => {
    expect(whyCannotRun(node("linux", "tuner"), ["gpu", "tuner", "ups"])).toBe("no gpu, ups");
  });

  it("counts a share whose device is unplugged as a device the node does not have", () => {
    const waiting = node("linux", "gpu");
    waiting.devices.push(create(NodeDeviceSchema, { share: "tuner", note: "waiting for the device" }));
    expect(whyCannotRun(waiting, ["gpu", "tuner"])).toBe("no tuner");
  });

  it("says a node that is not Linux needs Linux, before any device", () => {
    expect(whyCannotRun(node("darwin"), ["gpu"])).toBe("needs Linux");
  });

  it("says it in the words the leader's reasons are shortened to", () => {
    expect(whyCannotRun(node("darwin"), [])).toBe(shortReason("can't run here: containers run on Linux nodes only, for now"));
    expect(whyCannotRun(node("linux"), ["gpu"])).toBe(shortReason("doesn't have the device gpu"));
  });
});

describe("ifNodeGoesDown", () => {
  // A container of copies that fail over as failover says, running on the
  // nodes named, with the spares the leader recorded, if any.
  function placed(copies: number, failover: Failover, running: string[], spares?: string[]): HeldWorkload {
    return {
      ...container("mediaserver", IMAGE, []),
      fields: copiesOf(IMAGE, copies, failover),
      nodes: running.map((name) => create(WorkloadOnNodeSchema, { nodeId: `id-${name}`, nodeName: name, state: RUNNING })),
      spares:
        spares === undefined
          ? undefined
          : create(WorkloadSparesSchema, { nodes: spares.map((name) => ({ nodeId: `id-${name}`, nodeName: name })) }),
    };
  }

  it("names the spares the leader recorded, which a copy that moves goes to", () => {
    expect(ifNodeGoesDown(placed(1, Failover.MOVE, ["zone6"], ["hub1", "hub2"]))).toBe("if zone6 goes down: hub1, hub2");
    expect(ifNodeGoesDown(placed(2, Failover.MOVE, ["zone6", "hub3"], ["hub1"]))).toBe("if a node goes down: hub1");
  });

  it("says a copy that moves has nowhere to go when the leader recorded no spare", () => {
    expect(ifNodeGoesDown(placed(1, Failover.MOVE, ["zone6"], []))).toBe("if zone6 goes down: nowhere to go");
    expect(ifNodeGoesDown(placed(2, Failover.MOVE, ["zone6", "hub1"], []))).toBe("if a node goes down: nowhere to go");
  });

  it("says nothing of a copy that moves while the leader has recorded no list of spares", () => {
    expect(ifNodeGoesDown(placed(1, Failover.MOVE, ["zone6"]))).toBe("");
  });

  it("says a copy that waits for its node waits", () => {
    expect(ifNodeGoesDown(placed(1, Failover.STAY, ["zone6"]))).toBe("if zone6 goes down: waits for it");
    expect(ifNodeGoesDown(placed(3, Failover.STAY, ["zone6", "hub1"]))).toBe("if a node goes down: waits for it");
  });

  it("says nothing while no copy runs, nor for a container on every node", () => {
    expect(ifNodeGoesDown(placed(1, Failover.MOVE, [], ["hub1"]))).toBe("");
    expect(ifNodeGoesDown(held(EVERY_NODE, RUNNING))).toBe("");
  });
});

describe("waitsForItsNode", () => {
  const stay = copiesOf(IMAGE, 1, Failover.STAY);

  it("is a Failover=stay copy whose node is not connected", () => {
    expect(waitsForItsNode(stay, onNode(1, OFFLINE))).toBe(true);
  });

  it("is no copy whose node is connected, whatever it reports", () => {
    for (const state of [RUNNING, FAILED, STOPPED, BLOCKED, WorkloadState.NO_REPORT, WorkloadState.STARTING]) {
      expect(waitsForItsNode(stay, onNode(1, state))).toBe(false);
    }
  });

  it("is no Failover=move copy, which moves on its own", () => {
    expect(waitsForItsNode(copiesOf(IMAGE, 1, Failover.MOVE), onNode(1, OFFLINE))).toBe(false);
  });
});

describe("the node list", () => {
  const approved = [
    { id: LEADER_ID, name: "nuc-office" },
    { id: WORKER_ID, name: "pi-attic" },
  ];

  it("calls an ID a removed node only where the leader found it removed", () => {
    expect(unnamedNode(REMOVED_ID, [REMOVED_ID])).toBe("removed node 5e0c93d1…");
  });

  it("gives any other ID it cannot name by its start, and does not call it removed", () => {
    expect(unnamedNode(UNKNOWN_ID, [REMOVED_ID])).toBe("node 0a1b2c3d…");
    expect(unnamedNode(REMOVED_ID, [])).toBe("node 5e0c93d1…");
  });

  it("gives the IDs it cannot name, in its order", () => {
    expect(listedUnnamed([REMOVED_ID, LEADER_ID, UNKNOWN_ID], approved)).toEqual([REMOVED_ID, UNKNOWN_ID]);
  });
});

describe("trouble", () => {
  it("counts failed states, and blocked ones as can't run", () => {
    expect(trouble(on(RUNNING, FAILED, FAILED))).toBe("2 failed");
    expect(trouble(on(RUNNING, BLOCKED))).toBe("1 can't run");
  });

  it("joins both with a comma, and is empty with neither", () => {
    expect(trouble(on(FAILED, BLOCKED, BLOCKED))).toBe("1 failed, 2 can't run");
    expect(trouble(on(RUNNING, STOPPED))).toBe("");
  });
});
