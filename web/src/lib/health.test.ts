import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { NodeSchema, SkewedPairSchema, type Node } from "../gen/homestead/v1/public_pb";
import { NodeState } from "../gen/homestead/v1/records_pb";
import { clusterHealth, type ClusterView } from "./health";

const A = "00000000-0000-4000-8000-00000000000a";
const B = "00000000-0000-4000-8000-00000000000b";
const C = "00000000-0000-4000-8000-00000000000c";

function approved(id: string, connected = true): Node {
  return create(NodeSchema, { id, name: id, state: NodeState.APPROVED, connected });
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
    expect(clusterHealth(view())).toEqual({ healthy: true, text: "all healthy" });
  });

  it("says when there is no leader", () => {
    expect(clusterHealth(view({ leaderId: "" }))).toEqual({ healthy: false, text: "no leader" });
  });

  it("says when a pair of nodes is skewed", () => {
    const pair = create(SkewedPairSchema, { nodeAId: A, nodeBId: B });
    expect(clusterHealth(view({ skewedPairs: [pair] }))).toEqual({
      healthy: false,
      text: "clocks skewed on 1 pair of nodes",
    });
  });

  it("says when a node is missing the data key", () => {
    expect(clusterHealth(view({ missingDataKeyIds: [B] }))).toEqual({
      healthy: false,
      text: "1 node missing the data key",
    });
  });

  it("says when an approved node is offline", () => {
    const nodes = new Map([A, B, C].map((id) => [id, approved(id, id !== C)]));
    expect(clusterHealth(view({ nodes }))).toEqual({ healthy: false, text: "1 node offline" });
  });

  it("does not count a pending node, which is never connected, as offline", () => {
    const pending = create(NodeSchema, { id: C, name: C, state: NodeState.PENDING, connected: false });
    const nodes = new Map([
      [A, approved(A)],
      [C, pending],
    ]);
    expect(clusterHealth(view({ nodes }))).toEqual({ healthy: true, text: "all healthy" });
  });

  it("counts in the plural, and names every cause, the most serious first", () => {
    const pairs = [
      create(SkewedPairSchema, { nodeAId: A, nodeBId: B }),
      create(SkewedPairSchema, { nodeAId: A, nodeBId: C }),
    ];
    const nodes = new Map([A, B, C].map((id) => [id, approved(id, id === A)]));
    expect(
      clusterHealth({ nodes, leaderId: "", skewedPairs: pairs, missingDataKeyIds: [B, C] }),
    ).toEqual({
      healthy: false,
      text: "no leader · 2 nodes offline · 2 nodes missing the data key · clocks skewed on 2 pairs of nodes",
    });
  });
});
