// Containers for the page's tests: a view built from one state per node.

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  WorkloadFieldsSchema,
  WorkloadOnNodeSchema,
  WorkloadSchema,
  WorkloadsViewSchema,
  type Workload,
  type WorkloadOnNode,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { WorkloadPlacement, WorkloadState } from "../gen/homestead/v1/records_pb";

export function onNode(index: number, state: WorkloadState, more: MessageInitShape<typeof WorkloadOnNodeSchema> = {}): WorkloadOnNode {
  return create(WorkloadOnNodeSchema, {
    nodeId: `id-${index}`,
    nodeName: `node-${index}`,
    hostname: `node-${index}`,
    state,
    ...more,
  });
}

// A container with one node row per given state, named node-1, node-2, ...
export function container(
  name: string,
  image: string,
  states: readonly WorkloadState[],
  more: MessageInitShape<typeof WorkloadSchema> = {},
): Workload {
  return create(WorkloadSchema, {
    name,
    version: "v1",
    file: `[Container]\nImage=${image}\n`,
    fields: create(WorkloadFieldsSchema, { image, placement: WorkloadPlacement.EVERY_NODE }),
    nodes: states.map((state, i) => onNode(i + 1, state)),
    ...more,
  });
}

export function viewOf(...workloads: Workload[]): WorkloadsView {
  return create(WorkloadsViewSchema, { workloads });
}

export function secondsAgo(seconds: number) {
  return timestampFromDate(new Date(Date.now() - seconds * 1000));
}

export function secondsAhead(seconds: number) {
  return timestampFromDate(new Date(Date.now() + seconds * 1000));
}
