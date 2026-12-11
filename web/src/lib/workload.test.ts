import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
  WorkloadFieldsSchema,
  WorkloadOnNodeSchema,
  WorkloadSchema,
  type Workload,
  type WorkloadFields,
} from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { LEADER_ID, REMOVED_ID, UNKNOWN_ID, WORKER_ID } from "../testing/fixtures";
import { container, copiesOf, onNode } from "../testing/workloads";
import { listedNames, listedUnnamed, runningOn, runningWords, trouble, waitsForItsNode } from "./workload";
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

  it("names each APPROVED node of the list, in the list's order", () => {
    expect(listedNames([WORKER_ID, LEADER_ID], approved, [])).toEqual(["pi-attic", "nuc-office"]);
  });

  it("calls an ID a removed node only where the leader found it removed", () => {
    expect(listedNames([LEADER_ID, REMOVED_ID], approved, [REMOVED_ID])).toEqual([
      "nuc-office",
      "removed node 5e0c93d1…",
    ]);
  });

  it("gives any other ID it cannot name by its start, and does not call it removed", () => {
    expect(listedNames([UNKNOWN_ID, REMOVED_ID], approved, [REMOVED_ID])).toEqual([
      "node 0a1b2c3d…",
      "removed node 5e0c93d1…",
    ]);
    expect(listedNames([REMOVED_ID], [], [])).toEqual(["node 5e0c93d1…"]);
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
