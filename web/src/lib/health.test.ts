import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
  DoctorCheckSchema,
  NodeSchema,
  SkewedPairSchema,
  WorkloadFieldsSchema,
  WorkloadOnNodeSchema,
  WorkloadSchema,
  type DoctorCheck,
  type Node,
} from "../gen/homestead/v1/public_pb";
import { DiskEncryption, Failover, NodeState, Priority, WorkloadState } from "../gen/homestead/v1/records_pb";
import { caOnPlainDisk } from "./format";
import { clusterHealth, type ClusterView } from "./health";
import type { HeldView } from "./workloads.svelte";

const A = "00000000-0000-4000-8000-00000000000a";
const B = "00000000-0000-4000-8000-00000000000b";
const C = "00000000-0000-4000-8000-00000000000c";

function approved(id: string, connected = true, checks: DoctorCheck[] = []): Node {
  return create(NodeSchema, { id, name: id, state: NodeState.APPROVED, connected, checks });
}

function check(change: MessageInitShape<typeof DoctorCheckSchema>): DoctorCheck {
  return create(DoctorCheckSchema, { name: "Podman", ok: true, found: "5.4.2", ...change });
}

// One container, running on each of the three nodes in the given states.
function workloads(...states: WorkloadState[]): HeldView {
  const nodes = states.map((state, i) => create(WorkloadOnNodeSchema, { nodeId: `node-${i}`, state }));
  const fields = create(WorkloadFieldsSchema, { image: "busybox", allNodes: true, failover: Failover.MOVE });
  return { workloads: [{ ...create(WorkloadSchema, { name: "hello", nodes }), fields }], networkFolders: [] };
}

function view(change: Partial<ClusterView> = {}): ClusterView {
  const nodes = [approved(A), approved(B), approved(C)];
  return {
    nodes: new Map(nodes.map((n) => [n.id, n])),
    leaderId: A,
    skewedPairs: [],
    missingDataKeyIds: [],
    ...change,
  };
}

describe("clusterHealth", () => {
  it("is all healthy with a leader, every node connected, and no problem", () => {
    expect(clusterHealth(view(), undefined)).toEqual({ healthy: true, text: "all healthy" });
  });

  it("says when there is no leader", () => {
    expect(clusterHealth(view({ leaderId: "" }), undefined)).toEqual({ healthy: false, text: "no leader" });
  });

  it("says when a pair of nodes is skewed", () => {
    const pair = create(SkewedPairSchema, { nodeAId: A, nodeBId: B });
    expect(clusterHealth(view({ skewedPairs: [pair] }), undefined)).toEqual({
      healthy: false,
      text: "clocks skewed on 1 pair of nodes",
    });
  });

  it("says when a node is missing the data key", () => {
    expect(clusterHealth(view({ missingDataKeyIds: [B] }), undefined)).toEqual({
      healthy: false,
      text: "1 node missing the data key",
    });
  });

  it("says when an approved node is offline", () => {
    const nodes = new Map([A, B, C].map((id) => [id, approved(id, id !== C)]));
    expect(clusterHealth(view({ nodes }), undefined)).toEqual({ healthy: false, text: "1 node offline" });
  });

  it("does not count a pending node, which is never connected, as offline", () => {
    const pending = create(NodeSchema, { id: C, name: C, state: NodeState.PENDING, connected: false });
    const nodes = new Map([
      [A, approved(A)],
      [C, pending],
    ]);
    expect(clusterHealth(view({ nodes }), undefined)).toEqual({ healthy: true, text: "all healthy" });
  });

  it("does not count a CA on an unencrypted disk, which is a choice the owner made", () => {
    const plain = create(NodeSchema, {
      id: A,
      name: A,
      state: NodeState.APPROVED,
      connected: true,
      priority: Priority.NORMAL,
      diskEncryption: DiskEncryption.NOT_ENCRYPTED,
    });
    expect(caOnPlainDisk(plain)).toBe(true);
    expect(clusterHealth(view({ nodes: new Map([[A, plain]]) }), undefined)).toEqual({
      healthy: true,
      text: "all healthy",
    });
  });

  it("counts in the plural, and names every cause, the most serious first", () => {
    const pairs = [
      create(SkewedPairSchema, { nodeAId: A, nodeBId: B }),
      create(SkewedPairSchema, { nodeAId: A, nodeBId: C }),
    ];
    const nodes = new Map([A, B, C].map((id) => [id, approved(id, id === A)]));
    expect(
      clusterHealth({ nodes, leaderId: "", skewedPairs: pairs, missingDataKeyIds: [B, C] }, undefined),
    ).toEqual({
      healthy: false,
      text: "no leader · 2 nodes offline · 2 nodes missing the data key · clocks skewed on 2 pairs of nodes",
    });
  });

  it("says when a connected node fails a Doctor check, and counts each failure", () => {
    const nodes = new Map([
      [A, approved(A, true, [check({ ok: false, found: "not installed", fix: "install it" }), check({ name: "systemd", ok: false })])],
      [B, approved(B)],
    ]);
    expect(clusterHealth(view({ nodes }), undefined)).toEqual({ healthy: false, text: "2 Doctor problems" });
    const one = new Map([[A, approved(A, true, [check({ ok: false })])]]);
    expect(clusterHealth(view({ nodes: one }), undefined)).toEqual({ healthy: false, text: "1 Doctor problem" });
  });

  it("does not count a note, which is information and not a problem", () => {
    const note = check({
      name: "Linux",
      ok: false,
      found: "darwin",
      fix: "containers run on Linux nodes only, for now",
      note: true,
    });
    const nodes = new Map([[A, approved(A, true, [note])]]);
    expect(clusterHealth(view({ nodes }), undefined)).toEqual({ healthy: true, text: "all healthy" });
  });

  it("does not count the Doctor problems of an offline node, which is counted as offline", () => {
    const nodes = new Map([[A, approved(A, false, [check({ ok: false })])]]);
    expect(clusterHealth(view({ nodes }), undefined)).toEqual({ healthy: false, text: "1 node offline" });
  });

  it("says when a container has failed on a node", () => {
    expect(clusterHealth(view(), workloads(WorkloadState.RUNNING, WorkloadState.FAILED))).toEqual({
      healthy: false,
      text: "1 container failure",
    });
    expect(clusterHealth(view(), workloads(WorkloadState.FAILED, WorkloadState.FAILED))).toEqual({
      healthy: false,
      text: "2 container failures",
    });
  });

  it("does not count a blocked container, whose Doctor problem is counted instead", () => {
    expect(clusterHealth(view(), workloads(WorkloadState.BLOCKED, WorkloadState.RUNNING))).toEqual({
      healthy: true,
      text: "all healthy",
    });
  });

  it("counts no container before the containers have arrived", () => {
    expect(clusterHealth(view(), undefined)).toEqual({ healthy: true, text: "all healthy" });
  });
});
