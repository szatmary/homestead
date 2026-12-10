import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { WorkloadOnNodeSchema, WorkloadSchema, type Workload } from "../gen/homestead/v1/public_pb";
import { WorkloadState } from "../gen/homestead/v1/records_pb";
import { runningOn, trouble } from "./workload";

function on(...states: WorkloadState[]): Workload {
  const nodes = states.map((state, i) => create(WorkloadOnNodeSchema, { nodeId: `node-${i}`, state }));
  return create(WorkloadSchema, { name: "whoami", nodes });
}

const { RUNNING, FAILED, BLOCKED, STOPPED } = WorkloadState;

describe("runningOn", () => {
  it("counts the nodes in the RUNNING state only", () => {
    expect(runningOn(on(RUNNING, RUNNING, FAILED, STOPPED))).toBe(2);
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
