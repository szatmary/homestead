import { clone, create } from "@bufbuild/protobuf";
import { EmptySchema, timestampFromDate } from "@bufbuild/protobuf/wkt";
import { describe, expect, it } from "vitest";
import {
  DiskMeasurementSchema,
  DoctorCheckSchema,
  GpuMeasurementSchema,
  GpuUsageSchema,
  NodeFactsSchema,
  NodeDiskUsageSchema,
  NodeSchema,
  NodeUsageSchema,
  type Node,
} from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { eligibleNode, leaderNode, offlineWorkerNode } from "../testing/fixtures";
import { container, copiesOf, onNode } from "../testing/workloads";
import { attention, totals } from "./overview";
import { checkedNode, type HeldNode } from "./state.svelte";
import type { HeldWorkload } from "./workloads.svelte";

const GB = 1_000_000_000n;

// A node with every Doctor check passing and nothing missing, as the
// fixture's leader is.
function healthy(more: Partial<Node> = {}): HeldNode {
  return checkedNode(create(NodeSchema, { ...leaderNode(), ...more }));
}

function held(w: ReturnType<typeof container>): HeldWorkload {
  if (w.fields === undefined) throw new Error("a fixture container has fields");
  return { ...w, fields: w.fields };
}

function disk(mount: string, usedBytes: bigint, totalBytes: bigint) {
  return create(NodeDiskUsageSchema, {
    mount,
    reading: { case: "measured", value: create(DiskMeasurementSchema, { usedBytes, totalBytes }) },
  });
}

const noGpu = create(GpuUsageSchema, { reading: { case: "unavailable", value: create(EmptySchema) } });

function gpuAt(percent: number) {
  return create(GpuUsageSchema, {
    reading: { case: "measured", value: create(GpuMeasurementSchema, { percent, memUsedBytes: 0n }) },
  });
}

// A connected node with the given cores, memory and one sample.
function using(
  name: string,
  cores: number,
  memTotalBytes: bigint,
  sample: { cpu: number; mem: bigint; disks: ReturnType<typeof disk>[]; gpu?: ReturnType<typeof gpuAt> },
): HeldNode {
  const base = leaderNode();
  if (base.facts === undefined) throw new Error("the fixture leader has facts");
  const facts = clone(NodeFactsSchema, base.facts);
  facts.cores = cores;
  facts.memTotalBytes = memTotalBytes;
  return checkedNode(
    create(NodeSchema, {
      ...base,
      id: `id-${name}`,
      name,
      facts,
      usage: create(NodeUsageSchema, {
        at: timestampFromDate(new Date(2026, 11, 4, 10, 30)),
        cpuPercent: sample.cpu,
        memUsedBytes: sample.mem,
        disks: sample.disks,
        gpu: sample.gpu ?? noGpu,
      }),
    }),
  );
}

describe("attention", () => {
  it("lists nothing for healthy nodes and containers that run every copy", () => {
    const web = held(container("web", "nginx", [WorkloadState.RUNNING, WorkloadState.RUNNING]));
    expect(attention([healthy()], [web])).toEqual([]);
  });

  it("lists an offline node with when it was last heard, linking to its page", () => {
    const [line] = attention([checkedNode(offlineWorkerNode())], []);
    expect(line).toMatchObject({ name: "pi-attic", says: "is offline since 09:14", kind: "node" });
    expect(line?.href).toBe(`#/nodes/${offlineWorkerNode().id}`);
  });

  it("does not list an offline node's Doctor problems, which are stale", () => {
    const lines = attention([checkedNode(offlineWorkerNode())], []);
    expect(lines.map((l) => l.says)).toEqual(["is offline since 09:14"]);
  });

  it("lists a node missing the data key, and its Doctor problems, linking those to the Doctor", () => {
    const lines = attention([checkedNode(eligibleNode())], []);
    expect(lines.map((l) => [l.name, l.says, l.href])).toEqual([
      ["pi-garage", "is missing the data key", `#/nodes/${eligibleNode().id}`],
      ["pi-garage", "has 1 Doctor problem", "#/doctor"],
    ]);
  });

  it("counts Doctor problems in the plural, and leaves notes out", () => {
    const failing = (name: string) => create(DoctorCheckSchema, { name, ok: false, found: "no", fix: "fix it" });
    const note = create(DoctorCheckSchema, { name: "Linux", ok: false, found: "darwin", note: true });
    const [line] = attention([healthy({ checks: [failing("Podman"), failing("systemd"), note] })], []);
    expect(line?.says).toBe("has 2 Doctor problems");
  });

  it("lists a container failed on nodes, joined as a and b, linking to the container", () => {
    const adsb = held(
      container("adsb", "adsb", [WorkloadState.FAILED, WorkloadState.RUNNING, WorkloadState.FAILED]),
    );
    expect(attention([], [adsb])).toEqual([
      { key: "container adsb", kind: "container", name: "adsb", says: "failed on node-1 and node-3", href: "#/containers/adsb" },
    ]);
  });

  it("joins three or more names with commas and a last and", () => {
    const w = held(container("w", "w", [WorkloadState.BLOCKED, WorkloadState.BLOCKED, WorkloadState.BLOCKED]));
    expect(attention([], [w])[0]?.says).toBe("can't run on node-1, node-2 and node-3");
  });

  it("gives one line per container: failed before can't run before missing copies", () => {
    const w = held(
      container("w", "w", [WorkloadState.BLOCKED, WorkloadState.FAILED], { fields: copiesOf("w", 3) }),
    );
    expect(attention([], [w]).map((l) => l.says)).toEqual(["failed on node-2"]);
  });

  it("lists a container running fewer copies than it asks for", () => {
    const w = held(container("w", "w", [WorkloadState.RUNNING], { fields: copiesOf("w", 2) }));
    expect(attention([], [w]).map((l) => l.says)).toEqual(["running 1 of 2 copies"]);
  });

  it("counts a starting copy as running, so a start does not flash a line", () => {
    const w = held(
      container("w", "w", [WorkloadState.RUNNING, WorkloadState.STARTING], { fields: copiesOf("w", 2) }),
    );
    expect(attention([], [w])).toEqual([]);
  });

  it("lists a copy that waits for its offline node", () => {
    const w = held(
      container("w", "w", [WorkloadState.OFFLINE], { fields: copiesOf("w", 1, Failover.STAY) }),
    );
    expect(attention([], [w]).map((l) => l.says)).toEqual(["running 0 of 1 copy"]);
  });

  it("lists a container on every node with a copy stopped or not reported", () => {
    const stopped = held(container("a", "a", [WorkloadState.RUNNING, WorkloadState.STOPPED]));
    const unreported = held(container("b", "b", [WorkloadState.NO_REPORT, WorkloadState.RUNNING]));
    expect(attention([], [stopped, unreported]).map((l) => `${l.name} ${l.says}`)).toEqual([
      "a running on 1 of 2 nodes",
      "b running on 1 of 2 nodes",
    ]);
  });

  it("leaves out a stopped container, but for a copy that can't be stopped", () => {
    const stopped = (state: WorkloadState) => held(container("w", "w", [state], { stopped: true }));
    expect(attention([], [stopped(WorkloadState.STOPPED), stopped(WorkloadState.RUNNING)])).toEqual([]);
    expect(attention([], [stopped(WorkloadState.FAILED)]).map((l) => l.says)).toEqual(["failed on node-1"]);
  });

  it("leaves out an every-node container's copy on an offline node, which the node's line covers", () => {
    const w = held(container("w", "w", [WorkloadState.RUNNING, WorkloadState.OFFLINE]));
    expect(attention([], [w])).toEqual([]);
  });

  it("lists nodes before containers, each in the order given", () => {
    const w = held(container("w", "w", [WorkloadState.FAILED]));
    const lines = attention([checkedNode(offlineWorkerNode()), checkedNode(eligibleNode())], [w]);
    expect(lines.map((l) => `${l.name} ${l.says}`)).toEqual([
      "pi-attic is offline since 09:14",
      "pi-garage is missing the data key",
      "pi-garage has 1 Doctor problem",
      "w failed on node-1",
    ]);
  });

  it("gives every line a key of its own", () => {
    const keys = attention([checkedNode(eligibleNode())], []).map((l) => l.key);
    expect(new Set(keys).size).toBe(keys.length);
  });

  it("names a container's node by its row", () => {
    const w = held(
      container("w", "w", [WorkloadState.FAILED], { nodes: [onNode(1, WorkloadState.FAILED, { nodeName: "pi-garage" })] }),
    );
    expect(attention([], [w])[0]?.says).toBe("failed on pi-garage");
  });
});

describe("totals", () => {
  it("counts the nodes online of those approved", () => {
    const t = totals([healthy(), checkedNode(offlineWorkerNode())]);
    expect([t.online, t.approved]).toEqual([1, 2]);
  });

  it("weights CPU by cores and adds memory, across connected nodes only", () => {
    const big = using("big", 12, 32n * GB, { cpu: 50, mem: 8n * GB, disks: [] });
    const small = using("small", 4, 8n * GB, { cpu: 10, mem: 2n * GB, disks: [] });
    const t = totals([big, small, checkedNode(offlineWorkerNode())]);
    expect(t.cpu).toEqual({ percent: 40, cores: 16 });
    expect(t.memory).toEqual({ usedBytes: 10n * GB, totalBytes: 40n * GB });
  });

  it("names the fullest disk, its node and its mount", () => {
    const a = using("a", 4, 8n * GB, { cpu: 0, mem: 0n, disks: [disk("/", 10n * GB, 100n * GB), disk("/data", 90n * GB, 100n * GB)] });
    const b = using("b", 4, 8n * GB, { cpu: 0, mem: 0n, disks: [disk("/", 50n * GB, 100n * GB)] });
    expect(totals([a, b]).fullestDisk).toEqual({ node: "a", mount: "/data", percent: 90 });
  });

  it("skips a disk it could not read, or one with no size", () => {
    const unread = create(NodeDiskUsageSchema, { mount: "/", reading: { case: "unavailable", value: create(EmptySchema) } });
    const a = using("a", 4, 8n * GB, { cpu: 0, mem: 0n, disks: [unread, disk("/empty", 0n, 0n)] });
    expect(totals([a]).fullestDisk).toBeNull();
  });

  it("lists each GPU that reports a reading, with its node", () => {
    const a = using("a", 4, 8n * GB, { cpu: 0, mem: 0n, disks: [], gpu: gpuAt(12) });
    const b = using("b", 4, 8n * GB, { cpu: 0, mem: 0n, disks: [] });
    expect(totals([a, b]).gpus).toEqual([{ id: "id-a", node: "a", percent: 12 }]);
  });

  it("keeps two GPUs on nodes of the same name apart, by node ID", () => {
    const a = using("same", 4, 8n * GB, { cpu: 0, mem: 0n, disks: [], gpu: gpuAt(10) });
    const b = checkedNode(create(NodeSchema, { ...a, id: "id-other" }));
    expect(totals([a, b]).gpus.map((g) => g.id)).toEqual(["id-same", "id-other"]);
  });

  it("has no usage when no connected node reports any", () => {
    const t = totals([healthy({ usage: undefined }), checkedNode(offlineWorkerNode())]);
    expect(t.cpu).toBeNull();
    expect(t.memory).toBeNull();
  });
});
