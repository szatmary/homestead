// Containers for the page's tests: a view built from one state per node.

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  KeptStorageSchema,
  WorkloadFieldsSchema,
  WorkloadOnNodeSchema,
  WorkloadSchema,
  WorkloadsViewSchema,
  type Workload,
  type WorkloadFields,
  type WorkloadOnNode,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";

// When the image's platforms of each container that container makes were
// read: 2026-12-04 09:05, in local time, so that it prints the same in every
// time zone.
const PLATFORMS_READ = new Date(2026, 11, 4, 9, 5);

// What that read found: a read never finds none (the registry's reader
// refuses an index that lists no platform).
const PLATFORMS = [
  { os: "linux", arch: "amd64" },
  { os: "linux", arch: "arm64", variant: "v8" },
];

// A container's image's platforms not read yet: no time, and no platforms.
export const NOT_READ = { platformsRead: undefined, platforms: [] };

export function onNode(index: number, state: WorkloadState, more: MessageInitShape<typeof WorkloadOnNodeSchema> = {}): WorkloadOnNode {
  return create(WorkloadOnNodeSchema, {
    nodeId: `id-${index}`,
    nodeName: `node-${index}`,
    hostname: `node-${index}`,
    state,
    ...more,
  });
}

// A container with one node row per given state, named node-1, node-2, ...:
// one copy on every node, by the image's PLATFORMS as read at
// PLATFORMS_READ.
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
    fields: create(WorkloadFieldsSchema, { image, allNodes: true, failover: Failover.MOVE }),
    nodes: states.map((state, i) => onNode(i + 1, state)),
    platforms: PLATFORMS,
    platformsRead: timestampFromDate(PLATFORMS_READ),
    ...more,
  });
}

// The fields of a container of image that runs a number of copies on any
// node.
export function copiesOf(image: string, copies: number, failover: Failover = Failover.MOVE): WorkloadFields {
  return create(WorkloadFieldsSchema, { image, copies, failover });
}

export function viewOf(...workloads: Workload[]): WorkloadsView {
  return create(WorkloadsViewSchema, { workloads });
}

// A view of no containers and the storage kept on nodes.
export function keptView(...kept: MessageInitShape<typeof KeptStorageSchema>[]): WorkloadsView {
  return create(WorkloadsViewSchema, { kept });
}

export function secondsAgo(seconds: number) {
  return timestampFromDate(new Date(Date.now() - seconds * 1000));
}

export function secondsAhead(seconds: number) {
  return timestampFromDate(new Date(Date.now() + seconds * 1000));
}
